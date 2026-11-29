import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  existsSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test, { type TestContext } from "node:test";
import {
  GetParameterCommand,
  PutParameterCommand,
  SSMClient,
} from "@aws-sdk/client-ssm";
import { GetCallerIdentityCommand, STSClient } from "@aws-sdk/client-sts";
import {
  checkGitHubCredentials,
  provisionGitHubCredentials,
  CredentialReadinessError,
} from "../lib/github-credential-readiness.ts";

const config = {
  MAR_AWS_ACCOUNT_ID: "555566667777",
  MAR_AWS_REGION: "us-east-1",
  MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
  MAR_GITHUB_OAUTH_SECRET_PARAMETER:
    "/mar/website/production/github-oauth-client-secret",
};
const arn =
  "arn:aws:ssm:us-east-1:555566667777:parameter" +
  config.MAR_GITHUB_OAUTH_SECRET_PARAMETER;
const callerArn =
  "arn:aws:sts::555566667777:assumed-role/HostingServiceRole/BuildSession";
const requestId = "a1b2c3d4-1234-5678-9012-abcdef123456";
const secret = "a".repeat(40);
const sentinel = "SENSITIVE_PROVIDER_BODY_DO_NOT_LOG";
const parameter = () => ({
  ARN: arn,
  Name: config.MAR_GITHUB_OAUTH_SECRET_PARAMETER,
  Type: "SecureString",
  Version: 3,
  Value: secret,
});
const awsError = (name: string) =>
  Object.assign(new Error(sentinel + secret), { name });
function fixture(t: TestContext) {
  const calls: string[] = [];
  const logs: string[] = [];
  let stored: ReturnType<typeof parameter> | undefined = parameter();
  let account = config.MAR_AWS_ACCOUNT_ID;
  let identityArn: string | undefined = callerArn;
  let identityError: Error | undefined;
  let writeEffect: (() => { Version?: number }) | undefined;
  let readError: Error | undefined;
  let response = () =>
    Response.json(
      { id: 583231, login: "octocat", type: "User" },
      {
        headers: {
          "x-ratelimit-limit": "5000",
          "x-ratelimit-resource": "core",
        },
      },
    );
  t.mock.method(console, "error", (...args: unknown[]) =>
    logs.push(args.join(" ")),
  );
  t.mock.method(
    STSClient.prototype,
    "send",
    async (command: unknown, options: { abortSignal?: AbortSignal }) => {
      assert.ok(command instanceof GetCallerIdentityCommand);
      assert.ok(options.abortSignal);
      calls.push("identity");
      if (identityError) throw identityError;
      return { Account: account, Arn: identityArn };
    },
  );
  t.mock.method(
    SSMClient.prototype,
    "send",
    async (command: unknown, options: { abortSignal?: AbortSignal }) => {
      assert.ok(options.abortSignal);
      if (command instanceof GetParameterCommand) {
        calls.push("read");
        assert.deepEqual(command.input, {
          Name: config.MAR_GITHUB_OAUTH_SECRET_PARAMETER,
          WithDecryption: true,
        });
        if (readError) throw readError;
        if (!stored) throw awsError("ParameterNotFound");
        return { Parameter: { ...stored } };
      }
      assert.ok(command instanceof PutParameterCommand);
      calls.push("write");
      assert.equal(command.input.Overwrite, false);
      assert.equal(command.input.Type, "SecureString");
      assert.equal(
        command.input.Name,
        config.MAR_GITHUB_OAUTH_SECRET_PARAMETER,
      );
      assert.equal(command.input.Value, secret);
      assert.equal(stored, undefined);
      if (writeEffect) return writeEffect();
      stored = parameter();
      return { Version: stored.Version };
    },
  );
  t.mock.method(
    globalThis,
    "fetch",
    async (url: string | URL | Request, init?: RequestInit) => {
      calls.push("probe");
      assert.equal(url, "https://api.github.com/user/583231");
      assert.equal(init?.redirect, "error");
      assert.equal(init?.cache, "no-store");
      assert.ok(init?.signal);
      assert.equal(
        new Headers(init?.headers).get("Authorization"),
        "Basic " +
          Buffer.from(
            config.MAR_GITHUB_OAUTH_CLIENT_ID + ":" + stored?.Value,
          ).toString("base64"),
      );
      return response();
    },
  );
  t.after(() => {
    const output = logs.join("\n");
    for (const sensitive of [
      sentinel,
      secret,
      Buffer.from(config.MAR_GITHUB_OAUTH_CLIENT_ID + ":" + secret).toString(
        "base64",
      ),
    ])
      assert.equal(output.includes(sensitive), false);
  });
  return {
    calls,
    logs,
    setStored: (p: typeof stored) => {
      stored = p;
    },
    setAccount: (a: string) => {
      account = a;
    },
    setCallerArn: (value: string | undefined) => {
      identityArn = value;
    },
    setIdentityError: (error: Error) => {
      identityError = error;
    },
    setWriteEffect: (effect: () => { Version?: number }) => {
      writeEffect = effect;
    },
    setReadError: (e: Error) => {
      readError = e;
    },
    setResponse: (r: typeof response) => {
      response = r;
    },
  };
}
const rejects = async (work: Promise<unknown>, code: string) =>
  assert.rejects(work, (error) => {
    assert.ok(error instanceof CredentialReadinessError);
    assert.equal(error.code, code);
    assert.equal(error.message.includes(sentinel), false);
    assert.equal(error.message.includes(secret), false);
    return true;
  });
