import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import {
  readLaunch,
  saveLaunch,
  savedApproval,
  type Launch,
} from "../lib/setup-handoff.ts";

const installation = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
const release = "a".repeat(64);
const token = "s".repeat(43);
const region = "us-east-1";
const accountId = "012345678901";

function quickCreateURL(
  overrides: {
    origin?: string;
    pathname?: string;
    search?: string;
    stackName?: string;
    installationId?: string;
    releaseId?: string;
    account?: string;
    setupToken?: string;
  } = {},
) {
  const parameters = new URLSearchParams({
    templateURL: "https://assets.s3.us-east-1.amazonaws.com/starter.json",
    stackName: overrides.stackName ?? "MultiAgentReviewerSetup",
    param_InstallationID: overrides.installationId ?? installation,
    param_ReleaseID: overrides.releaseId ?? release,
    param_ExpectedAWSAccount: overrides.account ?? accountId,
    param_SetupToken: overrides.setupToken ?? token,
  });
  const origin = overrides.origin ?? `https://${region}.console.aws.amazon.com`;
  const pathname = overrides.pathname ?? "/cloudformation/home";
  const search = overrides.search ?? `?region=${region}`;
  return `${origin}${pathname}${search}#/stacks/create/review?${parameters}`;
}

function makeLaunch(overrides: Partial<Launch> = {}): Launch {
  return {
    release,
    region,
    token,
    step: 3,
    accountId,
    admin: "octocat",
    mode: "console",
    approval: quickCreateURL(),
    approvedAt: 1_700_000_000_000,
    ...overrides,
  };
}

let originalSessionStorage: PropertyDescriptor | undefined;

beforeEach(() => {
  originalSessionStorage = Object.getOwnPropertyDescriptor(
    globalThis,
    "sessionStorage",
  );
  const store = new Map<string, string>();
  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    value: {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => {
        store.set(key, value);
      },
      removeItem: (key: string) => {
        store.delete(key);
      },
      clear: () => {
        store.clear();
      },
    },
  });
});

afterEach(() => {
  if (originalSessionStorage) {
    Object.defineProperty(globalThis, "sessionStorage", originalSessionStorage);
  } else {
    Reflect.deleteProperty(globalThis, "sessionStorage");
  }
});

test("saveLaunch and readLaunch round-trip console and SSO portalUrl launches", () => {
  const consoleLaunch = makeLaunch({ mode: "console" });
  saveLaunch(installation, consoleLaunch);
  assert.deepEqual(readLaunch(installation), consoleLaunch);

  const ssoLaunch = makeLaunch({
    mode: "sso",
    portalUrl: "https://example.awsapps.com/start",
  });
  saveLaunch(installation, ssoLaunch);
  assert.deepEqual(readLaunch(installation), {
    ...ssoLaunch,
    portalUrl: "https://example.awsapps.com/start/",
  });
});

test("readLaunch strips invalid or non-SSO portalUrl without discarding launch", () => {
  saveLaunch(installation, {
    ...makeLaunch({ mode: "sso" }),
    portalUrl: "https://attacker.example/start",
  });
  const strippedUntrusted = readLaunch(installation);
  assert.ok(strippedUntrusted);
  assert.equal(strippedUntrusted.portalUrl, undefined);
  assert.equal(strippedUntrusted.token, token);

  saveLaunch(installation, {
    ...makeLaunch({ mode: "console" }),
    portalUrl: "https://example.awsapps.com/start/",
  });
  const strippedConsole = readLaunch(installation);
  assert.ok(strippedConsole);
  assert.equal(strippedConsole.portalUrl, undefined);

  globalThis.sessionStorage.setItem(
    `mar-install-launch:${installation}`,
    JSON.stringify({
      ...makeLaunch({ mode: "sso" }),
      portalUrl: 42,
    }),
  );
  const strippedNonString = readLaunch(installation);
  assert.ok(strippedNonString);
  assert.equal(strippedNonString.portalUrl, undefined);
});

