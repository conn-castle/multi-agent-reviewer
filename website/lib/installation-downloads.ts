import { createHash, randomBytes, randomUUID } from "node:crypto";
import {
  AccountError,
  type AccountRecord,
  type AccountUse,
} from "./account.ts";
import type { Installation } from "./licensing.ts";
import type { Saved } from "./license-store.ts";
import { data, json, sameOrigin } from "./license-http.ts";

export type ReleaseArtifact = {
  key: string;
  version: string;
  sha256: string;
  bytes: number;
};
export type InstallationRelease = {
  // Absent means the original interface 1 starter template.
  installer_interface?: 1 | 2;
  version: string;
  release_id: string;
  template_url: string;
  qualified: boolean;
  artifacts: { worker: ReleaseArtifact; bundle: ReleaseArtifact };
};
export type DownloadAuthorization = {
  account: string;
  owner: string;
  installation: string;
  use: AccountUse;
  release: InstallationRelease;
  requestedAt: string;
  expiresAt: number;
};
export type DownloadDependencies = {
  owner(): Promise<string | null>;
  account(owner: string): Promise<AccountRecord>;
  limit(owner: string): Promise<void>;
  release(): Promise<InstallationRelease | null>;
  installation(id: string): Promise<Saved<Installation> | null>;
  originalRelease(installation: Installation): Promise<string | null>;
  save(
    hash: string,
    authorization: DownloadAuthorization,
    existing?: Saved<Installation>,
  ): Promise<void>;
  load(hash: string): Promise<DownloadAuthorization | null>;
  sign(artifact: ReleaseArtifact): Promise<string>;
  now(): number;
};
const digest = (token: string) =>
  createHash("sha256").update(token).digest("hex");