test("readiness freshly decrypts exact SSM binding and probes canonical persisted credentials each run", async (t) => {
  const f = fixture(t);
  const result = await checkGitHubCredentials(config);
  assert.deepEqual(result, {
    status: "ready",
    scope: "caller-identity-only",
    callerArn,
    account: config.MAR_AWS_ACCOUNT_ID,
    region: "us-east-1",
    parameterArn: arn,
    version: 3,
    clientID: config.MAR_GITHUB_OAUTH_CLIENT_ID,
    appID: 1000000,
    probe: {
      id: 583231,
      type: "User",
      authenticated: true,
      quota: 5000,
      resource: "core",
    },
  });
  f.setStored({ ...parameter(), Value: "b".repeat(40), Version: 4 });
  assert.equal((await checkGitHubCredentials(config)).version, 4);
  assert.deepEqual(f.calls, [
    "identity",
    "read",
    "probe",
    "identity",
    "read",
    "probe",
  ]);
  assert.equal(JSON.stringify(result).includes(secret), false);
});
test("wrong caller account and wrong app prevent all parameter reads/writes", async (t) => {
  const f = fixture(t);
  f.setAccount("111122223333");
  await rejects(checkGitHubCredentials(config), "account_mismatch");
  await rejects(provisionGitHubCredentials(secret, config), "account_mismatch");
  assert.deepEqual(f.calls, ["identity", "identity"]);
  await rejects(
    provisionGitHubCredentials(secret, {
      ...config,
      MAR_GITHUB_OAUTH_CLIENT_ID: "different-app",
    }),
    "client_configuration",
  );
  await rejects(
    checkGitHubCredentials({ ...config, MAR_AWS_ACCOUNT_ID: undefined }),
    "account_configuration",
  );
  await rejects(
    provisionGitHubCredentials("not-a-secret", config),
    "stdin_invalid",
  );
  assert.deepEqual(f.calls, ["identity", "identity"]);
});
test("SSM absence/access/decrypt/service failures block readiness with sanitized errors", async (t) => {
  for (const [name, code] of [
    ["ParameterNotFound", "parameter_missing"],
    ["AccessDeniedException", "aws_access_denied"],
    ["InvalidKeyId", "aws_access_denied"],
    ["ThrottlingException", "aws_unavailable"],
    ["ExpiredToken", "aws_identity_unavailable"],
    [sentinel + "\ninvalid", "aws_unclassified"],
  ]) {
    await t.test(
      name.startsWith(sentinel) ? "unknown SDK error" : name,
      async (t) => {
        const f = fixture(t);
        f.setReadError(awsError(name));
        await rejects(checkGitHubCredentials(config), code);
        assert.deepEqual(f.calls, ["identity", "read"]);
      },
    );
  }
});
test("AWS diagnostics preserve safe type/request ID while only explicit transient failures advise a delay", async (t) => {
  const cases: {
    label: string;
    name: string;
    code?: string;
    status?: number;
    expected: string;
    retry?: number;
  }[] = [
    {
      label: "SSM validation",
      name: "ValidationException",
      expected: "aws_configuration",
    },
    {
      label: "hierarchy mismatch",
      name: "HierarchyTypeMismatchException",
      expected: "aws_configuration",
    },
    {
      label: "parameter limit",
      name: "ParameterLimitExceeded",
      expected: "aws_configuration",
    },
    {
      label: "concurrent updates",
      name: "TooManyUpdates",
      expected: "aws_configuration",
    },
    {
      label: "disabled key",
      name: "KMSDisabledException",
      expected: "aws_configuration",
    },
    {
      label: "SSO token failure",
      name: "TokenProviderError",
      expected: "aws_identity_unavailable",
    },
    {
      label: "unknown SDK error",
      name: "UnexpectedAWSError",
      expected: "aws_unclassified",
    },
    {
      label: "HTTP 400",
      name: "Error",
      status: 400,
      expected: "aws_unclassified",
    },
    {
      label: "denied read",
      name: "AccessDeniedException",
      expected: "aws_access_denied",
    },
    {
      label: "throttling",
      name: "ThrottlingException",
      expected: "aws_unavailable",
      retry: 60,
    },
    {
      label: "timeout",
      name: "TimeoutError",
      expected: "aws_unavailable",
      retry: 60,
    },
    {
      label: "abort",
      name: "AbortError",
      expected: "aws_unavailable",
      retry: 60,
    },
    {
      label: "network code",
      name: "Error",
      code: "ECONNRESET",
      expected: "aws_unavailable",
      retry: 60,
    },
    {
      label: "HTTP 429",
      name: "Error",
      status: 429,
      expected: "aws_unavailable",
      retry: 60,
    },
    {
      label: "HTTP 503",
      name: "Error",
      status: 503,
      expected: "aws_unavailable",
      retry: 60,
    },
  ];
  for (const c of cases)
    await t.test(c.label, async (t) => {
      const f = fixture(t);
      f.setReadError(
        Object.assign(awsError(c.name), {
          code: c.code,
          $metadata: { requestId, httpStatusCode: c.status },
        }),
      );
      await assert.rejects(checkGitHubCredentials(config), (error) => {
        assert.ok(error instanceof CredentialReadinessError);
        assert.equal(error.code, c.expected);
        assert.equal(error.errorType, c.name);
        assert.equal(error.requestId, requestId);
        assert.equal(error.retryAfter, c.retry);
        assert.equal(JSON.stringify(error).includes(sentinel), false);
        assert.equal(JSON.stringify(error).includes(secret), false);
        if (c.expected === "aws_unclassified")
          assert.match(error.message, /Investigate before retrying/);
        return true;
      });
      assert.deepEqual(f.calls, ["identity", "read"]);
    });
  await t.test(
    "invalid SDK identifiers and secret-shaped identifiers cannot enter diagnostics",
    async (t) => {
      const f = fixture(t);
      for (const value of [sentinel + "\ninvalid", secret, "x".repeat(101)]) {
        f.setReadError(
          Object.assign(awsError(value), { $metadata: { requestId: value } }),
        );
        await assert.rejects(checkGitHubCredentials(config), (error) => {
          assert.ok(error instanceof CredentialReadinessError);
          assert.equal(error.code, "aws_unclassified");
          assert.equal(error.errorType, "UnknownError");
          assert.equal(error.requestId, undefined);
          assert.equal(error.retryAfter, undefined);
          return true;
        });
      }
    },
  );
  await t.test(
    "STS failure retains safe diagnostics and never accesses SSM",
    async (t) => {
      const f = fixture(t);
      f.setIdentityError(
        Object.assign(awsError("AccessDenied"), { $metadata: { requestId } }),
      );
      await assert.rejects(
        provisionGitHubCredentials(secret, config),
        (error) => {
          assert.ok(error instanceof CredentialReadinessError);
          assert.equal(error.errorType, "AccessDenied");
          assert.equal(error.requestId, requestId);
          assert.equal(error.retryAfter, undefined);
          return true;
        },
      );
      assert.deepEqual(f.calls, ["identity"]);
    },
  );
});
test("caller ARN must be safe and bound to the expected partition/account before parameter access", async (t) => {
  for (const invalid of [
    undefined,
    "not-an-arn",
    callerArn.replace("555566667777", "111122223333"),
    callerArn.replace("arn:aws:", "arn:aws-cn:"),
    callerArn.replace(":sts:", ":s3:"),
    callerArn + "\n" + sentinel,
    callerArn + "x".repeat(2048),
  ]) {
    await t.test(
      invalid === undefined ? "missing ARN" : "invalid ARN",
      async (t) => {
        const f = fixture(t);
        f.setCallerArn(invalid);
        await rejects(
          checkGitHubCredentials(config),
          "caller_identity_invalid",
        );
        await rejects(
          provisionGitHubCredentials(secret, config),
          "caller_identity_invalid",
        );
        assert.deepEqual(f.calls, ["identity", "identity"]);
      },
    );
  }
  await t.test(
    "IAM user principal is retained exactly in receipt",
    async (t) => {
      const f = fixture(t);
      const user = "arn:aws:iam::555566667777:user/operators/website-admin";
      f.setCallerArn(user);
      assert.equal((await checkGitHubCredentials(config)).callerArn, user);
    },
  );
});
test("SSM type, secret format, version and exact account/region/path/name binding are required", async (t) => {
  for (const invalid of [
    { Type: "String" },
    { Value: "bad" },
    { Version: 0 },
    { Version: 1.5 },
    { ARN: arn.replace("555566667777", "111122223333") },
    { ARN: arn.replace("us-east-1", "us-west-2") },
    { ARN: arn + "other" },
    { Name: "/different" },
  ]) {
    await t.test(JSON.stringify(invalid), async (t) => {
      const f = fixture(t);
      f.setStored({ ...parameter(), ...invalid });
      await rejects(checkGitHubCredentials(config), "parameter_invalid");
      assert.deepEqual(f.calls, ["identity", "read"]);
    });
  }
});
test("GitHub rejected/denied/transient/rate/malformed/wrong identities and anonymous success all block", async (t) => {
  const cases = [
    [401, {}, { message: sentinel }, "github_credentials_rejected"],
    [403, {}, { message: sentinel }, "github_credentials_rejected"],
    [503, {}, { message: sentinel }, "github_unavailable"],
    [
      429,
      { "retry-after": "120" },
      { message: sentinel },
      "github_rate_limited",
    ],
    [
      403,
      { "x-ratelimit-remaining": "0" },
      { message: sentinel },
      "github_rate_limited",
    ],
    [200, {}, { unexpected: sentinel }, "github_response_invalid"],
    [
      200,
      {},
      { id: 583232, login: "wrong", type: "User" },
      "github_response_invalid",
    ],
    [
      200,
      {},
      { id: 583231, login: "bot", type: "Bot" },
      "github_response_invalid",
    ],
    [
      200,
      { "x-ratelimit-limit": "60", "x-ratelimit-resource": "core" },
      { id: 583231, login: "valid", type: "User" },
      "github_authentication_unproven",
    ],
    [
      200,
      {},
      { id: 583231, login: "valid", type: "User" },
      "github_authentication_unproven",
    ],
    [
      200,
      { "x-ratelimit-limit": "5000", "x-ratelimit-resource": "search" },
      { id: 583231, login: "valid", type: "User" },
      "github_authentication_unproven",
    ],
  ] as const;
  for (const [status, headers, body, code] of cases)
    await t.test(status + " " + code + JSON.stringify(headers), async (t) => {
      const f = fixture(t);
      f.setResponse(() => Response.json(body, { status, headers }));
      await rejects(checkGitHubCredentials(config), code);
    });
  await t.test("network provider errors never escape", async (t) => {
    const f = fixture(t);
    f.setResponse(() => {
      throw new Error(sentinel + secret);
    });
    await rejects(checkGitHubCredentials(config), "github_unavailable");
  });
  await t.test("invalid JSON", async (t) => {
    const f = fixture(t);
    f.setResponse(() => new Response(sentinel));
    await rejects(checkGitHubCredentials(config), "github_response_invalid");
  });
});
test("provision creates SecureString without overwrite then reads back and probes canonical value; repeated provisioning verifies only", async (t) => {
  const f = fixture(t);
  f.setStored(undefined);
  const created = await provisionGitHubCredentials(secret, config);
  assert.equal(created.persistence, "created");
  assert.equal(created.equality, true);
  assert.equal(created.version, 3);
  assert.deepEqual(f.calls, ["identity", "read", "write", "read", "probe"]);
  f.calls.length = 0;
  const verified = await provisionGitHubCredentials(secret, config);
  assert.equal(verified.persistence, "verified_existing");
  assert.deepEqual(f.calls, ["identity", "read", "read", "probe"]);
  assert.equal(JSON.stringify(created).includes(secret), false);
});
test("provision refuses a different existing secret and failed readback without overwriting/probing", async (t) => {
  const f = fixture(t);
  f.setStored({ ...parameter(), Value: "b".repeat(40) });
  await rejects(
    provisionGitHubCredentials(secret, config),
    "parameter_conflict",
  );
  assert.deepEqual(f.calls, ["identity", "read"]);
  t.mock.method(SSMClient.prototype, "send", async (command: unknown) => {
    assert.ok(command instanceof GetParameterCommand);
    f.calls.push("readback");
    return {
      Parameter: {
        ...parameter(),
        Value:
          f.calls.filter((x) => x === "readback").length === 1
            ? secret
            : "b".repeat(40),
      },
    };
  });
  await rejects(
    provisionGitHubCredentials(secret, config),
    "readback_mismatch",
  );
  assert.equal(f.calls.includes("write"), false);
  assert.equal(f.calls.includes("probe"), false);
});

