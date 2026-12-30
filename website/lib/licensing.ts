import { createHash, randomBytes, randomUUID } from "node:crypto";
import type { InstallationDetails } from "./installation-details.ts";
import {
  AccountError,
  type AccountRecord,
  type AccountUse,
} from "./account.ts";
import type { SetupConnection } from "./installation-connection.ts";
import { isInstallationSelection } from "./installation-selection.ts";
import { licenseFailureDetails } from "./license-errors.ts";
import type { InstallationRelease } from "./installation-downloads.ts";
import {
  LicenseStore,
  change,
  conflict,
  type Lease,
  type Saved,
} from "./license-store.ts";

const licenseScopes = ["license:read", "license:trial-start"];
export const scopes = [...licenseScopes, "installation:write"];
export const hash = (value: string) =>
  createHash("sha256").update(value).digest("hex");
export type Link = {
  id: string;
  installation: string;
  label: string;
  claimHash: string;
  expires: number;
  status:
    | "pending"
    | "approved"
    | "issuing"
    | "ready"
    | "delivered"
    | "denied"
    | "expired"
    | "failed";
  account?: string;
  owner?: string;
  keyId?: string;
  keyHash?: string;
  encryptedKey?: string;
};
export type Installation = {
  id: string;
  label: string;
  account: string;
  owner: string;
  status: "unlinked" | "pending" | "connected" | "disconnected" | "removed";
  use: AccountUse;
  release?: InstallationRelease;
  createdAt: string;
  selection?: import("./installation-selection.ts").InstallationSelection;
  details?: InstallationDetails;
  pending?: string;
  keyId?: string;
  keyHash?: string;
};
type Registration = {
  installation: string;
  account: string;
  owner: string;
  link: string;
  keyId: string;
  status: "pending" | "active" | "retired" | "disconnected";
};
export type Trial = { started: string };
export type AccountTrial = {
  status: "trial_not_started" | "trial_active" | "trial_expired";
  trial_started_at?: string;
  trial_ends_at?: string;
};
export function projectAccountTrial(
  trial: Trial | null,
  nowMs: number,
): AccountTrial {
  if (!trial) return { status: "trial_not_started" };
  const endMs = Date.parse(trial.started) + 14 * 24 * 60 * 60 * 1000;
  return {
    status: endMs > nowMs ? "trial_active" : "trial_expired",
    trial_started_at: trial.started,
    trial_ends_at: new Date(endMs).toISOString(),
  };
}
export type BillingLicense =
  | {
      status: "paid";
      paid_through: string;
      licensed_github_ids: number[];
    }
  | {
      status: "payment_recovery";
      recovery_ends_at: string;
      licensed_github_ids: number[];
    }
  | {
      status: "payment_paused";
      recovery_ends_at: string;
    }
  | {
      status: "subscription_expired";
      paid_through: string;
    };
export type License =
  | {
      account_id: string;
      use: "noncommercial";
      status: "noncommercial";
    }
  | {
      account_id: string;
      use: "commercial";
      status: "trial_not_started";
    }
  | {
      account_id: string;
      use: "commercial";
      status: "trial_active" | "trial_expired";
      trial_started_at: string;
      trial_ends_at: string;
    }
  | ({
      account_id: string;
      use: "commercial";
    } & BillingLicense);
export type ProviderKey = {
  id: string;
  subject: string;
  claims: Record<string, unknown>;
  scopes: string[];
  revoked: boolean;
  expired: boolean;
  expiration?: number | null;
  secret?: string;
};
export type Keys = {
  create(link: Link): Promise<ProviderKey>;
  verify(secret: string): Promise<ProviderKey>;
  get(id: string): Promise<ProviderKey | null>;
  list(owner: string): Promise<ProviderKey[]>;
  revoke(id: string): Promise<void>;
};
export type Delivery = {
  encrypt(secret: string, link: string): Promise<string>;
  decrypt(encrypted: string, link: string): Promise<string>;
};
export type LicensingDependencies = {
  store: LicenseStore;
  keys: Keys;
  delivery: Delivery;
  account(id: string): Promise<AccountRecord>;
  billing?(accountId: string): Promise<BillingLicense | null>;
  onTrialStarted?(accountId: string): Promise<void>;
  now(): number;
  origin: string;
};
const error = (status: number, code: string, message: string): never => {
  throw new AccountError(status, code, message);
};
const expired = (): never =>
  error(
    410,
    "link_expired",
    "This connection attempt expired. Start a new connection in your AWS dashboard.",
  );
const invalid = (): never =>
  error(
    401,
    "invalid_installation_key",
    "This installation key is invalid. Reconnect from your AWS dashboard.",
  );
const disconnected = (): never =>
  error(
    403,
    "installation_disconnected",
    "This installation was disconnected. Reconnect from your AWS dashboard.",
  );
const busy = (): never =>
  error(
    410,
    "key_delivery_interrupted",
    "Private key delivery could not be confirmed. Start a new connection in your AWS dashboard.",
  );

const rfc3339Pattern =
  /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:Z|[+-](\d{2}):(\d{2}))$/;

