import { execFileSync, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { resolve, join } from "node:path";
import assert from "node:assert/strict";
import { test } from "node:test";
import { verifySetupAWSIdentity } from "../lib/setup-aws-identity.ts";
import { setupIdentity, setupSTS } from "./setup-identity-fixture.ts";

test("setup registration proves the selected AWS account and binds its signature to this exact installation and secret hash", async () => {
  const now = Date.now(),
    id = "c39b4041-1eb8-4811-9654-23ebd3e24a43",
    release = "a".repeat(64),
    digest = "b".repeat(64);
  const selection = {
    awsAccountId: "123456789012",
    region: "us-east-1",
    administrator: { id: 77, login: "admin" },
  };
  const binding = `${id}:${release}:${digest}`,
    identity = setupIdentity(id, release, digest, now);
  let calls = 0;
  const transport = (async (url, options) => {
    calls++;
    assert.equal(
      url,
      "https://sts.us-east-1.amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15",
    );
    assert.equal(options?.method, "GET");
    assert.equal(options?.redirect, "error");
    assert.equal(
      new Headers(options?.headers).get("x-mar-installation"),
      binding,
    );
    return setupSTS()(url, options);
  }) as typeof fetch;
  await verifySetupAWSIdentity(identity, selection, binding, now, transport);
  assert.equal(calls, 1);
  for (const invalid of [
    undefined,
    {},
    { ...identity, "x-mar-installation": `${id}:${release}:${"c".repeat(64)}` },
    {
      ...identity,
      authorization: identity.authorization.replace(";x-mar-installation", ""),
    },
    { ...identity, host: "attacker.invalid" },
    { ...identity, "x-amz-date": "20000101T000000Z" },
    {
      ...identity,
      authorization: identity.authorization.replace("/sts/", "/s3/"),
    },
    {
      ...identity,
      authorization: identity.authorization.replace(
        "/us-east-1/",
        "/eu-west-1/",
      ),
    },
  ]) {
    await assert.rejects(
      verifySetupAWSIdentity(invalid, selection, binding, now, transport),
      (e: any) => e.code === "connection_aws_identity",
    );
  }
  assert.equal(
    calls,
    1,
    "invalid signed requests must never reach any transport",
  );
  await assert.rejects(
    verifySetupAWSIdentity(
      identity,
      selection,
      binding,
      now,
      (async () =>
        new Response(
          `<GetCallerIdentityResponse><Account>123456789012</Account><Arn>arn:aws:sts::123456789012:assumed-role/ReadOnly/test-session</Arn></GetCallerIdentityResponse>`,
        )) as typeof fetch,
    ),
    (e: any) => e.code === "connection_aws_identity",
  );
  await assert.rejects(
    verifySetupAWSIdentity(
      identity,
      selection,
      binding,
      now,
      setupSTS("999999999999"),
    ),
    (e: any) => e.code === "connection_aws_identity",
  );
  await assert.rejects(
    verifySetupAWSIdentity(
      identity,
      selection,
      binding,
      now,
      (async () => new Response("denied", { status: 403 })) as typeof fetch,
    ),
    (e: any) => e.code === "connection_aws_identity",
  );
  await assert.rejects(
    verifySetupAWSIdentity(identity, selection, binding, now, (async () => {
      throw Error("synthetic network failure");
    }) as typeof fetch),
    (e: any) => e.code === "connection_aws_unavailable",
  );
  for (const response of [
    new Response("temporary AWS failure", { status: 503 }),
    new Response(
      "<ErrorResponse><Error><Code>Throttling</Code></Error></ErrorResponse>",
      { status: 400 },
    ),
  ]) {
    await assert.rejects(
      verifySetupAWSIdentity(
        identity,
        selection,
        binding,
        now,
        (async () => response) as typeof fetch,
      ),
      (e: any) => e.code === "connection_aws_unavailable",
    );
  }
  for (const region of ["cn-north-1", "us-gov-west-1", "eu-north-1"])
    await assert.rejects(
      verifySetupAWSIdentity(
        setupIdentity(id, release, digest, now, region),
        { ...selection, region },
        binding,
        now,
        transport,
      ),
      (e: any) => e.code === "connection_aws_identity",
    );
  await assert.rejects(
    verifySetupAWSIdentity(
      identity,
      selection,
      binding,
      now,
      (async () => new Response("x".repeat(8193))) as typeof fetch,
    ),
    (e: any) => e.code === "connection_aws_identity",
  );
});

// The installer's Go AWS SDK signer is compiled from this repository. The
// Node-only website host build has no Go toolchain; CI and local qualification
// do. Only an unavailable go executable (ENOENT) skips: any other failure to
// run the fixture, and a missing or invalid fixture after it runs, fails.
test("the real installer AWS SDK signature crosses the website registration boundary", (t) => {
  const root = resolve(import.meta.dirname, "../.."),
    scratch = join(root, ".agent-layer/tmp");
  // Gitignored scratch may not exist in a fresh checkout.
  mkdirSync(scratch, { recursive: true });
  const directory = mkdtempSync(join(scratch, "setup-identity-contract-"));
  const file = join(directory, "identity.json");
  const binary = join(
    directory,
    process.platform === "win32" ? "signer.test.exe" : "signer.test",
  );
  // Keep identity.json as evidence, but never accumulate the large binary.
  t.after(() => rmSync(binary, { force: true }));
  try {
    // A fresh Go cache must compile the installer and AWS SDK dependencies.
    // Give compilation its own bound instead of consuming the fixture's limit.
    execFileSync(
      "go",
      [
        "test",
        "-c",
        "-tags=browserfixture",
        "-o",
        binary,
        "./internal/browserinstall",
      ],
      {
        cwd: root,
        timeout: 300_000,
        // Show compiler failures rather than hiding them in a captured buffer.
        stdio: ["ignore", "inherit", "inherit"],
      },
    );
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== "ENOENT") throw error;
    t.skip(
      "Requires the Go toolchain (go on PATH) to build the installer's AWS SDK signer fixture.",
    );
    return;
  }
  // This bound covers only execution. A missing binary, failed fixture or
  // timeout is always a failure; only a missing Go toolchain above may skip.
  execFileSync(
    binary,
    ["-test.run=^TestWriteAWSSetupIdentityFixture$", "-test.timeout=30s"],
    {
      // go test runs a test binary from its package directory.
      cwd: join(root, "internal/browserinstall"),
      env: { ...process.env, MAR_SETUP_IDENTITY_FIXTURE: file },
      timeout: 45_000,
      stdio: ["ignore", "inherit", "inherit"],
    },
  );
  const identity = JSON.parse(readFileSync(file, "utf8"));
  return verifySetupAWSIdentity(
    identity,
    {
      awsAccountId: "123456789012",
      region: "us-east-1",
      administrator: { id: 77, login: "admin" },
    },
    `c39b4041-1eb8-4811-9654-23ebd3e24a43:${"a".repeat(64)}:${"b".repeat(64)}`,
    Date.now(),
    setupSTS(),
  );
});

