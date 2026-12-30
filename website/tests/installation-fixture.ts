import { handleLicense } from "../lib/license-http.ts";
import {
  scopes,
  Licensing,
  type LicensingDependencies,
  type Keys,
  type Link,
} from "../lib/licensing.ts";
import type { AccountRecord } from "../lib/account.ts";
import type {
  DownloadDependencies,
  InstallationRelease,
} from "../lib/installation-downloads.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import { LicenseStore } from "../lib/license-store.ts";
import { memoryDynamo } from "./memory-dynamo.ts";

async function unexpected(): Promise<never> {
  throw Error("Unexpected licensing dependency call");
}

export function licensingHarness({
  database = memoryDynamo(),
  now,
  keys,
  ...overrides
}: Partial<Omit<LicensingDependencies, "store" | "keys" | "origin">> & {
  now: () => number;
  database?: Pick<LicenseStore, "client" | "table">;
  keys?: Partial<Keys>;
}) {
  const store = new LicenseStore(database.client, database.table, now);
  const service = new Licensing({
    store,
    now,
    origin: "https://multiagentreviewer.com",
    account: unexpected,
    delivery: { encrypt: unexpected, decrypt: unexpected },
    keys: {
      create: unexpected,
      verify: unexpected,
      get: unexpected,
      list: unexpected,
      revoke: unexpected,
      ...keys,
    },
    ...overrides,
  });
  return { store, service };
}

export function installationRelease(): InstallationRelease {
  return {
    installer_interface: 5,
    version: "v1.2.3",
    release_id: "a".repeat(64),
    template_url:
      "https://downloads.s3.us-east-1.amazonaws.com/bootstrap/v1.2.3/starter.json",
    qualified: true,
    artifacts: {
      worker: {
        key: "releases/v1.2.3/worker",
        version: "immutable-worker",
        sha256: "b".repeat(64),
        bytes: 100,
      },
      release: {
        key: "releases/v1.2.3/release.json",
        version: "immutable-release",
        sha256: "c".repeat(64),
        bytes: 1000,
      },
    },
  };
}

export function downloadFixture(
  account: AccountRecord,
  release: InstallationRelease,
  now: () => number,
): DownloadDependencies {
  return {
    ...installationDownloads(),
    now,
    owner: async () => account.owner,
    account: async () => account,
    limit: async () => {},
    release: async () => release,
    profileReady: async () => {},
    profile: async () => ({ id: 77, login: "administrator", type: "User" }),
  };
}

export function providerKey(link: Link, secret: string) {
  return {
    id: crypto.randomUUID(),
    secret,
    subject: link.owner!,
    claims: {
      mar_account_id: link.account,
      mar_installation_id: link.installation,
      mar_link_id: link.id,
    },
    scopes: [...scopes],
    revoked: false,
    expired: false,
  };
}

const actions = {
  "/api/installation-links": "create_link",
  "/api/license": "license",
  "/api/license/installation": "installation",
  "/api/license/trial-start": "trial_start",
} as const;

export function machineRequest(request: Request, service: Licensing) {
  const { pathname } = new URL(request.url);
  const link = pathname.match(/^\/api\/installation-links\/(.+)\/claim$/)?.[1];
  const action = link
    ? { claim: link }
    : actions[pathname as keyof typeof actions];
  if (!action) throw new Error(`No licensing route for ${pathname}`);
  return handleLicense(request, async () => service, action);
}
