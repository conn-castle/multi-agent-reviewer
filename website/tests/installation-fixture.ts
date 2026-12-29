import {
  claimInstallationLink,
  createInstallationLink,
  readLicense,
  reportInstallation,
  startTrial,
} from "../lib/license-http.ts";
import { scopes, type Licensing, type Link } from "../lib/licensing.ts";
import type { AccountRecord } from "../lib/account.ts";
import type {
  DownloadDependencies,
  InstallationRelease,
} from "../lib/installation-downloads.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";

export function installationRelease(): InstallationRelease {
  return {
    installer_interface: 5,
    version: "v1.2.3",
    qualified: true,
    release_id: "a".repeat(64),
    template_url: "https://release.s3.amazonaws.com/starter.json",
    artifacts: {
      worker: {
        key: "releases/v1.2.3/worker",
        version: "worker",
        sha256: "b".repeat(64),
        bytes: 100,
      },
      release: {
        key: "releases/v1.2.3/bundle",
        version: "bundle",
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

// Dispatches like the App Router; route-boundaries.test.ts covers the real files.
export function handleLicense(
  request: Request,
  load: () => Promise<Licensing>,
): Promise<Response> {
  const { pathname } = new URL(request.url);
  const link = pathname.match(/^\/api\/installation-links\/(.+)\/claim$/)?.[1];
  if (link) return claimInstallationLink(request, load, link);
  const handler = {
    "/api/installation-links": createInstallationLink,
    "/api/license": readLicense,
    "/api/license/installation": reportInstallation,
    "/api/license/trial-start": startTrial,
  }[pathname];
  if (!handler) throw new Error(`No licensing route for ${pathname}`);
  return handler(request, load);
}
