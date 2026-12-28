import { createHash, randomBytes, randomUUID } from "node:crypto";
import {
  AccountError,
  type AccountRecord,
  type AccountUse,
} from "./account.ts";
import type { Installation } from "./licensing.ts";
import { awsRegions } from "./installation-selection.ts";
import type { Saved } from "./license-store.ts";
import { data, json, sameOrigin } from "./license-http.ts";

export type ReleaseArtifact = {
  key: string;
  // Only legacy private objects need a VersionId. Catalog keys include the digest.
  version?: string;
  sha256: string;
  bytes: number;
};
export type InstallationRelease = {
  installer_interface: 5;
  version: string;
  release_id: string;
  template_url: string;
  qualified: boolean;
  artifacts: { worker: ReleaseArtifact; release: ReleaseArtifact };
};
export type DownloadAuthorization = {
  account: string;
  owner: string;
  installation: string;
  use: AccountUse;
  release: InstallationRelease;
  requestedAt: string;
  expiresAt: number;
  selection?: import("./installation-selection.ts").InstallationSelection;
};
export type DownloadDependencies = {
  profileReady?(): Promise<unknown>;
  registerConnection?(
    grant: DownloadAuthorization,
    proofHash: string,
    identity: unknown,
  ): Promise<void>;
  profile?(
    id: number | string,
  ): Promise<{ id: number; login: string; type: string }>;
  profileLimit?(hash: string, grant: DownloadAuthorization): Promise<void>;
  owner(): Promise<string | null>;
  account(owner: string): Promise<AccountRecord>;
  limit(owner: string): Promise<void>;
  // Retries and renewals also require storage for the saved release.
  release(saved?: InstallationRelease): Promise<InstallationRelease | null>;
  destination?(account: string, awsAccount: string): Promise<string | null>;
  installation(id: string): Promise<Saved<Installation> | null>;
  save(
    hash: string,
    authorization: DownloadAuthorization,
    existing?: Saved<Installation>,
  ): Promise<void>;
  load(hash: string): Promise<DownloadAuthorization | null>;
  sign(artifact: ReleaseArtifact): Promise<string>;
  now(): number;
};
export class InstallationExistsError extends AccountError {
  readonly installationId: string;
  constructor(installationId: string) {
    super(
      409,
      "installation_exists",
      "A saved installation already uses this AWS account. Continue or repair that installation; MAR supports one installation per AWS account across all regions.",
    );
    this.installationId = installationId;
  }
}
const digest = (token: string) =>
  createHash("sha256").update(token).digest("hex");