// CloudShell/Lambda preflight signs with botocore. Run its actual
// account_identity source with real botocore and synthetic credentials.
const botocore =
  spawnSync("python3", ["-I", "-c", "import boto3, botocore.auth"]).status ===
  0;
test(
  "the real installer Python SDK signature crosses the website registration boundary",
  { skip: botocore ? false : "Requires python3 with boto3/botocore." },
  () => {
    const root = resolve(import.meta.dirname, "../.."),
      binding = `c39b4041-1eb8-4811-9654-23ebd3e24a43:${"a".repeat(64)}:${"b".repeat(64)}`;
    const signer = `
import ast, json, os, sys, boto3
from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
source = ast.parse(open(sys.argv[1]).read())
function = next(node for node in source.body if isinstance(node, ast.FunctionDef) and node.name == "account_identity")
namespace = {"os": os, "boto3": boto3, "SigV4Auth": SigV4Auth, "AWSRequest": AWSRequest}
exec(compile(ast.Module(body=[function], type_ignores=[]), "preflight.py", "exec"), namespace)
print(json.dumps(namespace["account_identity"]({"installation": "c39b4041-1eb8-4811-9654-23ebd3e24a43", "release": "a" * 64}, "b" * 64)))
`;
    const identity = JSON.parse(
      execFileSync(
        "python3",
        [
          "-I",
          "-c",
          signer,
          join(root, "internal/browserinstall/assets/preflight.py"),
        ],
        {
          env: {
            NODE_ENV: "test",
            PATH: process.env.PATH!,
            AWS_REGION: "us-east-1",
            AWS_ACCESS_KEY_ID: "ASIAEXAMPLE0000000000",
            AWS_SECRET_ACCESS_KEY: "synthetic-secret",
            AWS_SESSION_TOKEN: "synthetic-session-token",
            AWS_CONFIG_FILE: "/dev/null",
            AWS_SHARED_CREDENTIALS_FILE: "/dev/null",
            AWS_EC2_METADATA_DISABLED: "true",
          },
          timeout: 30_000,
          encoding: "utf8",
        },
      ),
    );
    assert.equal(identity["x-mar-installation"], binding);
    assert.equal(identity.host, undefined);
    assert.match(identity.authorization, /SignedHeaders=host;/);
    return verifySetupAWSIdentity(
      identity,
      {
        awsAccountId: "123456789012",
        region: "us-east-1",
        administrator: { id: 77, login: "admin" },
      },
      binding,
      Date.now(),
      setupSTS(),
    );
  },
);
