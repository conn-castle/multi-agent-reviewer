import { createHash } from "node:crypto";
import { AccountError } from "./account.ts";
import { LicenseStore, change, check } from "./license-store.ts";
import { data, json, reject, serviceErrors, withErrorPolicy } from "./http.ts";
import type {
  DownloadAuthorization,
  DownloadDependencies,
} from "./installation-downloads.ts";
import type { Installation } from "./licensing.ts";

import {
  confirmedInstallationSteps,
  isInstallationFailure,
  type InstallationFailure,
} from "./installation-progress.ts";

export const installationStages = [
  "setup_started",
  "installing",
  "github_setup",
  "github_connecting",
  "confirm_installation",
  "completing",
  "aws_complete",
  "needs_attention",
] as const;
export type InstallationStage = (typeof installationStages)[number];
export type InstallationProgress = {
  stage: InstallationStage;
  sequence: number;
  observed_at: string;
  received_at: string;
  completed_steps?: number;
  reason?: InstallationFailure;
  message?:
    "Preparing review tools" | "Download interrupted. Retrying automatically.";
  // Opaque setup handoff only the launching browser can decrypt; see
  // setup-handoff.ts. MAR never stores the customer URL itself.
  handoff?: string;
};
const hash = (value: string) =>
  createHash("sha256").update(value).digest("hex");
