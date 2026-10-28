// Temporary download delivery uses the installation-link claim pattern, with a
// separate record purpose. It never creates a Clerk key or license association.
import { statusCredentialChange } from "./installation-status.ts";
import { createHash, randomBytes, timingSafeEqual } from "node:crypto";
import { isIP } from "node:net";
import { AccountError, type AccountRecord } from "./account.ts";
import type { Installation, Delivery } from "./licensing.ts";
import { LicenseStore, change } from "./license-store.ts";
import { data, json, sameOrigin, safely } from "./license-http.ts";
import {
  validRelease,
  type DownloadDependencies,
  type DownloadAuthorization,
} from "./installation-downloads.ts";

// Marks a request whose creation proved the installation's original download
// authority. Requests without it are never shown for approval.
const PROVEN = "installation-renewal-proof-v1";

export type DownloadRenewal = {
  id: string;
  installation: string;
  release: string;
  claimHash: string;
  expires: number;
  status: "pending" | "ready" | "denied";
  origin?: typeof PROVEN;
  encryptedToken?: string;
  grantExpires?: number;
};
const hash = (value: string) =>
  createHash("sha256").update(value).digest("hex");
const uuid = (value: unknown): value is string =>
  typeof value === "string" &&
  /^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i.test(
    value,
  );