test("ambiguous create outcomes stop after exactly one non-overwriting write and never probe", async (t) => {
  for (const kind of [
    "value mismatch",
    "version mismatch",
    "concurrent create",
    "missing write version",
    "zero write version",
  ] as const) {
    await t.test(kind, async (t) => {
      const f = fixture(t);
      f.setStored(undefined);
      f.setWriteEffect(() => {
        f.setStored({
          ...parameter(),
          ...(kind === "value mismatch"
            ? { Value: "b".repeat(40) }
            : kind === "version mismatch"
              ? { Version: 4 }
              : {}),
        });
        if (kind === "concurrent create")
          throw Object.assign(awsError("ParameterAlreadyExists"), {
            $metadata: { requestId },
          });
        return kind === "missing write version"
          ? {}
          : { Version: kind === "zero write version" ? 0 : 3 };
      });
      const mismatched =
        kind === "value mismatch" || kind === "version mismatch";
      const code = mismatched
        ? "readback_mismatch"
        : kind === "concurrent create"
          ? "parameter_conflict"
          : "write_unverified";
      await rejects(provisionGitHubCredentials(secret, config), code);
      assert.deepEqual(
        f.calls,
        mismatched
          ? ["identity", "read", "write", "read"]
          : ["identity", "read", "write"],
      );
      assert.equal(f.calls.filter((call) => call === "write").length, 1);
      assert.equal(f.calls.includes("probe"), false);
      // The fixture asserts Overwrite:false on every write and rejects every
      // SDK command other than GetParameter/PutParameter (including rollback).
    });
  }
});