// Domain separated from download/profile/renewal authority. A hash is stored for
// this status-only credential, independently of the eight-hour download grant.
export function statusToken(downloadHash: string) {
  return createHash("sha256")
    .update("mar-installation-status-v1\0" + downloadHash)
    .digest("base64url");
}
export function statusCredentialChange(
  downloadHash: string,
  grant: DownloadAuthorization,
) {
  return change(`installation-status-key/${hash(statusToken(downloadHash))}`, {
    installation: grant.installation,
    release: grant.release.release_id,
  });
}
const statusErrors = serviceErrors("installation_status", {
  error: "licensing_unavailable",
  message:
    "Installation status is unavailable. Updates will retry; existing AWS setup is retained. Open ContinueSetup for current progress.",
});
export function handleInstallationStatus(
  request: Request,
  load: () => Promise<{
    store: LicenseStore;
    deps: Pick<DownloadDependencies, "owner" | "account" | "now">;
    id?: string;
  }>,
) {
  return withErrorPolicy(statusErrors, async () => {
    const { store, deps, id } = await load();
    if (new URL(request.url).search)
      reject(400, "status_request", "Status requests do not accept a query.");
    if (request.method === "GET" && id) {
      const owner = await deps.owner();
      if (!owner)
        reject(
          401,
          "sign_in_required",
          "Sign in to see installation progress.",
        );
      const account = await deps.account(owner);
      const saved = await store.get<Installation>(`installation/${id}`);
      if (
        !saved ||
        saved.data.status === "removed" ||
        saved.data.account !== account.id ||
        saved.data.owner !== owner
      )
        reject(
          404,
          "installation_not_found",
          "This installation is not associated with your MAR account.",
        );
      const progress = await store.get<InstallationProgress>(
        `installation-progress/${id}`,
      );
      return json(200, {
        progress: progress?.data ?? null,
        // MAR's clock for judging report age and sealed deadlines; browsers
        // advance it by local elapsed time, never trusting absolute device time.
        server_time: new Date(deps.now()).toISOString(),
      });
    }
    if (request.method !== "POST" || id)
      return json(
        405,
        { error: "method_not_allowed" },
        { Allow: id ? "GET" : "POST" },
      );
    const authorization = request.headers.get("authorization") ?? "";
    if (!/^Bearer [A-Za-z0-9_-]{43}$/.test(authorization))
      reject(
        401,
        "status_credentials",
        "Status reporting authorization is invalid.",
      );
    const credential = await store.get<{
      installation: string;
      release: string;
    }>(`installation-status-key/${hash(authorization.slice(7))}`);
    if (!credential)
      reject(
        401,
        "status_credentials",
        "Status reporting authorization is invalid. Renew download access from the existing AWS setup if needed.",
      );
    await store.limit(
      `installation-status/${credential.data.installation}`,
      deps.now(),
      120,
    );
    const value = await data(request, [
      "installation_id",
      "release_id",
      "stage",
      "sequence",
      "observed_at",
      "handoff",
      "reason",
      "message",
    ]);
    if (
      value.installation_id !== credential.data.installation ||
      value.release_id !== credential.data.release
    )
      reject(
        403,
        "status_binding",
        "The report does not match its installation and release.",
      );
    if (
      !installationStages.includes(value.stage as InstallationStage) ||
      (value.message !== undefined &&
        (value.stage !== "installing" ||
          ![
            "Preparing review tools",
            "Download interrupted. Retrying automatically.",
          ].includes(value.message as string))) ||
      (value.reason !== undefined &&
        (!isInstallationFailure(value.reason) ||
          value.stage !== "needs_attention")) ||
      !Number.isSafeInteger(value.sequence) ||
      (value.sequence as number) < 1 ||
      typeof value.observed_at !== "string" ||
      !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/.test(
        value.observed_at,
      ) ||
      !Number.isFinite(Date.parse(value.observed_at)) ||
      Date.parse(value.observed_at) > deps.now() + 300_000 ||
      (value.handoff !== undefined &&
        (typeof value.handoff !== "string" ||
          !/^v1\.[A-Za-z0-9_-]{60,1400}$/.test(value.handoff)))
    )
      reject(
        400,
        "status_request",
        "Send a supported installation stage, positive sequence and valid observation time.",
      );
    // Re-read the installation on every attempt: linking or a purpose change
    // can save it concurrently, and removal must still win over this report.
    const currentInstallation = async () => {
      const installation = await store.get<Installation>(
        `installation/${credential.data.installation}`,
      );
      if (
        installation?.data.release &&
        installation.data.release.installer_interface !== 5
      )
        reject(
          409,
          "unsupported_installer_interface",
          "This saved setup uses an unsupported installer version. Preserve AWS state and contact MAR support for an operator-reviewed restart or migration; do not repin this release.",
        );
      if (
        !installation ||
        installation.data.status === "removed" ||
        installation.data.release?.release_id !== credential.data.release ||
        installation.data.release.installer_interface !== 5
      )
        reject(
          403,
          "status_binding",
          "The saved installation does not match this report.",
        );
      return installation!;
    };
    await currentInstallation();
    const pk = `installation-progress/${credential.data.installation}`;
    const report: InstallationProgress = {
      stage: value.stage as InstallationStage,
      sequence: value.sequence as number,
      observed_at: value.observed_at,
      received_at: new Date(deps.now()).toISOString(),
      ...(value.message
        ? { message: value.message as InstallationProgress["message"] }
        : {}),
      ...(value.reason ? { reason: value.reason as InstallationFailure } : {}),
      // The verified outcome can follow its phase write at the same version,
      // so an exact repeat may add or refresh this envelope.
      ...(value.handoff ? { handoff: value.handoff as string } : {}),
    };
    for (let attempt = 0; attempt < 3; attempt++) {
      const saved = await store.get<InstallationProgress>(pk);
      // Omitting the optional envelope from an exact repeat keeps the stored
      // one; a newer sequence carries only what it reports.
      const completed = Math.max(
        confirmedInstallationSteps(report),
        saved ? confirmedInstallationSteps(saved.data) : 0,
      );
      const checkpoint = completed > 0 ? { completed_steps: completed } : {};
      const incoming =
        !report.handoff &&
        saved?.data.handoff &&
        saved.data.sequence === report.sequence
          ? { ...report, ...checkpoint, handoff: saved.data.handoff }
          : { ...report, ...checkpoint };
      if (saved && saved.data.sequence >= incoming.sequence) {
        if (
          saved.data.sequence === incoming.sequence &&
          (saved.data.stage !== incoming.stage ||
            saved.data.observed_at !== incoming.observed_at ||
            saved.data.reason !== incoming.reason ||
            saved.data.message !== incoming.message)
        )
          reject(
            409,
            "status_changed",
            "This progress sequence already has different content.",
          );
        if (saved.data.sequence > incoming.sequence)
          return json(200, { accepted: false });
        // An exact repeated report is also a heartbeat. It refreshes receipt
        // time, while preserving the canonical observation time and stage.
      }
      try {
        const installation = await currentInstallation();
        await store.save([check(installation), change(pk, incoming, saved)]);
        return json(200, { accepted: true });
      } catch (error) {
        if (
          !(error instanceof AccountError && error.status === 409) ||
          attempt === 2
        )
          throw error;
      }
    }
    throw new Error("Status update conflict.");
  });
}