function validRelease(release: InstallationRelease): boolean {
  if (
    !release.qualified ||
    ![undefined, 1, 2].includes(release.installer_interface) ||
    !/^v\d+\.\d+\.\d+(?:-[\w.-]+)?$/.test(release.version) ||
    !/^[a-f\d]{64}$/.test(release.release_id)
  )
    return false;
  const url = new URL(release.template_url);
  if (
    url.protocol !== "https:" ||
    url.username ||
    url.password ||
    url.search ||
    url.hash ||
    url.href.length > 1024 ||
    !url.hostname.endsWith(".amazonaws.com")
  )
    return false;
  return [release.artifacts.worker, release.artifacts.bundle].every(
    (a) =>
      a &&
      typeof a.key === "string" &&
      a.key.startsWith(`releases/${release.version}/`) &&
      !a.key.includes("..") &&
      typeof a.version === "string" &&
      a.version.length > 0 &&
      /^[a-f\d]{64}$/.test(a.sha256) &&
      Number.isSafeInteger(a.bytes) &&
      a.bytes > 0 &&
      a.bytes <= 40 * 1024 ** 3,
  );
}
export async function handleInstallationDownload(
  request: Request,
  deps: DownloadDependencies,
): Promise<Response> {
  try {
    const path = new URL(request.url).pathname;
    if (path === "/api/account/install" && request.method === "POST") {
      sameOrigin(request);
      const owner = await deps.owner();
      if (!owner)
        return json(401, {
          error: "sign_in_required",
          message: "Sign in to authorize your installation download.",
        });
      const value = await data(request, [
        "use",
        "confirmed",
        "installation_id",
      ]);
      const account = await deps.account(owner);
      if (
        !["commercial", "noncommercial"].includes(value.use as string) ||
        value.confirmed !== true
      )
        throw new AccountError(
          409,
          "purpose_required",
          "Confirm how this installation will be used before installing.",
        );
      let existing: Saved<Installation> | undefined;
      if (value.installation_id !== undefined) {
        if (
          typeof value.installation_id !== "string" ||
          !/^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i.test(
            value.installation_id,
          )
        )
          throw new AccountError(
            400,
            "installation_id",
            "Open Retry installation from your saved installations.",
          );
        const saved = await deps.installation(value.installation_id);
        if (
          !saved ||
          saved.data.account !== account.id ||
          saved.data.owner !== owner
        )
          throw new AccountError(
            404,
            "installation_not_found",
            "This installation is not associated with your MAR account.",
          );
        if (saved.data.status !== "unlinked")
          throw new AccountError(
            409,
            "installation_connected",
            "This installation already began linking. Continue from its existing AWS dashboard.",
          );
        if (saved.data.use !== value.use)
          throw new AccountError(
            409,
            "installation_changed",
            "This installation's use changed. Refresh before retrying.",
          );
        existing = saved;
      }
      await deps.limit(owner);
      const available = await deps.release();
      const release = existing?.data.release ?? available;
      if (
        !available ||
        !validRelease(available) ||
        !release ||
        !validRelease(release)
      )
        return json(503, {
          error: "installer_not_ready",
          message:
            "Browser installation is not available yet. No AWS resources have been created.",
        });
      if (
        existing &&
        !existing.data.release &&
        (await deps.originalRelease(existing.data)) !== release.release_id
      )
        throw new AccountError(
          409,
          "installation_release_missing",
          "The original release for this saved installation cannot be established from its download history and available manifest. Recover it from its original AWS starter stack and approved release; a current release cannot replace its saved setup.",
        );
      const token = randomBytes(32).toString("base64url");
      const installation = existing?.data.id ?? randomUUID();
      await deps.save(
        digest(token),
        {
          account: account.id,
          owner: account.owner,
          installation,
          use: value.use as AccountUse,
          release,
          requestedAt: new Date(deps.now()).toISOString(),
          expiresAt: Math.floor(deps.now() / 1000) + 8 * 3600,
        },
        existing,
      );
      return json(200, {
        token,
        installation_id: installation,
        version: release.version,
        release_id: release.release_id,
        template_url: release.template_url,
        installer_interface: release.installer_interface ?? 1,
        worker_sha256: release.artifacts.worker.sha256,
        bundle_sha256: release.artifacts.bundle.sha256,
      });
    }
    const kind =
      path === "/api/installation-downloads/worker"
        ? "worker"
        : path === "/api/installation-downloads/bundle"
          ? "bundle"
          : null;
    if (!kind || request.method !== "GET")
      return json(404, {
        message: "This installation download does not exist.",
      });
    const authorization = request.headers.get("authorization") ?? "";
    if (!/^Bearer [A-Za-z\d_-]{43}$/.test(authorization))
      return json(401, {
        message: "A temporary installation authorization is required.",
      });
    const saved = await deps.load(digest(authorization.slice(7)));
    // Recovery preconditions: docs/browser-installation.md#aws-execution-and-recovery.
    if (!saved || saved.expiresAt <= Math.floor(deps.now() / 1000))
      return json(401, {
        error: "download_expired",
        message:
          "Download authorization is invalid or expired. Access lasts 8 hours. If the AWS setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release) is ROLLBACK_COMPLETE, delete only that rolled-back setup stack before opening your saved installation in MAR and choosing Retry installation. Keep a successful setup stack and existing application configuration.",
      });
    if (!validRelease(saved.release))
      throw new Error("Saved installation release is invalid.");
    const artifact = saved.release.artifacts[kind];
    return json(200, {
      url: await deps.sign(artifact),
      sha256: artifact.sha256,
      bytes: artifact.bytes,
    });
  } catch (error) {
    if (error instanceof AccountError)
      return json(error.status, { error: error.code, message: error.message });
    const requestId = randomUUID();
    console.error(
      JSON.stringify({
        level: "error",
        event: "installation_download_failed",
        request_id: requestId,
        error_type: error instanceof Error ? error.name : "UnknownError",
      }),
    );
    return json(503, {
      error: "download_unavailable",
      message:
        "Installation downloads are unavailable. Retry shortly; existing AWS setup is retained.",
      request_id: requestId,
    });
  }
}