test("readLaunch returns null safely under SSR, throwing storage, or invalid core fields", () => {
  Reflect.deleteProperty(globalThis, "sessionStorage");
  assert.equal(readLaunch(installation), null);

  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    value: {
      getItem: () => {
        throw new Error("storage disabled");
      },
    },
  });
  assert.equal(readLaunch(installation), null);

  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    value: {
      getItem: () => "{not-json",
    },
  });
  assert.equal(readLaunch(installation), null);

  for (const raw of [
    "[]",
    JSON.stringify({ ...makeLaunch(), release: 123 }),
    JSON.stringify({ ...makeLaunch(), release: "short" }),
    JSON.stringify({ ...makeLaunch(), region: 123 }),
    JSON.stringify({ ...makeLaunch(), region: "invalid-region" }),
    JSON.stringify({ ...makeLaunch(), token: 123 }),
    JSON.stringify({ ...makeLaunch(), token: "short" }),
    JSON.stringify({ ...makeLaunch(), step: 2 }),
    JSON.stringify({ ...makeLaunch(), step: "3" }),
    JSON.stringify({ ...makeLaunch(), accountId: 123456789012 }),
    JSON.stringify({ ...makeLaunch(), accountId: "12345" }),
    JSON.stringify({ ...makeLaunch(), accountId: "12345678901a" }),
    JSON.stringify({ ...makeLaunch(), accountId: " 012345678901 " }),
    JSON.stringify({ ...makeLaunch(), accountId: null }),
    JSON.stringify({ ...makeLaunch(), admin: "" }),
    JSON.stringify({ ...makeLaunch(), admin: "   " }),
    JSON.stringify({ ...makeLaunch(), admin: 123 }),
    JSON.stringify({ ...makeLaunch(), admin: null }),
    JSON.stringify({ ...makeLaunch(), mode: "federated" }),
    JSON.stringify({ ...makeLaunch(), mode: null }),
    JSON.stringify({ ...makeLaunch(), mode: 123 }),
    JSON.stringify({ ...makeLaunch(), mode: undefined }),
  ]) {
    Object.defineProperty(globalThis, "sessionStorage", {
      configurable: true,
      value: {
        getItem: () => raw,
      },
    });
    assert.equal(readLaunch(installation), null, `expected null for ${raw}`);
  }
});

test("savedApproval accepts direct Quick-Create URLs for console and sso modes and rejects SSO portal URLs", () => {
  const now = 1_700_000_000_000 + 3600_000;
  const direct = quickCreateURL();
  assert.deepEqual(
    savedApproval(
      installation,
      makeLaunch({ mode: "console", approval: direct }),
      now,
    ),
    { url: direct },
  );
  assert.deepEqual(
    savedApproval(
      installation,
      makeLaunch({
        mode: "sso",
        portalUrl: "https://example.awsapps.com/start/",
        approval: direct,
      }),
      now,
    ),
    { url: direct },
  );

  const ssoPortalWrapped = `https://example.awsapps.com/start/#/console?${new URLSearchParams(
    {
      account_id: accountId,
      destination: direct,
    },
  )}`;
  assert.equal(
    savedApproval(
      installation,
      makeLaunch({ mode: "sso", approval: ssoPortalWrapped }),
      now,
    ),
    null,
  );
});

test("savedApproval rejects mismatched fields and reports 8-hour expiry", () => {
  const approvedAt = 1_700_000_000_000;
  const validAt = approvedAt + 8 * 3600_000 - 1;
  assert.deepEqual(
    savedApproval(installation, makeLaunch({ approvedAt }), validAt),
    { url: quickCreateURL() },
  );
  assert.deepEqual(
    savedApproval(
      installation,
      makeLaunch({ approvedAt }),
      approvedAt + 8 * 3600_000,
    ),
    { expired: true },
  );

  for (const badApproval of [
    quickCreateURL({ origin: "https://us-west-2.console.aws.amazon.com" }),
    quickCreateURL({ origin: `https://${region}.console.aws.amazon.com:8443` }),
    quickCreateURL({
      origin: `https://user:pass@${region}.console.aws.amazon.com`,
    }),
    quickCreateURL({ pathname: "/other" }),
    quickCreateURL({ search: "?region=us-west-2" }),
    quickCreateURL({ stackName: "OtherStack" }),
    quickCreateURL({ installationId: "other-id" }),
    quickCreateURL({ releaseId: "b".repeat(64) }),
    quickCreateURL({ account: "999999999999" }),
    quickCreateURL({ setupToken: "x".repeat(43) }),
    "not a url",
  ]) {
    assert.equal(
      savedApproval(
        installation,
        makeLaunch({ approvedAt, approval: badApproval }),
        validAt,
      ),
      null,
    );
  }
});
