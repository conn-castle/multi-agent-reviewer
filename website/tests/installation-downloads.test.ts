import assert from "node:assert/strict";
import test, { type TestContext } from "node:test";
import { createServer } from "node:http";
import { once } from "node:events";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import { createHash } from "node:crypto";
import { AccountError } from "../lib/account.ts";
import {
  handleInstallationDownload,
  validRelease,
  type DownloadAuthorization,
  type DownloadDependencies,
  type InstallationRelease,
  type ReleaseArtifact,
} from "../lib/installation-downloads.ts";

function fixture() {
  let now = Date.parse("2026-10-16T12:00:00Z"),
    owner: string | null = "clerk-owner";
  const grants = new Map<string, DownloadAuthorization>(),
    signed: (string | undefined)[] = [];
  const release: InstallationRelease = {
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
  const deps: DownloadDependencies = {
    owner: async () => owner,
    account: async () => ({
      id: "mar-account",
      owner: "clerk-owner",
      revision: 0,
      createdAt: new Date(now).toISOString(),
    }),
    limit: async () => {},
    release: async () => release,
    installation: async () => null,
    destination: async () => null,
    profileReady: async () => {},
    profile: async (id) => ({ id: Number(id), login: "admin", type: "User" }),
    save: async (hash, grant) => {
      grants.set(hash, grant);
    },
    load: async (hash) => grants.get(hash) ?? null,
    sign: async (artifact) => {
      signed.push(artifact.version);
      return "https://downloads.s3.us-east-1.amazonaws.com/private?temporary-signature";
    },
    now: () => now,
  };
  const start = (
    body: unknown = {
      use: "commercial",
      confirmed: true,
      admin_id: 77,
      aws_account_id: "123456789012",
      region: "us-east-1",
    },
    origin = "https://multiagentreviewer.com",
  ) =>
    handleInstallationDownload(
      new Request("https://multiagentreviewer.com/api/account/install", {
        method: "POST",
        headers: { Origin: origin, "Content-Type": "application/json" },
        body: JSON.stringify(body),
      }),
      deps,
    );
  const download = (token: string, kind = "release") =>
    handleInstallationDownload(
      new Request(
        `https://multiagentreviewer.com/api/installation-downloads/${kind}`,
        { headers: { Authorization: `Bearer ${token}` } },
      ),
      deps,
    );
  return {
    deps,
    grants,
    signed,
    release,
    start,
    download,
    signOut() {
      owner = null;
    },
    advance(ms: number) {
      now += ms;
    },
  };
}
test("private installation requires existing account authentication and same-origin approval", async () => {
  const f = fixture();
  assert.equal(
    (
      await f.start(
        { use: "commercial", confirmed: true },
        "https://attacker.example",
      )
    ).status,
    403,
  );
  f.signOut();
  assert.equal((await f.start()).status, 401);
  assert.equal(f.grants.size, 0);
  assert.equal((await f.download("x".repeat(43))).status, 401);
  assert.deepEqual(f.signed, []);
});
test("download authorization is narrow, release-pinned and independent of later browser sign-out", async () => {
  const f = fixture(),
    response = await f.start();
  assert.equal(response.status, 200);
  const value = await response.json();
  assert.match(value.installation_id, /^[a-f\d-]{36}$/);
  assert.match(value.token, /^[A-Za-z\d_-]{43}$/);
  const hash = createHash("sha256").update(value.token).digest("hex");
  assert.equal(f.grants.get(hash)?.account, "mar-account");
  assert.equal(f.grants.get(hash)?.installation, value.installation_id);
  assert.equal(f.grants.get(hash)?.use, "commercial");
  assert.equal(
    JSON.stringify([...f.grants.values()]).includes(value.token),
    false,
  );
  f.signOut();
  assert.equal((await f.download(value.token)).status, 200);
  assert.deepEqual(f.signed, ["immutable-release"]);
  assert.equal((await f.download(value.token, "worker")).status, 200);
  assert.equal(
    (await f.download(value.token, "../../other-release")).status,
    404,
  );
  f.advance(8 * 3600_000);
  assert.equal((await f.download(value.token)).status, 401);
});
test("installer rejects AWS, GitHub and review metadata at the download boundary", async () => {
  const f = fixture();
  for (const body of [
    { admin_id: 123 },
    { aws_account: "123456789012" },
    { repository: "private/repo" },
    { release_id: "other" },
  ])
    assert.equal((await f.start(body)).status, 400);
  assert.equal(f.grants.size, 0);
});
test("missing declaration or unqualified distribution never returns a launch authorization", async () => {
  const f = fixture();
  assert.equal((await f.start({})).status, 409);
  assert.equal(
    (await f.start({ use: "noncommercial", confirmed: false })).status,
    409,
  );
  assert.equal(
    (await f.start({ use: "invalid", confirmed: true })).status,
    409,
  );
  f.release.qualified = false;
  assert.equal((await f.start()).status, 503);
  f.release.qualified = true;
  f.release.artifacts.worker.version = "";
  assert.equal((await f.start()).status, 503);
  assert.equal(f.grants.size, 0);
});
test("storage failure is explicit and does not return a successful download", async () => {
  const f = fixture();
  f.deps.save = async () => {
    throw new Error("private storage details");
  };
  const old = console.error,
    logs: string[] = [];
  console.error = (value) => logs.push(String(value));
  try {
    const response = await f.start();
    assert.equal(response.status, 503);
    assert.match((await response.json()).message, /downloads are unavailable/);
    assert.doesNotMatch(logs.join(""), /private storage details|Bearer/);
  } finally {
    console.error = old;
  }
});

test("installation authorization is independent of licensed-profile query availability", async () => {
  const original = { ...process.env };
  let queries = 0;
  const server = createServer(async (request, response) => {
    const chunks = [];
    for await (const chunk of request) chunks.push(chunk);
    const input = JSON.parse(Buffer.concat(chunks).toString());
    const target = String(request.headers["x-amz-target"] ?? "");
    response.setHeader("Content-Type", "application/x-amz-json-1.1");
    if (target.endsWith(".Query")) {
      queries++;
      response.writeHead(400);
      response.end(JSON.stringify({ __type: "AccessDeniedException" }));
      return;
    }
    if (target.endsWith(".GetItem")) {
      response.end(
        JSON.stringify({
          Item: input.Key.pk.S.startsWith("owner/")
            ? { id: { S: "mar-account" } }
            : {
                id: { S: "mar-account" },
                owner: { S: "clerk-owner" },
                revision: { N: "4" },
                createdAt: { S: "2026-10-16T00:00:00Z" },
              },
        }),
      );
      return;
    }
    response.end("{}");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  try {
    Object.assign(process.env, {
      MAR_AWS_REGION: "us-east-1",
      MAR_ACCOUNT_TABLE: "synthetic",
      AWS_ENDPOINT_URL_DYNAMODB: `http://127.0.0.1:${address.port}`,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    const f = fixture(),
      deps = installationDownloads();
    deps.owner = f.deps.owner;
    deps.release = f.deps.release;
    deps.destination = async () => null;
    deps.profileReady = f.deps.profileReady;
    deps.profile = f.deps.profile;
    const result = await handleInstallationDownload(
      new Request("https://multiagentreviewer.com/api/account/install", {
        method: "POST",
        headers: {
          Origin: "https://multiagentreviewer.com",
          "Content-Type": "application/json",
        },
        body: JSON.stringify({
          use: "commercial",
          confirmed: true,
          admin_id: 77,
          aws_account_id: "123456789012",
          region: "us-east-1",
        }),
      }),
      deps,
    );
    assert.equal(
      result.status,
      200,
      JSON.stringify(await result.clone().json()),
    );
    assert.ok((await result.json()).installation_id);
    assert.equal(
      queries,
      0,
      "unrelated licensed-profile outage must not block installation authorization",
    );
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test("profile authentication fails closed before reserving an installation and profile is bearer/binding scoped", async () => {
  const f = fixture();
  delete f.deps.profileReady;
  assert.equal((await f.start()).status, 503);
  assert.equal(f.grants.size, 0);
  f.deps.profileReady = async () => {};
  const launch = await (await f.start()).json();
  assert.equal(launch.installer_interface, 5);
  let calls = 0;
  f.deps.profileLimit = async () => {};
  f.deps.profile = async (id) => {
    calls++;
    assert.equal(typeof id, "number");
    return { id: id as number, login: "approved", type: "User" };
  };
  const profile = (
    token = launch.token,
    value: unknown = {
      installation_id: launch.installation_id,
      release_id: launch.release_id,
      admin_id: 77,
    },
  ) =>
    handleInstallationDownload(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/profile",
        {
          method: "POST",
          headers: {
            Authorization: `Bearer ${token}`,
            "Content-Type": "application/json",
          },
          body: JSON.stringify(value),
        },
      ),
      f.deps,
    );
  assert.equal((await profile("")).status, 401);
  assert.equal((await profile("s".repeat(43))).status, 401);
  assert.equal(
    (
      await profile(launch.token, {
        installation_id: "other",
        release_id: launch.release_id,
        admin_id: 77,
      })
    ).status,
    403,
  );
  assert.equal(
    (
      await profile(launch.token, {
        installation_id: launch.installation_id,
        release_id: "b".repeat(64),
        admin_id: 77,
      })
    ).status,
    403,
  );
  assert.equal(
    (
      await profile(launch.token, {
        installation_id: launch.installation_id,
        release_id: launch.release_id,
        admin_id: -1,
      })
    ).status,
    400,
  );
  assert.equal(calls, 0);
  const result = await (await profile()).json();
  assert.deepEqual(Object.keys(result).sort(), [
    "expires_at",
    "id",
    "installation_id",
    "login",
    "release_id",
    "type",
  ]);
  assert.equal(result.id, 77);
  assert.equal(calls, 1);
  assert.equal("admin_id" in [...f.grants.values()][0], false);
  f.advance(8 * 3600_000);
  assert.equal((await profile()).status, 401);
  assert.equal(calls, 1);
});

test("machine public organization profiles use the same grant and rate boundary without retaining an organization association", async () => {
  const f = fixture();
  f.release.installer_interface = 5;
  f.deps.profileReady = async () => {};
  const launch = await (await f.start()).json();
  let calls = 0,
    limits = 0;
  f.deps.profileLimit = async () => {
    limits++;
  };
  let result = { id: 42, login: "example-org", type: "Organization" };
  f.deps.profile = async (selector) => {
    calls++;
    assert.equal(selector, "Example-Org");
    return result;
  };
  const input = {
    installation_id: launch.installation_id,
    release_id: launch.release_id,
    organization_login: "Example-Org",
  };
  const request = (body: unknown = input) =>
    handleInstallationDownload(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/profile",
        {
          method: "POST",
          headers: {
            Authorization: `Bearer ${launch.token}`,
            "Content-Type": "application/json",
          },
          body: JSON.stringify(body),
        },
      ),
      f.deps,
    );
  assert.equal((await request()).status, 200);
  for (const change of [
    { id: 0 },
    { id: 1.5 },
    { type: "User" },
    { login: "other" },
  ]) {
    result = { id: 42, login: "example-org", type: "Organization", ...change };
    const response = await request();
    assert.equal(response.status, change.type === "User" ? 400 : 503);
    if (change.type === "User")
      assert.equal((await response.json()).error, "github_type");
  }
  assert.equal((await request({ ...input, admin_id: 77 })).status, 400);
  assert.equal(
    (await request({ ...input, organization_login: "x/y" })).status,
    400,
  );
  assert.equal(
    (await request({ ...input, installation_id: "other" })).status,
    403,
  );
  assert.equal(calls, 5);
  assert.equal(limits, 5);
  f.deps.profileLimit = async () => {
    throw new AccountError(429, "vendor_limit", "Retry later");
  };
  assert.equal((await request()).status, 429);
  assert.equal(calls, 5);
  const grant = [...f.grants.values()][0];
  assert.deepEqual(Object.keys(grant).sort(), [
    "account",
    "expiresAt",
    "installation",
    "owner",
    "release",
    "requestedAt",
    "selection",
    "use",
  ]);
  f.advance(8 * 3600_000);
  assert.equal((await request()).status, 401);
  assert.equal(calls, 5);
});

test("actual authenticated profile transport maps mistyped or personal organization selections to input errors", async () => {
  const { authenticatedPublicProfile } =
    await import("../lib/github-public.ts");
  const f = fixture();
  f.deps.profileReady = async () => {};
  f.deps.profileLimit = async () => {};
  const launch = await (await f.start()).json();
  let status = 200,
    kind = "User",
    login = "example-org";
  f.deps.profile = (selector) =>
    authenticatedPublicProfile(selector, "Organization", {
      credentials: async () => ({ client: "app", secret: "synthetic" }),
      now: Date.now,
      fetch: async () =>
        Response.json(
          status === 404
            ? { message: "Not Found" }
            : { id: 77, login, type: kind },
          { status },
        ),
    });
  const request = () =>
    handleInstallationDownload(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/profile",
        {
          method: "POST",
          headers: {
            Authorization: `Bearer ${launch.token}`,
            "Content-Type": "application/json",
          },
          body: JSON.stringify({
            installation_id: launch.installation_id,
            release_id: launch.release_id,
            organization_login: "example-org",
          }),
        },
      ),
      f.deps,
    );
  for (const type of ["User", "Bot"]) {
    kind = type;
    const response = await request();
    assert.equal(response.status, 400);
    assert.equal((await response.json()).error, "github_type");
  }
  status = 404;
  const notFound = await request();
  assert.equal(notFound.status, 404);
  assert.equal((await notFound.json()).error, "github_not_found");
  status = 200;
  kind = "Organization";
  login = "other";
  assert.equal((await request()).status, 503);
  login = "example-org";
  assert.equal((await request()).status, 200);
});

test("selected administrator and AWS destination are validated display metadata, with lookup after admission limiting", async () => {
  const f = fixture();
  let admitted = false,
    lookups = 0;
  f.deps.limit = async () => {
    admitted = true;
  };
  f.deps.profile = async (id) => {
    assert.equal(admitted, true);
    lookups++;
    return { id: Number(id), login: "canonical-admin", type: "User" };
  };
  const details = {
    use: "commercial",
    confirmed: true,
    admin_id: 77,
    region: "us-east-1",
    aws_account_id: "012345678901",
  };
  for (const invalid of [
    { ...details, aws_account_id: "123" },
    { ...details, region: "https://evil.example" },
    // Well-formed, but not an offered region: the saved selection would be invalid.
    { ...details, region: "eu-north-1" },
    { ...details, admin_id: -1 },
    { ...details, administrator_login: "forged" },
  ]) {
    assert.equal((await f.start(invalid)).status, 400);
  }
  assert.equal((await f.start({ ...details, confirmed: false })).status, 409);
  assert.equal(lookups, 0);
  const response = await f.start(details);
  assert.equal(response.status, 200);
  const result = await response.json();
  assert.deepEqual(result.selection, {
    administrator: { id: 77, login: "canonical-admin" },
    awsAccountId: "012345678901",
    region: "us-east-1",
  });
  assert.equal(result.created_at, "2026-10-16T12:00:00.000Z");
  assert.equal(lookups, 1);
  assert.equal("portal" in result.selection, false);
  assert.equal("dashboard_url" in result.selection, false);
});

function catalogFixture(t: TestContext) {
  const f = fixture(),
    original = process.env;
  t.after(() => (process.env = original));
  t.mock.method(console, "error", () => {});
  const entry = (version: string, bundle_id: string) => {
    const pin = (file: string, { sha256, bytes }: ReleaseArtifact) => ({
      url: `https://cdn.example/releases/${version}/${bundle_id}/${sha256}/${file}`,
      sha256,
      bytes,
    });
    const worker = pin("worker", f.release.artifacts.worker);
    const release = pin("release.json", f.release.artifacts.release);
    return { version, bundle_id, worker, release };
  };
  const v1 = entry("v1.0.0", "d".repeat(64)),
    v2 = entry("v2.0.0", "e".repeat(64));
  const catalog = (...entries: unknown[]) =>
    JSON.stringify({ protocol: "mar-lifecycle/2", entries });
  process.env = {
    ...original,
    MAR_AWS_REGION: "us-west-2",
    MAR_ACCOUNT_TABLE: "synthetic",
    MAR_UPGRADE_CATALOG: catalog({ ...v2, withdrawn: true }, v1),
    MAR_ARTIFACT_BUCKET: "artifacts",
    MAR_INSTALLATION_BUCKET: "",
    MAR_INSTALLATION_TEMPLATE_URL: f.release.template_url,
    AWS_ACCESS_KEY_ID: "synthetic",
    AWS_SECRET_ACCESS_KEY: "synthetic",
  };
  f.deps.release = (saved) => installationDownloads().release(saved);
  f.deps.sign = (artifact) => installationDownloads().sign(artifact);
  return { ...f, v1, v2, catalog };
}

test("promotion changes fresh installs and keeps issued downloads pinned", async (t) => {
  const { start, download, v1, v2, catalog, grants } = catalogFixture(t);
  const first = await (await start()).json();
  assert.equal(first.version, v1.version);
  assert.equal(first.release_id, v1.bundle_id);
  process.env.MAR_UPGRADE_CATALOG = catalog(v2, v1);
  assert.equal((await (await start()).json()).version, v2.version);
  const origin = "https://artifacts.s3.us-east-1.amazonaws.com";
  for (const kind of ["worker", "release"] as const) {
    const response = await download(first.token, kind);
    const { url, ...pin } = await response.json();
    const { url: source, ...expected } = v1[kind];
    assert.ok(url.startsWith(origin + new URL(source).pathname + "?"));
    assert.deepEqual(pin, expected);
  }

  const { worker } = v1;
  const valid = process.env;
  const invalidCatalogs = [
    "",
    "{",
    catalog({ ...v1, withdrawn: true }),
    catalog({ ...v2, worker }, v1),
    catalog({ ...v1, worker: { ...worker, sha256: [worker.sha256] } }),
    catalog(v1).replace("https:", "http:"),
    catalog(v1).replace("https://", "https://a:b@"),
  ];
  for (const override of [
    { MAR_ARTIFACT_BUCKET: "" },
    { MAR_INSTALLATION_TEMPLATE_URL: "https://s3.amazonaws.com/x" },
    ...invalidCatalogs.map((MAR_UPGRADE_CATALOG) => ({ MAR_UPGRADE_CATALOG })),
  ]) {
    process.env = { ...valid, ...override };
    const result = await start();
    assert.equal(result.status, 503);
    assert.equal((await result.json()).error, "installer_not_ready");
  }
  assert.equal(grants.size, 2);
});

test("retry preserves the original destination, administrator and date instead of changing an existing installation", async (t) => {
  const f = catalogFixture(t),
    id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  const selection = {
    administrator: { id: 77, login: "original-admin" },
    awsAccountId: "012345678901",
    region: "us-east-1",
  };
  f.deps.installation = async () => ({
    pk: `installation/${id}`,
    sk: "value",
    version: 2,
    data: {
      id,
      label: "",
      account: "mar-account",
      owner: "clerk-owner",
      status: "unlinked",
      use: "commercial",
      createdAt: "2026-10-01T12:00:00.000Z",
      selection,
      release: f.release,
    },
  });
  f.deps.profile = async (id) => ({
    id: Number(id),
    login: "renamed-admin",
    type: "User",
  });
  const details = {
    use: "commercial",
    confirmed: true,
    installation_id: id,
    admin_id: 77,
    region: "us-east-1",
    aws_account_id: "012345678901",
  };
  assert.equal(
    (await (await f.start(details)).json()).error,
    "installer_not_ready",
  );
  process.env.MAR_INSTALLATION_BUCKET = "earlier";
  assert.equal((await f.start({ ...details, admin_id: 78 })).status, 409);
  assert.equal(
    (await f.start({ ...details, aws_account_id: "999999999999" })).status,
    409,
  );
  assert.equal(
    (await f.start({ ...details, region: "us-east-2" })).status,
    409,
  );
  assert.equal(f.grants.size, 0);
  const result = await (await f.start(details)).json();
  assert.deepEqual(result.selection, selection);
  assert.equal(result.created_at, "2026-10-01T12:00:00.000Z");
  assert.equal(result.installation_id, id);
  assert.equal(result.version, f.release.version);
  const { url } = await (await f.download(result.token, "worker")).json();
  assert.match(
    url,
    /^https:\/\/earlier\.s3\.us-west-2\..*[?&]versionId=immutable-worker(&|$)/,
  );
});

test("Release metadata has a size limit and retry leaves a saved interface-4 grant intact", async () => {
  const f = fixture();
  assert.equal(validRelease(f.release), true);
  const original = JSON.stringify(f.release);
  for (const bytes of [2 * 1024 ** 2 + 1, 40 * 1024 ** 3]) {
    f.release.artifacts.release.bytes = bytes;
    assert.equal(validRelease(f.release), false);
  }
  Object.assign(f.release, JSON.parse(original));
  const launch = await (await f.start()).json();
  assert.equal((await f.download(launch.token, "bundle")).status, 404);
  const grant = [...f.grants.values()][0];
  (grant.release as { installer_interface: number }).installer_interface = 4;
  const saved = JSON.stringify(grant);
  const id = launch.installation_id;
  f.deps.installation = async () => ({
    pk: `installation/${id}`,
    sk: "value",
    version: 0,
    data: {
      id,
      label: "",
      account: "mar-account",
      owner: "clerk-owner",
      status: "unlinked",
      use: "commercial",
      release: grant.release,
      createdAt: grant.requestedAt,
    },
  });
  f.deps.release = async () => JSON.parse(original);
  const retry = await f.start({
    use: "commercial",
    confirmed: true,
    installation_id: id,
    admin_id: 77,
    aws_account_id: "123456789012",
    region: "us-east-1",
  });
  assert.equal(retry.status, 409);
  const retryBody = await retry.json();
  assert.equal(retryBody.error, "unsupported_installer_interface");
  assert.doesNotMatch(retryBody.message, /interface5/i);
  const expired = await f.download("x".repeat(43));
  assert.equal(expired.status, 401);
  const expired2 = await f.download(launch.token);
  // Wait 8h to test cleaned download_expired guidance.
  f.advance(8 * 3600_000);
  const expiredDownload = await f.download(launch.token);
  assert.equal(expiredDownload.status, 401);
  const expiredBody = await expiredDownload.json();
  assert.equal(expiredBody.error, "download_expired");
  assert.doesNotMatch(expiredBody.message, /control\.execution|setup\/\*/i);
  assert.equal(f.grants.size, 1);
  assert.equal(JSON.stringify(grant), saved);
});