// Execute the real CLI/build command in a child process. Only the AWS/HTTP SDK
// boundaries are replaced; no live credentials, config files or network access.
const website = fileURLToPath(new URL("../", import.meta.url));
function cliFixture(
  t: TestContext,
  mode: "missing" | "success" | "error" | "create" | "transient" | "unsafe",
) {
  const dir = mkdtempSync(join(tmpdir(), "credential-readiness-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const marker = dir + "/build-invoked";
  const preload = dir + "/preload.mjs";
  const ssm = new URL(
    "../node_modules/@aws-sdk/client-ssm/dist-cjs/index.js",
    import.meta.url,
  ).href;
  const sts = new URL(
    "../node_modules/@aws-sdk/client-sts/dist-cjs/index.js",
    import.meta.url,
  ).href;
  writeFileSync(
    preload,
    `import { SSMClient, GetParameterCommand } from ${JSON.stringify(ssm)};
import { STSClient } from ${JSON.stringify(sts)};
import { writeFileSync } from 'node:fs';
let persisted = ${mode !== "create"};
STSClient.prototype.send = async () => ({Account: '555566667777', Arn: ${JSON.stringify(callerArn)}});
SSMClient.prototype.send = async command => {
 if (${JSON.stringify(mode)} === 'error') throw Object.assign(new Error('${sentinel}'), {$metadata: {requestId: ${JSON.stringify(requestId)}}});
 if (${JSON.stringify(mode)} === 'transient') throw Object.assign(new Error('${sentinel}'), {name: 'ThrottlingException', $metadata: {requestId: ${JSON.stringify(requestId)}}});
 if (${JSON.stringify(mode)} === 'unsafe') throw Object.assign(new Error('${sentinel}'), {name: ${JSON.stringify(sentinel + "\ninvalid")}, $metadata: {requestId: ${JSON.stringify(sentinel + "\ninvalid")}}});
 if (command instanceof GetParameterCommand) {
  if (${JSON.stringify(mode)} === 'missing' || !persisted) throw Object.assign(new Error('${sentinel}'), {name: 'ParameterNotFound'});
  return {Parameter: ${JSON.stringify(parameter())}};
 }
 if(command.input.Overwrite !== false) throw new Error('overwrite forbidden');
 persisted = true;
 return {Version: 3};
};
globalThis.fetch = async () => Response.json({id:583231,login:'octocat',type:'User'}, {headers:{'x-ratelimit-limit':'5000','x-ratelimit-resource':'core'}});
if(process.argv.some(arg => arg.endsWith('runtime-env.mjs') || /(?:next\\/dist\\/bin\\/next|node_modules\\/\\.bin\\/next)$/.test(arg))) { writeFileSync(${JSON.stringify(marker)}, 'started'); process.exit(77); }
`,
  );
  const env = {
    PATH: process.env.PATH,
    NODE_ENV: "test" as const,
    ...config,
    NODE_OPTIONS: `--import=${preload}`,
    AWS_EC2_METADATA_DISABLED: "true",
    npm_config_cache: dir + "/npm-cache",
  };
  return { dir, marker, env };
}
test("CLI emits safe metadata receipt and stdin provision works without secret arguments or files", (t) => {
  for (const [mode, action, input] of [
    ["success", "check", undefined],
    ["create", "provision", secret + "\n"],
  ] as const) {
    const f = cliFixture(t, mode);
    const result = spawnSync(
      process.execPath,
      ["--experimental-strip-types", "scripts/github-credentials.ts", action],
      { cwd: website, env: f.env, input, encoding: "utf8", timeout: 20000 },
    );
    assert.equal(result.status, 0, result.stderr);
    const receipt = JSON.parse(result.stdout);
    assert.equal(receipt.status, "ready");
    assert.equal(receipt.parameterArn, arn);
    assert.equal(receipt.callerArn, callerArn);
    assert.equal(receipt.scope, "caller-identity-only");
    if (action === "provision") assert.equal(receipt.equality, true);
    for (const value of [secret, sentinel])
      assert.equal((result.stdout + result.stderr).includes(value), false);
  }
});
test("CLI refuses secret argv and unexpected raw SDK errors remain sanitized", (t) => {
  const f = cliFixture(t, "error");
  for (const args of [["check"], ["provision", sentinel]]) {
    const result = spawnSync(
      process.execPath,
      ["--experimental-strip-types", "scripts/github-credentials.ts", ...args],
      { cwd: website, env: f.env, encoding: "utf8", timeout: 20000 },
    );
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    assert.equal(result.stderr.includes(sentinel), false);
    assert.match(result.stderr, /aws_unclassified|usage/);
  }
});
test("CLI includes safe AWS diagnostics and only transient failures get retryAfter", (t) => {
  for (const [mode, code, errorType, expectedRequestId, retryAfter] of [
    ["error", "aws_unclassified", "Error", requestId, undefined],
    ["transient", "aws_unavailable", "ThrottlingException", requestId, 60],
    ["unsafe", "aws_unclassified", "UnknownError", undefined, undefined],
  ] as const) {
    const f = cliFixture(t, mode);
    const result = spawnSync(
      process.execPath,
      ["--experimental-strip-types", "scripts/github-credentials.ts", "check"],
      { cwd: website, env: f.env, encoding: "utf8", timeout: 20000 },
    );
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    const output = JSON.parse(result.stderr);
    assert.equal(output.code, code);
    assert.equal(output.errorType, errorType);
    assert.equal(output.requestId, expectedRequestId);
    assert.equal(output.retryAfter, retryAfter);
    assert.equal(result.stderr.includes(sentinel), false);
    assert.equal(result.stderr.includes(secret), false);
  }
});
test("actual Amplify build command stops missing credentials before env generation or website build", (t) => {
  const f = cliFixture(t, "missing");
  const yaml = readFileSync(
    new URL("../../amplify.yml", import.meta.url),
    "utf8",
  );
  const block = yaml
    .split(/\n        build:\s*\n/)[1]
    .split(/\n      artifacts:/)[0];
  const commands = Array.from(
    block.matchAll(/^            - (.+)$/gm),
    (match) => match[1],
  );
  assert.ok(commands.length > 0);
  writeFileSync(
    f.dir + "/package.json",
    readFileSync(new URL("../package.json", import.meta.url)),
  );
  symlinkSync(website + "scripts", f.dir + "/scripts", "dir");
  const result = spawnSync("bash", ["-e", "-c", commands.join("\n")], {
    cwd: f.dir,
    env: f.env,
    encoding: "utf8",
    timeout: 30000,
  });
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, /parameter_missing/);
  assert.equal(existsSync(f.marker), false);
  assert.equal(existsSync(f.dir + "/.env.production"), false);
  assert.equal((result.stdout + result.stderr).includes(secret), false);
  assert.equal((result.stdout + result.stderr).includes(sentinel), false);
});

test("MAR_GITHUB_PROBE_USER_ID accepts valid overrides and rejects invalid probe IDs before AWS access", async (t) => {
  const f = fixture(t);
  for (const invalid of [
    "0",
    "-5",
    "octocat",
    "1.5",
    "0123",
    "9007199254740992",
    " 583231",
  ]) {
    await rejects(
      checkGitHubCredentials({ ...config, MAR_GITHUB_PROBE_USER_ID: invalid }),
      "probe_user_configuration",
    );
  }
  assert.deepEqual(f.calls, []);

  t.mock.method(globalThis, "fetch", async (url: string | URL | Request) => {
    f.calls.push("probe");
    assert.equal(url, "https://api.github.com/user/100001");
    return Response.json(
      { id: 100001, login: "custom-probe", type: "User" },
      {
        headers: {
          "x-ratelimit-limit": "5000",
          "x-ratelimit-resource": "core",
        },
      },
    );
  });
  const overridden = await checkGitHubCredentials({
    ...config,
    MAR_GITHUB_PROBE_USER_ID: "100001",
  });
  assert.equal(overridden.probe.id, 100001);
});