function assertRfc3339(value: unknown): string {
  if (typeof value !== "string") {
    throw new Error("Invalid billing license deadline.");
  }
  const match = rfc3339Pattern.exec(value);
  if (!match || !Number.isFinite(Date.parse(value))) {
    throw new Error("Invalid billing license deadline.");
  }
  const [, y, m, d, hh, mm, ss, tzHour, tzMinute] = match;
  const year = Number(y);
  const month = Number(m);
  const day = Number(d);
  const hour = Number(hh);
  const minute = Number(mm);
  const second = Number(ss);
  const calendar = new Date(
    Date.UTC(year, month - 1, day, hour, minute, second),
  );
  if (
    calendar.getUTCFullYear() !== year ||
    calendar.getUTCMonth() + 1 !== month ||
    calendar.getUTCDate() !== day ||
    calendar.getUTCHours() !== hour ||
    calendar.getUTCMinutes() !== minute ||
    calendar.getUTCSeconds() !== second
  ) {
    throw new Error("Invalid billing license deadline.");
  }
  if (tzHour !== undefined && (Number(tzHour) > 23 || Number(tzMinute) > 59)) {
    throw new Error("Invalid billing license deadline.");
  }
  return value;
}

function assertGitHubIds(value: unknown): number[] {
  if (!Array.isArray(value)) {
    throw new Error("Invalid billing GitHub account assignments.");
  }
  const seen = new Set<number>();
  for (const id of value) {
    if (!Number.isSafeInteger(id) || id <= 0 || seen.has(id)) {
      throw new Error("Invalid billing GitHub account assignments.");
    }
    seen.add(id);
  }
  return [...value];
}

function formatBillingLicense(
  accountId: string,
  billing: BillingLicense,
): License {
  switch (billing.status) {
    case "paid":
      return {
        account_id: accountId,
        use: "commercial",
        status: "paid",
        paid_through: assertRfc3339(billing.paid_through),
        licensed_github_ids: assertGitHubIds(billing.licensed_github_ids),
      };
    case "payment_recovery":
      return {
        account_id: accountId,
        use: "commercial",
        status: "payment_recovery",
        recovery_ends_at: assertRfc3339(billing.recovery_ends_at),
        licensed_github_ids: assertGitHubIds(billing.licensed_github_ids),
      };
    case "payment_paused":
      return {
        account_id: accountId,
        use: "commercial",
        status: "payment_paused",
        recovery_ends_at: assertRfc3339(billing.recovery_ends_at),
      };
    case "subscription_expired":
      return {
        account_id: accountId,
        use: "commercial",
        status: "subscription_expired",
        paid_through: assertRfc3339(billing.paid_through),
      };
    default:
      throw new Error("Invalid billing license status.");
  }
}

function assertInstallationRecord(value: Installation) {
  if (
    typeof value.createdAt !== "string" ||
    !Number.isFinite(Date.parse(value.createdAt)) ||
    !["commercial", "noncommercial"].includes(value.use) ||
    !["unlinked", "pending", "connected", "disconnected", "removed"].includes(
      value.status,
    ) ||
    (value.status === "unlinked" && value.selection === undefined) ||
    (value.selection !== undefined
      ? !isInstallationSelection(value.selection)
      : typeof value.label !== "string" || !value.label.trim())
  ) {
    throw Object.assign(
      new Error(
        "Unsupported installation record. Preserve AWS state and contact MAR support for an operator-reviewed restart or migration; saved releases cannot be repinned.",
      ),
      {
        name: "InvalidInstallationRecordError",
        installationID: value.id,
      },
    );
  }
}

function supportsSetupActions(value: Installation) {
  return (
    (!value.release && !value.selection) ||
    value.release?.installer_interface === 5
  );
}

function assertCurrentInstallation(value: Installation) {
  assertInstallationRecord(value);
  if (!supportsSetupActions(value))
    throw new AccountError(
      409,
      "unsupported_installer_interface",
      "This saved setup uses an unsupported installer. Preserve AWS state and contact MAR support for an operator-reviewed restart or migration; do not repin its release.",
    );
}

// Only an unfinished setup can be cleaned up here. A previously connected
// installation keeps its key while reconnecting; it is deployed, not unfinished.
function cleanupAvailable(value: Installation) {
  return (
    ["unlinked", "pending"].includes(value.status) &&
    !value.keyId &&
    !value.keyHash
  );
}

const terminalLinkStatuses: readonly Link["status"][] = [
  "failed",
  "expired",
  "denied",
  "delivered",
];

function awaitingReconnectDelivery(
  value: Installation,
  pending: Saved<Link> | null,
  now: number,
) {
  return Boolean(
    value.status === "disconnected" &&
    value.pending &&
    pending &&
    pending.data.expires > now &&
    !terminalLinkStatuses.includes(pending.data.status),
  );
}

// Removal (tombstone + destination release) is allowed for unfinished setups
// and for explicitly disconnected installations with no active reconnect attempt.
function removable(
  value: Installation,
  pending: Saved<Link> | null,
  now: number,
) {
  return (
    cleanupAvailable(value) ||
    (value.status === "disconnected" &&
      !awaitingReconnectDelivery(value, pending, now))
  );
}