function reject(status: number, code: string, message: string): never {
  throw new AccountError(status, code, message);
}
// Renewal-only proof of a launch download token, computed by the customer
// starter from the CloudFormation DownloadToken and kept in its immutable
// controls. A different label from statusToken: neither derives the other.
export function renewalProof(downloadHash: string) {
  return createHash("sha256")
    .update("mar-download-renewal-v1\0" + downloadHash)
    .digest("base64url");
}
// Durable verifier written only with an interface5 launch grant, never with a
// renewed one, so each AWS Create keeps its original proof. It authorizes
// nothing except asking the owner to approve a renewal.
export function renewalVerifierChange(
  downloadHash: string,
  grant: DownloadAuthorization,
) {
  return change(
    `installation-renewal-key/${hash(renewalProof(downloadHash))}`,
    {
      installation: grant.installation,
      release: grant.release.release_id,
    },
  );
}
export class DownloadRenewals {
  readonly store: LicenseStore;
  readonly downloads: DownloadDependencies;
  readonly delivery: Delivery;
  constructor(
    store: LicenseStore,
    downloads: DownloadDependencies,
    delivery: Delivery,
  ) {
    this.store = store;
    this.downloads = downloads;
    this.delivery = delivery;
  }
  async request(id: string) {
    const saved = await this.store.get<DownloadRenewal>(
      `download-renewal/${id}`,
    );
    if (!saved)
      reject(
        404,
        "renewal_missing",
        "Open a new download renewal from AWS installation progress.",
      );
    if (saved.data.expires <= this.downloads.now())
      reject(
        410,
        "renewal_expired",
        "This request expired. Request fresh download access from AWS installation progress.",
      );
    return saved;
  }
  async create(value: Record<string, unknown>, address: string) {
    if (
      !uuid(value.request_id) ||
      !uuid(value.installation_id) ||
      typeof value.release_id !== "string" ||
      !/^[a-f\d]{64}$/.test(value.release_id) ||
      typeof value.claim_digest !== "string" ||
      !/^[a-f\d]{64}$/.test(value.claim_digest)
    )
      reject(400, "renewal_request", "Invalid temporary download request.");
    await this.store.limit(
      `download-renewal-address/${hash(address)}`,
      this.downloads.now(),
      10,
    );
    // Checked on every create, including repeats, before any request exists.
    // One answer for missing, unknown and mismatched proof: no existence hint.
    const verifier =
      typeof value.renewal_proof === "string" &&
      /^[A-Za-z\d_-]{43}$/.test(value.renewal_proof)
        ? await this.store.get<{ installation: string; release: string }>(
            `installation-renewal-key/${hash(value.renewal_proof)}`,
          )
        : null;
    if (
      !verifier ||
      verifier.data.installation !== value.installation_id ||
      verifier.data.release !== value.release_id
    )
      reject(
        401,
        "renewal_proof",
        "Request download renewal from this installation's AWS progress page.",
      );
    const pk = `download-renewal/${value.request_id}`;
    let saved = await this.store.get<DownloadRenewal>(pk);
    if (!saved) {
      const record: DownloadRenewal = {
        id: value.request_id,
        installation: value.installation_id,
        release: value.release_id,
        claimHash: value.claim_digest,
        status: "pending",
        origin: PROVEN,
        expires: this.downloads.now() + 600_000,
      };
      try {
        await this.store.save([change(pk, record)]);
      } catch (error) {
        if (!(error instanceof AccountError && error.status === 409))
          throw error;
      }
      saved = await this.store.get<DownloadRenewal>(pk);
    }
    if (
      !saved ||
      saved.data.origin !== PROVEN ||
      saved.data.installation !== value.installation_id ||
      saved.data.release !== value.release_id ||
      saved.data.claimHash !== value.claim_digest
    )
      reject(
        409,
        "renewal_changed",
        "The download request identity is already in use.",
      );
    if (saved.data.expires <= this.downloads.now())
      reject(
        410,
        "renewal_expired",
        "Create a new download renewal request in AWS.",
      );
    return {
      request_id: saved.data.id,
      expires_at: Math.floor(saved.data.expires / 1000),
      approval_url: `https://multiagentreviewer.com/account/download-renewal?id=${saved.data.id}`,
    };
  }
  async preview(id: string, account: AccountRecord) {
    const saved = await this.request(id);
    // Requests saved before creation required proof are never approvable.
    if (saved.data.origin !== PROVEN)
      reject(
        409,
        "renewal_unproven",
        "This request did not come from your installation's AWS setup. Request download renewal again from AWS installation progress.",
      );
    const installation = await this.store.get<Installation>(
      `installation/${saved.data.installation}`,
    );
    if (
      !installation ||
      installation.data.owner !== account.owner ||
      installation.data.account !== account.id
    )
      reject(
        404,
        "renewal_missing",
        "This download request is not associated with your MAR account.",
      );
    if (
      installation?.data.release &&
      installation.data.release.installer_interface !== 5
    )
      reject(
        409,
        "unsupported_installer_interface",
        "This saved setup uses an unsupported installer. Preserve AWS state and contact MAR support for an operator-reviewed restart or migration to interface5; do not repin this release.",
      );
    if (
      installation.data.status !== "unlinked" ||
      !installation.data.release ||
      installation.data.release.release_id !== saved.data.release ||
      installation.data.release.installer_interface !== 5
    )
      reject(
        409,
        "installation_changed",
        "Continue from the existing AWS dashboard. This installation cannot renew bootstrap downloads.",
      );
    return { saved, installation };
  }
  async approve(
    id: string,
    revision: number,
    installationRevision: number,
    account: AccountRecord,
    deny = false,
  ) {
    const { saved, installation } = await this.preview(id, account);
    if (saved.data.status === "ready" && !deny) return { status: "ready" };
    if (
      saved.version !== revision ||
      installation.version !== installationRevision ||
      saved.data.status !== "pending"
    )
      reject(
        409,
        "renewal_changed",
        "Refresh and review the current download request before confirming.",
      );
    await this.store.limit(
      `download-renewal-account/${account.id}`,
      this.downloads.now(),
      12,
      3_600_000,
    );
    if (deny) {
      await this.store.save([
        change(saved.pk, { ...saved.data, status: "denied" }, saved),
      ]);
      return { status: "denied" };
    }
    const available = await this.downloads.release();
    if (
      !available ||
      !validRelease(available) ||
      !validRelease(installation.data.release!)
    )
      reject(
        503,
        "installer_not_ready",
        "Private release distribution is unavailable. Retry shortly.",
      );
    if (!this.downloads.profileReady)
      reject(
        503,
        "installer_not_ready",
        "MAR profile authentication is unavailable.",
      );
    await this.downloads.profileReady();
    if (!["commercial", "noncommercial"].includes(installation.data.use ?? ""))
      reject(
        409,
        "installation_changed",
        "Saved installation use is missing. Contact MAR support.",
      );
    const token = randomBytes(32).toString("base64url");
    const now = this.downloads.now();
    const grant: DownloadAuthorization = {
      account: account.id,
      owner: account.owner,
      installation: installation.data.id,
      use: installation.data.use!,
      release: installation.data.release!,
      requestedAt: new Date(now).toISOString(),
      expiresAt: Math.floor(now / 1000) + 8 * 3600,
    };
    const encryptedToken = await this.delivery.encrypt(token, id);
    // The request version and installation version gate the grant and ledger in
    // one transaction. Losing approvals mint no usable second authorization.
    if (saved.data.expires <= this.downloads.now())
      reject(
        410,
        "renewal_expired",
        "The request expired before approval completed. Request a new renewal from AWS.",
      );
    await this.store.save([
      change(
        saved.pk,
        {
          ...saved.data,
          status: "ready",
          encryptedToken,
          grantExpires: grant.expiresAt,
        },
        saved,
      ),
      change(installation.pk, installation.data, installation),
      change(`installation-download/${hash(token)}`, grant, null, "grant"),
      ...(statusCredentialChange(hash(token), grant)
        ? [statusCredentialChange(hash(token), grant)!]
        : []),
      change(
        `account/${account.id}`,
        {
          account: account.id,
          installation: grant.installation,
          release: grant.release.release_id,
          requestedAt: grant.requestedAt,
        },
        null,
        `download/${grant.requestedAt}/${id}`,
      ),
    ]);
    return { status: "ready" };
  }
  async claim(id: string, secret: string) {
    const saved = await this.request(id);
    if (
      !/^[A-Za-z\d_-]{43}$/.test(secret) ||
      !timingSafeEqual(
        Buffer.from(hash(secret)),
        Buffer.from(saved.data.claimHash),
      )
    )
      reject(401, "invalid_claim", "The private download claim is invalid.");
    await this.store.poll(`download-renewal/${id}`, this.downloads.now());
    if (saved.data.status === "pending") return { status: "pending" };
    if (saved.data.status === "denied")
      reject(
        403,
        "renewal_denied",
        "Download renewal was declined. Request a new renewal from AWS if needed.",
      );
    if (
      !saved.data.encryptedToken ||
      !saved.data.grantExpires ||
      saved.data.grantExpires <= this.downloads.now() / 1000
    )
      throw new Error("Invalid temporary download delivery.");
    return {
      status: "ready",
      token: await this.delivery.decrypt(saved.data.encryptedToken, id),
      installation_id: saved.data.installation,
      release_id: saved.data.release,
      expires_at: saved.data.grantExpires,
    };
  }
}
export function handleDownloadRenewal(
  request: Request,
  service: DownloadRenewals,
  account?: AccountRecord,
) {
  return safely("download_renewal", async () => {
    const url = new URL(request.url);
    if (account) {
      if (request.method === "GET") {
        if (
          [...url.searchParams.keys()].some((key) => key !== "id") ||
          url.searchParams.getAll("id").length !== 1
        )
          reject(
            400,
            "renewal_request",
            "Open the download approval link from AWS.",
          );
        const id = url.searchParams.get("id");
        if (!uuid(id))
          reject(
            400,
            "renewal_request",
            "Open the download approval link from AWS.",
          );
        const { saved, installation } = await service.preview(id, account);
        return json(200, {
          request_id: id,
          revision: saved.version,
          installation_revision: installation.version,
          installation_id: installation.data.id,
          release_id: saved.data.release,
          version: installation.data.release!.version,
          status: saved.data.status,
          expires_at: Math.floor(saved.data.expires / 1000),
        });
      }
      if (url.search)
        reject(400, "renewal_request", "Unsupported approval query.");
      sameOrigin(request);
      const value = await data(request, [
        "request_id",
        "revision",
        "installation_revision",
        "confirmed",
        "deny",
      ]);
      if (
        !uuid(value.request_id) ||
        !Number.isSafeInteger(value.revision) ||
        !Number.isSafeInteger(value.installation_revision) ||
        value.confirmed !== true ||
        (value.deny !== undefined && typeof value.deny !== "boolean")
      )
        reject(
          400,
          "renewal_request",
          "Review and confirm the current download request.",
        );
      return json(
        200,
        await service.approve(
          value.request_id,
          value.revision as number,
          value.installation_revision as number,
          account,
          value.deny === true,
        ),
      );
    }
    if (request.method !== "POST" || url.search)
      reject(
        400,
        "renewal_request",
        "Send a private download renewal request.",
      );
    const value = await data(request, [
      "request_id",
      "installation_id",
      "release_id",
      "claim_digest",
      "renewal_proof",
      "claim_secret",
    ]);
    if (value.claim_secret !== undefined) {
      if (
        !uuid(value.request_id) ||
        typeof value.claim_secret !== "string" ||
        Object.keys(value).length !== 2
      )
        reject(400, "renewal_request", "Invalid private claim request.");
      const result = await service.claim(value.request_id, value.claim_secret);
      return json(result.status === "pending" ? 202 : 200, result);
    }
    const address = request.headers
      .get("x-forwarded-for")
      ?.split(",")
      .at(-1)
      ?.trim();
    if (!address || !isIP(address))
      throw new Error("Trusted client address is missing.");
    return json(201, await service.create(value, address));
  });
}