export function validRelease(release: InstallationRelease): boolean {
  if (
    !release.qualified ||
    release.installer_interface !== 5 ||
    !/^v\d+\.\d+\.\d+(?:-[\w.-]+)?$/.test(release.version) ||
    !/^[a-f\d]{64}$/.test(release.release_id)
  )
    return false;
  let url: URL;
  try {
    url = new URL(release.template_url);
  } catch {
    return false;
  }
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
  if (
    !release.artifacts ||
    Object.keys(release.artifacts).sort().join(",") !== "release,worker"
  )
    return false;
  return (["worker", "release"] as const).every((kind) => {
    const a = release.artifacts[kind];
    const file = kind === "release" ? "release.json" : "worker";
    return (
      a &&
      typeof a.sha256 === "string" &&
      typeof a.key === "string" &&
      (a.version === undefined
        ? a.key ===
          `releases/${release.version}/${release.release_id}/${a.sha256}/${file}`
        : typeof a.version === "string" &&
          a.version.length > 0 &&
          a.key.startsWith(`releases/${release.version}/`) &&
          !a.key.includes("..")) &&
      /^[a-f\d]{64}$/.test(a.sha256) &&
      Number.isSafeInteger(a.bytes) &&
      a.bytes > 0 &&
      a.bytes <= (kind === "release" ? 2 : 128) * 1024 ** 2
    );
  });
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
        "admin_id",
        "aws_account_id",
        "region",
      ]);
      const account = await deps.account(owner);
      let selection: DownloadAuthorization["selection"];
      if (
        value.admin_id !== undefined ||
        value.region !== undefined ||
        value.aws_account_id !== undefined
      ) {
        if (
          !Number.isSafeInteger(value.admin_id) ||
          (value.admin_id as number) <= 0 ||
          typeof value.region !== "string" ||
          !awsRegions.includes(value.region) ||
          (value.aws_account_id !== undefined &&
            (typeof value.aws_account_id !== "string" ||
              !/^\d{12}$/.test(value.aws_account_id)))
        )
          throw new AccountError(
            400,
            "installation_selection",
            "Confirm the GitHub administrator, AWS account and region again.",
          );
      }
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
        if (saved.data.release?.installer_interface !== 5)
          throw new AccountError(
            409,
            "unsupported_installer_interface",
            "This saved setup uses an unsupported installer version. Preserve its AWS state and contact MAR support for an operator-reviewed restart or migration; its release cannot be repinned.",
          );
        if (saved.data.status === "removed")
          throw new AccountError(
            410,
            "setup_removed",
            "This setup was removed from MAR. Start a new installation from your account.",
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
      const available = await deps.release(existing?.data.release);
      const release = existing ? existing.data.release : available;
      if (
        !release ||
        !validRelease(release) ||
        (existing && (!available || !validRelease(available)))
      )
        return json(503, {
          error: "installer_not_ready",
          message:
            "Browser installation is not available yet. No AWS resources have been created.",
        });
      if (!deps.destination)
        throw new Error("AWS destination admission is not configured.");
      if (
        typeof value.aws_account_id !== "string" ||
        !/^\d{12}$/.test(value.aws_account_id) ||
        value.admin_id === undefined
      )
        throw new AccountError(
          400,
          "aws_account_required",
          "Enter the 12-digit destination AWS account ID.",
        );
      if (value.aws_account_id !== undefined && deps.destination) {
        const destination = await deps.destination(
          account.id,
          value.aws_account_id as string,
        );
        if (destination && destination !== existing?.data.id)
          throw new InstallationExistsError(destination);
      }
      {
        if (!deps.profileReady)
          throw new AccountError(
            503,
            "installer_not_ready",
            "MAR profile authentication is not configured. No AWS resources have been created.",
          );
        await deps.profileReady();
      }
      if (value.admin_id !== undefined) {
        if (!deps.profile)
          throw new Error(
            "Administrator profile verification is not configured.",
          );
        const admin = await deps.profile(value.admin_id as number);
        if (
          admin.id !== value.admin_id ||
          admin.type !== "User" ||
          !/^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(admin.login) ||
          admin.login.includes("--")
        )
          throw new AccountError(
            409,
            "administrator_changed",
            "Look up and confirm the GitHub administrator again.",
          );
        selection = {
          administrator: { id: admin.id, login: admin.login },
          awsAccountId: value.aws_account_id as string,
          region: value.region as string,
        };
        if (
          existing?.data.selection &&
          selection &&
          (existing?.data.selection.administrator.id !==
            selection.administrator.id ||
            existing?.data.selection.region !== selection.region ||
            existing.data.selection.awsAccountId !== selection.awsAccountId)
        )
          throw new AccountError(
            409,
            "installation_selection_changed",
            "Keep the original administrator, AWS account and region when retrying this installation.",
          );
      }
      if (existing) selection = existing.data.selection;
      const token = randomBytes(32).toString("base64url");
      const installation = existing?.data.id ?? randomUUID();
      const requestedAt = new Date(deps.now()).toISOString();
      await deps.save(
        digest(token),
        {
          account: account.id,
          owner: account.owner,
          installation,
          use: value.use as AccountUse,
          release,
          requestedAt,
          expiresAt: Math.floor(deps.now() / 1000) + 8 * 3600,
          ...(selection ? { selection } : {}),
        },
        existing,
      );
      return json(200, {
        token,
        installation_id: installation,
        version: release.version,
        release_id: release.release_id,
        template_url: release.template_url,
        installer_interface: release.installer_interface,
        worker_sha256: release.artifacts.worker.sha256,
        release_sha256: release.artifacts.release.sha256,
        revision: existing?.version ?? 0,
        created_at: existing ? existing.data.createdAt : requestedAt,
        selection: selection ?? null,
      });
    }
    const kind =
      path === "/api/installation-downloads/worker"
        ? "worker"
        : path === "/api/installation-downloads/release"
          ? "release"
          : null;
    const profile = path === "/api/installation-downloads/profile";
    if (
      (!kind || request.method !== "GET") &&
      !(profile && request.method === "POST")
    )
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
          "Download authorization is invalid or expired. Access lasts 8 hours. If the AWS setup stack (MultiAgentReviewerSetup) is ROLLBACK_COMPLETE and no installation work exists, delete only that rolled-back setup stack before opening your saved installation in MAR and choosing Retry installation. Keep a successful setup stack and existing application configuration. If retained setup resources report work or cannot confirm the prior installation was absent, preserve them along with MultiAgentReviewer/MarAssets and MAR setup parameters, and contact MAR support.",
      });
    if (!validRelease(saved.release))
      throw new Error("Saved installation release is invalid.");
    if (profile) {
      const value = await data(
        request,
        [
          "installation_id",
          "release_id",
          "admin_id",
          "organization_login",
          "connection_hash",
          "aws_identity",
        ],
        16_384,
      );
      const organization = value.organization_login;
      const organizationLookup =
        typeof organization === "string" &&
        /^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(organization) &&
        !organization.includes("--");
      if (
        organization !== undefined
          ? !organizationLookup || value.admin_id !== undefined
          : !Number.isSafeInteger(value.admin_id) ||
            (value.admin_id as number) <= 0
      )
        throw new AccountError(
          400,
          "admin_id",
          "Provide exactly one positive administrator ID or public organization login.",
        );
      if (
        value.installation_id !== saved.installation ||
        value.release_id !== saved.release.release_id
      )
        throw new AccountError(
          403,
          "download_binding",
          "The authorization does not match the installation and release.",
        );
      if (!deps.profile || !deps.profileLimit)
        throw new Error("Profile transport is not configured.");
      try {
        await deps.profileLimit(digest(authorization.slice(7)), saved);
        if (
          value.aws_identity !== undefined &&
          value.connection_hash === undefined
        )
          throw new AccountError(
            400,
            "connection_proof",
            "The setup proof is incomplete.",
          );
        if (value.connection_hash !== undefined) {
          const installation = await deps.installation(saved.installation);
          if (
            !deps.registerConnection ||
            typeof value.connection_hash !== "string" ||
            !/^[a-f0-9]{64}$/.test(value.connection_hash) ||
            organization !== undefined ||
            value.admin_id !== installation?.data.selection?.administrator.id
          )
            throw new AccountError(
              403,
              "connection_binding",
              "Private account linking requires the original setup administrator.",
            );
          await deps.registerConnection(
            saved,
            value.connection_hash,
            value.aws_identity,
          );
        }
        const account = await deps.profile(
          organizationLookup ? organization : (value.admin_id as number),
        );
        if (
          !Number.isSafeInteger(account.id) ||
          account.id <= 0 ||
          !/^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(account.login) ||
          account.login.includes("--") ||
          (organizationLookup
            ? !["User", "Bot", "Organization"].includes(account.type) ||
              account.login.toLowerCase() !== organization.toLowerCase()
            : account.id !== value.admin_id || account.type !== "User")
        )
          throw new AccountError(
            503,
            "github_response_invalid",
            "GitHub returned an invalid public profile.",
          );
        if (organizationLookup && account.type !== "Organization")
          throw new AccountError(
            400,
            "github_type",
            "This GitHub account is not an organization. Check the organization name.",
          );
        return json(200, {
          id: account.id,
          login: account.login,
          type: account.type,
          installation_id: saved.installation,
          release_id: saved.release.release_id,
          expires_at: saved.expiresAt,
        });
      } catch (error) {
        if (error instanceof AccountError) {
          const requestId =
            "requestId" in error ? error.requestId : randomUUID();
          if (error.code.startsWith("connection_"))
            console.error(
              JSON.stringify({
                level: "error",
                event: "installation_account_registration_failed",
                request_id: requestId,
                error_code: error.code,
                http_status: error.status,
              }),
            );
          return json(
            error.status,
            {
              error: error.code,
              message: error.message,
              request_id: requestId,
              installation_id: saved.installation,
              release_id: saved.release.release_id,
              expires_at: saved.expiresAt,
            },
            "retryAfter" in error && typeof error.retryAfter === "number"
              ? { "Retry-After": String(error.retryAfter) }
              : {},
          );
        }
        throw error;
      }
    }
    const artifact = saved.release.artifacts[kind!];
    return json(200, {
      url: await deps.sign(artifact),
      sha256: artifact.sha256,
      bytes: artifact.bytes,
    });
  } catch (error) {
    if (error instanceof AccountError)
      return json(
        error.status,
        {
          error: error.code,
          message: error.message,
          ...(error instanceof InstallationExistsError
            ? { installation_id: error.installationId }
            : {}),
        },
        "retryAfter" in error && typeof error.retryAfter === "number"
          ? { "Retry-After": String(error.retryAfter) }
          : {},
      );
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