export class Licensing {
  readonly deps: LicensingDependencies;
  constructor(deps: LicensingDependencies) {
    this.deps = deps;
  }
  get store() {
    return this.deps.store;
  }
  async create(installation: string, label: string, address: string) {
    if ((await this.installation(installation))?.data.status === "removed")
      error(
        410,
        "setup_removed",
        "This setup was removed from MAR. Start a new installation from your account.",
      );
    const now = this.deps.now();
    await this.store.limit(hash(address), now);
    const code = randomBytes(16).toString("hex");
    const secret = randomBytes(32).toString("base64url");
    const link: Link = {
      id: randomUUID(),
      installation,
      label,
      claimHash: hash(secret),
      expires: now + 900_000,
      status: "pending",
    };
    await this.store.save([
      change(`link/${link.id}`, link),
      change(`code/${hash(code)}`, { link: link.id, expires: link.expires }),
      change(
        "license-maintenance",
        { link: link.id },
        null,
        `${String(link.expires).padStart(15, "0")}/${link.id}`,
      ),
    ]);
    return {
      link_id: link.id,
      approval_url: `${this.deps.origin}/connect?code=${code}`,
      expires_at: new Date(link.expires).toISOString(),
      poll_interval_seconds: 2,
      claim_secret: secret,
    };
  }
  async link(id: string) {
    const saved = await this.store.get<Link>(`link/${id}`);
    if (!saved)
      error(404, "link_not_found", "This connection attempt does not exist.");
    return saved!;
  }
  async byCode(code: string) {
    const mapping = await this.store.get<{ link: string }>(
      `code/${hash(code)}`,
    );
    if (!mapping)
      error(
        404,
        "link_not_found",
        "This connection code is invalid. Start again in your AWS dashboard.",
      );
    const saved = await this.link(mapping!.data.link);
    if (saved.data.expires <= this.deps.now()) expired();
    return saved;
  }
  private async installation(id: string) {
    return this.store.get<Installation>(`installation/${id}`);
  }
  async changeUse(
    account: AccountRecord,
    id: string,
    use: AccountUse,
    revision: number,
  ) {
    return this.store.lock(id, this.deps.now, async (lease) => {
      const saved = await this.installation(id);
      if (
        !saved ||
        saved.data.account !== account.id ||
        saved.data.owner !== account.owner
      )
        error(
          404,
          "installation_not_found",
          "This installation is not associated with your MAR account.",
        );
      if (saved!.data.status === "removed")
        error(
          404,
          "installation_not_found",
          "This setup was removed from MAR.",
        );
      if (saved!.version !== revision) conflict();
      if (saved!.data.use !== use)
        await this.store.save(
          [change(saved!.pk, { ...saved!.data, use }, saved)],
          lease,
        );
    });
  }
  async preview(code: string, account: AccountRecord) {
    return this.previewLink(await this.byCode(code), account);
  }
  async previewLink(saved: Saved<Link>, account: AccountRecord) {
    const existing = await this.installation(saved.data.installation);
    if (existing?.data.status === "removed")
      error(
        410,
        "setup_removed",
        "This setup was removed from MAR. Start a new installation from your account.",
      );
    if (existing && existing.data.account !== account.id)
      error(
        409,
        "different_account",
        "Sign in to the MAR account already associated with this installation.",
      );
    return {
      link_id: saved.data.id,
      label: saved.data.label || "AWS installation",
      expires_at: new Date(saved.data.expires).toISOString(),
      use: existing?.data.use ?? null,
      status: saved.data.status,
    };
  }
  async approve(
    id: string,
    account: AccountRecord,
    deny = false,
    use?: AccountUse,
  ) {
    return this.approveLink(id, account, deny, use);
  }
  async approveSetup(id: string, setup: SetupConnection) {
    const account = await this.deps.account(setup.account);
    return this.approveLink(id, account, false, undefined, setup);
  }
  private async approveLink(
    id: string,
    account: AccountRecord,
    deny: boolean,
    use?: AccountUse,
    setup?: SetupConnection,
  ) {
    const first = await this.link(id);
    return this.store.lock(
      first.data.installation,
      this.deps.now,
      async (lease) => {
        const saved = await this.link(id),
          link = saved.data;
        if (link.expires <= this.deps.now()) expired();
        const pk = `installation/${link.installation}`;
        const existing = await this.installation(link.installation);
        // Check the original account, release and initial-only authority under
        // the same lease as approval. Removal/disconnection wins every race;
        // a removed setup reports that explicitly, including to the installer.
        if (existing?.data.status === "removed")
          error(
            410,
            "setup_removed",
            "This setup was removed from MAR. Start a new installation from your account.",
          );
        if (
          setup &&
          (link.installation !== setup.installation ||
            !existing?.data.selection ||
            existing.data.account !== setup.account ||
            existing.data.owner !== setup.owner ||
            account.owner !== setup.owner ||
            existing.data.release?.release_id !== setup.release ||
            !["unlinked", "pending"].includes(existing.data.status) ||
            existing.data.keyId ||
            existing.data.keyHash)
        )
          error(
            403,
            "connection_binding",
            "Automatic linking is only available to the original account during initial setup.",
          );
        if (setup && ["failed", "denied", "expired"].includes(link.status))
          error(
            410,
            "key_delivery_interrupted",
            "The private delivery was interrupted. Retry setup to create a new delivery.",
          );
        if (existing && existing.data.account !== account.id)
          error(
            409,
            "different_account",
            "Sign in to the MAR account already associated with this installation.",
          );
        if (link.account && link.account !== account.id) conflict();
        if (link.status !== "pending") {
          if (
            !deny &&
            ["approved", "issuing", "ready", "delivered"].includes(
              link.status,
            ) &&
            link.account === account.id
          )
            return { status: link.status };
          conflict();
        }
        if (deny) {
          await this.store.save(
            [change(saved.pk, { ...link, status: "denied" }, saved)],
            lease,
          );
          return { status: "denied" };
        }
        const current = await this.deps.account(account.id);
        if (
          current.owner !== account.owner ||
          current.revision !== account.revision
        )
          conflict();
        if (use && existing?.data.use && use !== existing.data.use) conflict();
        const selectedUse = existing?.data.use ?? use;
        if (!selectedUse)
          error(
            409,
            "use_required",
            "Choose how this installation will be used before connecting.",
          );
        if (existing?.data.pending && existing.data.pending !== id) {
          const previous = await this.link(existing.data.pending);
          if (
            previous.data.expires > this.deps.now() &&
            !terminalLinkStatuses.includes(previous.data.status)
          )
            error(
              409,
              "connection_pending",
              "Finish the existing connection attempt or wait for it to expire before reconnecting.",
            );
        }
        const installation: Installation = {
          ...(existing?.data ?? {
            id: link.installation,
            status: "pending" as const,
          }),
          use: selectedUse!,
          label: setup
            ? `AWS account ${existing!.data.selection!.awsAccountId}`
            : link.label || existing?.data.label || "AWS installation",
          account: account.id,
          owner: account.owner,
          createdAt:
            existing?.data.createdAt ?? new Date(this.deps.now()).toISOString(),
          pending: id,
          // A disconnected installation is awaiting new delivery. Existing
          // connected credentials stay usable until promotion retires them.
          status:
            existing?.data.status === "connected" ? "connected" : "pending",
        };
        const membership = await this.store.get<{ installation: string }>(
          `account/${account.id}`,
          `installation/${link.installation}`,
        );
        await this.store.save(
          [
            change(
              saved.pk,
              {
                ...link,
                account: account.id,
                owner: account.owner,
                status: "approved",
              },
              saved,
            ),
            change(pk, installation, existing),
            ...(!membership
              ? [
                  change(
                    `account/${account.id}`,
                    { installation: link.installation },
                    null,
                    `installation/${link.installation}`,
                  ),
                ]
              : []),
          ],
          lease,
        );
        return { status: "approved" };
      },
    );
  }
  async claim(id: string, secret: string) {
    const first = await this.store.get<Link>(`link/${id}`);
    if (!first || hash(secret) !== first.data.claimHash)
      error(401, "invalid_claim", "The private connection claim is invalid.");
    await this.store.poll(id, this.deps.now());
    return this.store.lock(
      first!.data.installation,
      this.deps.now,
      async (lease) => {
        let saved = await this.link(id),
          link = saved.data;
        if (link.expires <= this.deps.now()) expired();
        if (link.status === "denied")
          error(403, "link_denied", "This connection request was declined.");
        if (link.status === "pending") return { status: "pending" as const };
        if (link.status === "issuing") {
          // The previous issuer finished or lost its lease. Never repeat
          // ambiguous creation; a fresh attempt can now be approved.
          await this.store.save(
            [change(saved.pk, { ...link, status: "failed" }, saved)],
            lease,
          );
          busy();
        }
        if (link.status === "failed") busy();
        if (["expired", "delivered"].includes(link.status)) expired();
        const installation = await this.store.get<Installation>(
          `installation/${link.installation}`,
        );
        if (installation?.data.pending !== id) conflict();
        if (link.status === "approved") {
          link = { ...link, status: "issuing" };
          await this.store.save([change(saved.pk, link, saved)], lease);
          saved = (await this.store.get<Link>(saved.pk))!;
          // Persist the issuance marker before contacting Clerk. An ambiguous
          // response never causes a second creation for this same attempt.
          await this.store.held(lease);
          let key: ProviderKey, encryptedKey: string;
          try {
            key = await this.deps.keys.create(link);
            if (!key.secret)
              throw new Error("Clerk did not return the created key secret.");
            encryptedKey = await this.deps.delivery.encrypt(key.secret, id);
          } catch (failure) {
            await this.store.save(
              [change(saved.pk, { ...link, status: "failed" }, saved)],
              lease,
            );
            throw failure;
          }
          link = {
            ...link,
            status: "ready",
            keyId: key.id,
            keyHash: hash(key.secret),
            encryptedKey,
          };
          const registration: Registration = {
            installation: link.installation,
            account: link.account!,
            owner: link.owner!,
            link: id,
            keyId: key.id,
            status: "pending",
          };
          await this.store.save(
            [
              change(saved.pk, link, saved),
              change(`license-key/${link.keyHash}`, registration),
            ],
            lease,
          );
        }
        if (link.status !== "ready" || !link.encryptedKey)
          throw new Error("The approved key delivery record is invalid.");
        return {
          status: "approved" as const,
          installation_key: await this.deps.delivery.decrypt(
            link.encryptedKey,
            id,
          ),
        };
      },
    );
  }
  private matches(key: ProviderKey, registration: Registration) {
    return (
      key.id === registration.keyId &&
      key.subject === registration.owner &&
      key.claims.mar_account_id === registration.account &&
      key.claims.mar_installation_id === registration.installation &&
      key.claims.mar_link_id === registration.link &&
      licenseScopes.every((scope) => key.scopes.includes(scope)) &&
      key.scopes.every((scope) => scopes.includes(scope))
    );
  }
  async authenticate(
    secret: string,
    requiredScope = "license:read",
  ): Promise<Registration & { license: License }> {
    const registration = await this.store.get<Registration>(
      `license-key/${hash(secret)}`,
    );
    if (!registration) invalid();
    const record = registration!.data;
    if (record.status === "disconnected") disconnected();
    if (record.status === "retired") invalid();
    let key: ProviderKey;
    try {
      key = await this.deps.keys.verify(secret);
    } catch (failure) {
      // A disabled feature and a revoked key can look alike to verify().
      // Only authoritative key state establishes invalidity for a registered key.
      const observed = await this.deps.keys.get(record.keyId);
      if (!observed || observed.revoked || observed.expired) invalid();
      throw failure;
    }
    if (!this.matches(key!, record) || key!.revoked || key!.expired) invalid();
    if (!key!.scopes.includes(requiredScope))
      error(
        403,
        "installation_scope_required",
        "Reconnect this installation to your MAR account from its AWS dashboard to enable account display and direct dashboard links.",
      );
    // Dependency failure while computing licensing must not retire the
    // working key. The customer has already saved the candidate key.
    const license = await this.license(record);
    const connection = async () => {
      const current = await this.store.get<Registration>(registration!.pk);
      const installation = await this.store.get<Installation>(
        `installation/${record.installation}`,
      );
      if (!current || !installation)
        throw new Error("The registered installation is missing.");
      if (current.data.status === "disconnected") disconnected();
      if (current.data.status === "retired") invalid();
      if (current.data.status === "active") {
        if (installation.data.status === "disconnected") disconnected();
        if (
          installation.data.status !== "connected" ||
          installation.data.keyId !== record.keyId
        )
          invalid();
      }
      return { current, installation };
    };
    // Active registrations and their installation are read consistently.
    // Only pending delivery needs a write lease to promote its candidate;
    // connected customers can check licensing during unrelated maintenance.
    if ((await connection()).current.data.status === "active")
      return { ...record, license };
    await this.store.lock(record.installation, this.deps.now, async (lease) => {
      const { current, installation } = await connection();
      if (current.data.status === "active") return;
      const saved = await this.link(record.link),
        link = saved.data;
      if (link.expires <= this.deps.now()) expired();
      if (installation.data.pending !== record.link || link.status !== "ready")
        conflict();
      const old = installation.data.keyHash
        ? await this.store.get<Registration>(
            `license-key/${installation.data.keyHash}`,
          )
        : null;
      const { encryptedKey: _encrypted, ...delivered } = link;
      const { pending: _pending, ...connected } = installation.data;
      const changes = [
        change(saved.pk, { ...delivered, status: "delivered" }, saved),
        change(
          installation.pk,
          {
            ...connected,
            status: "connected",
            keyId: key!.id,
            keyHash: hash(secret),
          },
          installation,
        ),
        change(current.pk, { ...current.data, status: "active" }, current),
      ];
      if (old && old.data.keyId !== key!.id) {
        changes.push(change(old.pk, { ...old.data, status: "retired" }, old));
        const queueKey = `000000000000000/revoke/${old.data.keyId}`;
        const queued = await this.store.get("license-maintenance", queueKey);
        if (!queued)
          changes.push(
            change(
              "license-maintenance",
              { revoke: old.data.keyId },
              null,
              queueKey,
            ),
          );
      }
      await this.store.save(changes, lease);
    });
    return { ...record, license };
  }
  async reportInstallation(secret: string, details: InstallationDetails) {
    const registration = await this.authenticate(secret, "installation:write");
    await this.store.limit(
      `installation-details/${registration.installation}`,
      this.deps.now(),
      120,
    );
    // Account/dashboard reports may omit lifecycle fields while maintenance
    // or an observation failure prevents a verified version report.
    const mergedDetails = (
      saved: Saved<Installation> | null,
    ): InstallationDetails => {
      const merged = { ...saved?.data.details, ...details };
      // A complete verified snapshot replaces the lifecycle group. Go omits
      // an empty available_version, so its absence here clears an old offer.
      if (
        details.lifecycle_url &&
        details.installed_version &&
        details.version_checked &&
        !details.available_version
      )
        delete merged.available_version;
      return merged;
    };
    const verify = (saved: Saved<Installation> | null) => {
      if (
        !saved ||
        saved.data.status !== "connected" ||
        saved.data.keyId !== registration.keyId
      )
        invalid();
      if (
        saved!.data.selection &&
        ![
          details.dashboard_url,
          ...(details.lifecycle_url ? [details.lifecycle_url] : []),
        ].every((address) =>
          new URL(address).hostname.endsWith(
            `.lambda-url.${saved!.data.selection!.region}.on.aws`,
          ),
        )
      )
        error(
          400,
          "installation_region_mismatch",
          "The dashboard address does not match this installation's AWS region.",
        );
      return (
        JSON.stringify(saved!.data.details) ===
        JSON.stringify(mergedDetails(saved))
      );
    };
    // A lost-response retry needs no lease when this authenticated key's
    // exact payload is already saved. Reconnect remains free to acquire it.
    if (verify(await this.installation(registration.installation)))
      return { accepted: true };
    await this.store.lock(
      registration.installation,
      this.deps.now,
      async (lease) => {
        const saved = await this.installation(registration.installation);
        // Recheck after acquiring the lease: reconnect/disconnect can win in between.
        if (verify(saved)) return;
        await this.store.save(
          [
            change(
              saved!.pk,
              { ...saved!.data, details: mergedDetails(saved) },
              saved,
            ),
          ],
          lease,
        );
      },
    );
    return { accepted: true };
  }
  async accountTrial(account: string): Promise<AccountTrial> {
    const trial = await this.store.get<Trial>(`trial/${account}`);
    return projectAccountTrial(trial?.data ?? null, this.deps.now());
  }
  async license(
    registration: Pick<Registration, "account" | "installation">,
  ): Promise<License> {
    const account = await this.deps.account(registration.account);
    const installation = await this.installation(registration.installation);
    if (!installation || installation.data.account !== account.id)
      throw new Error(
        "The registered installation is missing or belongs to another account.",
      );
    const use = installation.data.use;
    if (use !== "commercial" && use !== "noncommercial")
      error(
        409,
        "use_required",
        "Choose how this installation will be used in your MAR account's Installations page.",
      );
    if (use === "noncommercial")
      return { account_id: account.id, use, status: "noncommercial" };
    const billing = this.deps.billing
      ? await this.deps.billing(account.id)
      : null;
    if (billing) return formatBillingLicense(account.id, billing);
    const trial = await this.accountTrial(account.id);
    if (trial.status === "trial_not_started") {
      return {
        account_id: account.id,
        use: "commercial",
        status: "trial_not_started",
      };
    }
    return {
      account_id: account.id,
      use: "commercial",
      status: trial.status,
      trial_started_at: trial.trial_started_at!,
      trial_ends_at: trial.trial_ends_at!,
    };
  }
  async trial(
    registration: Pick<Registration, "account" | "installation">,
    operation: string,
    started: string,
  ) {
    const account = registration.account;
    if ((await this.license(registration)).use !== "commercial")
      error(
        409,
        "commercial_use_required",
        "This installation must be declared commercial before starting a trial.",
      );
    const operationPK = `trial-operation/${account}/${operation}`;
    // Preserve the caller's timestamp as the idempotency identity, but never
    // grant trial time beyond the server clock because a client runs fast.
    const effectiveStart = new Date(
      Math.min(Date.parse(started), this.deps.now()),
    ).toISOString();
    for (let attempt = 0; attempt < 5; attempt++) {
      const used = await this.store.get<Trial>(operationPK);
      if (used) {
        if (used.data.started !== started)
          error(
            409,
            "idempotency_conflict",
            "This trial operation was already used with a different start time.",
          );
        return this.license(registration);
      }
      const before = await this.store.get<Trial>(`trial/${account}`);
      const earlier =
        !before || Date.parse(effectiveStart) < Date.parse(before.data.started);
      try {
        await this.store.save([
          change(operationPK, { started }),
          ...(earlier
            ? [change(`trial/${account}`, { started: effectiveStart }, before)]
            : []),
        ]);
      } catch (failure) {
        if (failure instanceof AccountError && failure.status === 409) continue;
        throw failure;
      }
      const result = await this.license(registration);
      if (
        !before &&
        (result.status === "trial_active" || result.status === "trial_expired")
      ) {
        await this.deps.onTrialStarted?.(account);
      }
      return result;
    }
    conflict();
  }
  async installations(account: AccountRecord) {
    const entries = await this.store.list<{ installation: string }>(
      `account/${account.id}`,
      "installation/",
    );
    const installations = await Promise.all(
      entries.map(async (entry) => {
        const saved = await this.installation(entry.data.installation);
        if (!saved || saved.data.account !== account.id)
          throw new Error("Invalid installation membership.");
        assertInstallationRecord(saved.data);
        return saved;
      }),
    );
    return Promise.all(
      installations.map(async (saved) => {
        const progress = await this.store.get<
          import("./installation-status.ts").InstallationProgress
        >(`installation-progress/${saved.data.id}`);
        const pending = saved.data.pending
          ? await this.store.get<Link>(`link/${saved.data.pending}`)
          : null;
        const awaitingDelivery = awaitingReconnectDelivery(
          saved.data,
          pending,
          this.deps.now(),
        );
        const status = awaitingDelivery
          ? "pending"
          : saved.data.status === "pending" &&
              (!pending ||
                pending.data.expires <= this.deps.now() ||
                terminalLinkStatuses.includes(pending.data.status))
            ? "connection_incomplete"
            : saved.data.status;
        return {
          id: saved.data.id,
          label: saved.data.label || "AWS installation",
          use: saved.data.use,
          revision: saved.version,
          created_at: saved.data.createdAt,
          selection: saved.data.selection ?? null,
          details: saved.data.details ?? null,
          aws_stage: progress?.data.stage ?? null,
          status,
          cleanup_available:
            cleanupAvailable(saved.data) && supportsSetupActions(saved.data),
        };
      }),
    ).then((items) =>
      items.sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at)),
    );
  }
  async setupForCleanup(account: AccountRecord, id: string) {
    const saved = await this.installation(id);
    if (
      !saved ||
      saved.data.account !== account.id ||
      saved.data.owner !== account.owner
    )
      error(
        404,
        "installation_not_found",
        "This setup is not associated with your MAR account.",
      );
    assertCurrentInstallation(saved!.data);
    if (saved!.data.status !== "removed" && !cleanupAvailable(saved!.data))
      error(
        409,
        "setup_connected",
        "Manage this installation from its AWS dashboard. Cleanup here is for unfinished setups.",
      );
    const progress = await this.store.get(`installation-progress/${id}`);
    return {
      id: saved!.data.id,
      revision: saved!.version,
      status: saved!.data.status,
      selection: saved!.data.selection ?? null,
      label: saved!.data.label,
      aws_reported: progress !== null,
      created_at: saved!.data.createdAt,
    };
  }
  async removeSetup(account: AccountRecord, id: string, revision: number) {
    return this.disconnectOrRemove(account, id, revision);
  }
  async disconnect(account: AccountRecord, id: string) {
    return this.disconnectOrRemove(account, id);
  }
  private async disconnectOrRemove(
    account: AccountRecord,
    id: string,
    removalRevision?: number,
  ) {
    return this.store.lock(id, this.deps.now, async (lease) => {
      const saved = await this.store.get<Installation>(`installation/${id}`);
      if (
        !saved ||
        saved.data.account !== account.id ||
        saved.data.owner !== account.owner
      )
        error(
          404,
          "installation_not_found",
          "This installation is not associated with your MAR account.",
        );
      const installation = saved!.data;
      const removing = removalRevision !== undefined;
      if (installation.status === "removed") {
        if (removing) {
          assertInstallationRecord(installation);
          if (
            removalRevision !== saved!.version &&
            removalRevision !== saved!.version - 1
          )
            conflict();
          return;
        }
        error(
          404,
          "installation_not_found",
          "This setup was removed from MAR.",
        );
      }
      if (removing) {
        if (installation.status === "disconnected")
          assertInstallationRecord(installation);
        else assertCurrentInstallation(installation);
      }
      const pendingLink = installation.pending
        ? await this.store.get<Link>(`link/${installation.pending}`)
        : null;
      if (removing) {
        if (!removable(installation, pendingLink, this.deps.now()))
          error(
            409,
            "setup_connected",
            "Disconnect this installation before removing it, or manage it from its AWS dashboard.",
          );
        if (saved!.version !== removalRevision) conflict();
      } else if (
        installation.status === "unlinked" ||
        (installation.status === "disconnected" && !installation.pending)
      )
        return;
      const writes = [];
      if (installation.keyHash) {
        const record = await this.store.get<Registration>(
          `license-key/${installation.keyHash}`,
        );
        if (!record)
          throw new Error("The connected key registration is missing.");
        if (!["disconnected", "retired"].includes(record.data.status)) {
          writes.push(
            change(
              record.pk,
              { ...record.data, status: "disconnected" },
              record,
            ),
          );
          const queueKey = `000000000000000/revoke/${record.data.keyId}`;
          const queue = await this.store.get("license-maintenance", queueKey);
          writes.push(
            change(
              "license-maintenance",
              { revoke: record.data.keyId },
              queue,
              queueKey,
            ),
          );
        }
      }
      if (pendingLink) {
        if (!terminalLinkStatuses.includes(pendingLink.data.status)) {
          writes.push(
            change(
              pendingLink.pk,
              { ...pendingLink.data, status: "denied" },
              pendingLink,
            ),
          );
        }
        let queueRevokeLink = false;
        if (pendingLink.data.keyHash) {
          const candidate = await this.store.get<Registration>(
            `license-key/${pendingLink.data.keyHash}`,
          );
          if (!candidate) {
            queueRevokeLink = pendingLink.data.status !== "delivered";
          } else if (
            !["disconnected", "retired"].includes(candidate.data.status)
          ) {
            writes.push(
              change(
                candidate.pk,
                { ...candidate.data, status: "disconnected" },
                candidate,
              ),
            );
            const queueKey = `000000000000000/revoke/${candidate.data.keyId}`;
            const queue = await this.store.get("license-maintenance", queueKey);
            writes.push(
              change(
                "license-maintenance",
                { revoke: candidate.data.keyId },
                queue,
                queueKey,
              ),
            );
          }
        } else if (["issuing", "failed"].includes(pendingLink.data.status)) {
          queueRevokeLink = true;
        }
        if (queueRevokeLink && pendingLink.data.owner) {
          // Wait past both link expiry and a full lock lease (120s) so an
          // in-flight lost-lease keys.create() settles before sweeping Clerk.
          // Clearing installation.pending atomically prevents re-queuing.
          const dueAt = Math.max(
            pendingLink.data.expires,
            this.deps.now() + 120_000,
          );
          const queueKey = `${String(dueAt).padStart(15, "0")}/revoke-link/${pendingLink.data.id}`;
          writes.push(
            change(
              "license-maintenance",
              {
                revokeLink: {
                  link: pendingLink.data.id,
                  installation: installation.id,
                  account: pendingLink.data.account ?? installation.account,
                  owner: pendingLink.data.owner,
                },
              },
              null,
              queueKey,
            ),
          );
        }
        const linkJobKey = `${String(pendingLink.data.expires).padStart(15, "0")}/${pendingLink.data.id}`;
        const linkJob = await this.store.get("license-maintenance", linkJobKey);
        if (linkJob) {
          writes.push(change("license-maintenance", null, linkJob, linkJobKey));
        }
      }
      const { pending: _pending, ...rest } = installation;
      writes.push(
        change(
          saved!.pk,
          { ...rest, status: removing ? "removed" : "disconnected" },
          saved,
        ),
      );
      if (removing) {
        const membership = await this.store.get(
          `account/${account.id}`,
          `installation/${id}`,
        );
        if (!membership) throw new Error("Installation membership is missing.");
        writes.push(change(membership.pk, null, membership, membership.sk));
        if (installation.selection) {
          const index = await this.store.get<{ installation: string }>(
            `account/${account.id}`,
            `aws-account/${installation.selection.awsAccountId}`,
          );
          const expectsIndex = installation.release?.installer_interface === 5;
          if (expectsIndex) {
            if (!index || index.data.installation !== id)
              throw new Error(
                "Installation destination does not match its setup.",
              );
            writes.push(change(index.pk, null, index, index.sk));
          } else if (index?.data.installation === id) {
            writes.push(change(index.pk, null, index, index.sk));
          }
        }
      }
      await this.store.save(writes, lease);
    });
  }
  async cleanup() {
    const deadline = Date.now() + 30_000;
    let processed = 0;
    let deferred = 0;
    const failures: unknown[] = [];
    const jobs = await this.store.list<{
      link?: string;
      revoke?: string;
      revokeLink?: {
        link: string;
        installation: string;
        account: string;
        owner: string;
      };
    }>("license-maintenance", "", 50);
    for (let job of jobs) {
      if (Date.now() + 15_000 > deadline) break;
      if (Number(job.sk.split("/")[0]) > this.deps.now()) break;
      try {
        // Rotate before external work so even a timeout or process interruption
        // cannot leave a slow/failed job permanently ahead of other due work.
        // The version-checked transaction either keeps the old job or creates
        // this fresh retry; it never loses a job between deletion and insertion.
        const scheduled = {
          ...job,
          sk: `${String(this.deps.now() + 60_000).padStart(15, "0")}/${randomUUID()}`,
          version: 0,
        };
        await this.store.save([
          change(job.pk, null, job, job.sk),
          change(scheduled.pk, scheduled.data, null, scheduled.sk),
        ]);
        // save() creates a fresh record at version zero. Successful commit is
        // authoritative; no additional read or retry subsystem is needed.
        job = scheduled;
        if (job.data.revoke) {
          await this.deps.keys.revoke(job.data.revoke);
          await this.store.save([change(job.pk, null, job, job.sk)]);
          processed++;
          continue;
        }
        if (job.data.revokeLink) {
          const target = job.data.revokeLink;
          const finished = await this.store.lock(
            target.installation,
            this.deps.now,
            async (lease) => {
              for (const key of await this.deps.keys.list(target.owner)) {
                if (
                  !key.revoked &&
                  key.claims.mar_link_id === target.link &&
                  key.claims.mar_installation_id === target.installation &&
                  key.claims.mar_account_id === target.account
                ) {
                  if (Date.now() + 15_000 > deadline) return false;
                  await this.store.held(lease);
                  await this.deps.keys.revoke(key.id);
                }
              }
              await this.store.save([change(job.pk, null, job, job.sk)], lease);
              processed++;
              return true;
            },
          );
          if (!finished) deferred++;
          continue;
        }
        if (!job.data.link)
          throw new Error("Invalid licensing maintenance job.");
        const first = await this.link(job.data.link);
        const finished = await this.store.lock(
          first.data.installation,
          this.deps.now,
          async (lease) => {
            const saved = await this.link(first.data.id),
              link = saved.data;
            if (link.status !== "delivered") {
              if (link.expires > this.deps.now()) return false;
              if (link.owner) {
                for (const key of await this.deps.keys.list(link.owner)) {
                  if (
                    !key.revoked &&
                    key.claims.mar_link_id === link.id &&
                    key.claims.mar_installation_id === link.installation &&
                    key.claims.mar_account_id === link.account
                  ) {
                    if (Date.now() + 15_000 > deadline) return false;
                    await this.store.held(lease);
                    await this.deps.keys.revoke(key.id);
                  }
                }
              }
              const { encryptedKey: _encrypted, ...rest } = link;
              const updates = [
                change(saved.pk, { ...rest, status: "expired" }, saved),
              ];
              const installation = await this.store.get<Installation>(
                `installation/${link.installation}`,
              );
              if (installation?.data.pending === link.id) {
                const { pending: _pending, ...inst } = installation.data;
                updates.push(change(installation.pk, inst, installation));
              }
              await this.store.save(updates, lease);
            }
            await this.store.save([change(job.pk, null, job, job.sk)], lease);
            processed++;
            return true;
          },
        );
        if (!finished) deferred++;
      } catch (failure) {
        if (
          failure instanceof AccountError &&
          failure.code === "connection_busy"
        ) {
          deferred++;
          continue;
        }
        // Failed work remains durably queued, at its original or scheduled
        // key if a queue-write response is lost. Keep independent work moving
        // in this and subsequent bounded invocations; still fail loud.
        failures.push(failure);
        console.error(
          JSON.stringify({
            level: "error",
            event: "license_maintenance_job_failed",
            job_type: job.data.revoke
              ? "revoke"
              : job.data.revokeLink
                ? "revoke_link"
                : "link",
            job_id: hash(job.sk),
            error_code:
              failure instanceof AccountError ? failure.code : undefined,
            ...licenseFailureDetails(failure),
          }),
        );
      }
    }
    if (failures.length)
      throw new AggregateError(
        failures,
        "Licensing maintenance failed for retained jobs; inspect ERROR diagnostics.",
      );
    return { processed, deferred };
  }
}
