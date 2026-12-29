import assert from "node:assert/strict";
import test from "node:test";
import {
  authenticatedPublicProfile,
  ProfileError,
  profileCredentials,
} from "../lib/github-public.ts";

test("OAuth application transport pins origin, Basic authentication, redirect refusal and public schema", async () => {
  let calls = 0;
  const profile = await authenticatedPublicProfile(77, true, {
    credentials: async () => ({ client: "app", secret: "synthetic" }),
    now: Date.now,
    fetch: async (url, options) => {
      calls++;
      assert.equal(url, "https://api.github.com/user/77");
      assert.equal(options?.redirect, "error");
      assert.equal(options?.cache, "no-store");
      assert.equal(
        new Headers(options?.headers).get("Authorization"),
        "Basic " + Buffer.from("app:synthetic").toString("base64"),
      );
      return Response.json({
        id: 77,
        login: "approved",
        type: "User",
        name: "Public Name",
        email: null,
        private_key: "never forwarded",
      });
    },
  });
  assert.deepEqual(profile, {
    id: 77,
    login: "approved",
    type: "User",
    name: "Public Name",
    email: null,
  });
  assert.equal(calls, 1);
});
test("profile errors distinguish rate limits, rejected app credentials and invalid identities without bodies", async () => {
  for (const [status, headers, body, code, retry] of [
    [401, {}, { message: "sensitive" }, "github_configuration", undefined],
    [403, {}, { message: "sensitive" }, "github_configuration", undefined],
    [
      403,
      { "x-ratelimit-remaining": "0", "x-ratelimit-reset": "2000" },
      {},
      "github_limit",
      1000,
    ],
    [403, { "retry-after": "1800" }, {}, "github_limit", 1800],
    [
      429,
      { "retry-after": "99999999999999999" },
      {},
      "github_retry_unusable",
      undefined,
    ],
    [503, {}, {}, "github_unavailable", 60],
    [404, {}, {}, "github_not_found", undefined],
    [
      200,
      {},
      { id: 88, login: "wrong", type: "User" },
      "github_response_invalid",
      undefined,
    ],
    [200, {}, { id: 77, login: "bot", type: "Bot" }, "github_bot", undefined],
    [
      200,
      {},
      { id: 77, login: "org", type: "Organization" },
      "github_organization",
      undefined,
    ],
  ] as const) {
    await assert.rejects(
      authenticatedPublicProfile(77, true, {
        credentials: async () => ({ client: "app", secret: "synthetic" }),
        now: () => 1_000_000,
        fetch: async () => Response.json(body, { status, headers }),
      }),
      (error) =>
        error instanceof ProfileError &&
        error.code === code &&
        error.retryAfter === retry &&
        !error.message.includes("sensitive"),
    );
  }
  await assert.rejects(
    authenticatedPublicProfile(77, true, {
      credentials: async () => ({ client: "app", secret: "synthetic" }),
      now: Date.now,
      fetch: async () => new Response("x".repeat(65537)),
    }),
    (error) =>
      error instanceof ProfileError && error.code === "github_response_invalid",
  );
});
test("missing production credential configuration fails closed without any upstream fallback", async (t) => {
  const original = process.env.MAR_GITHUB_OAUTH_CLIENT_ID;
  delete process.env.MAR_GITHUB_OAUTH_CLIENT_ID;
  t.after(() => {
    if (original === undefined) delete process.env.MAR_GITHUB_OAUTH_CLIENT_ID;
    else process.env.MAR_GITHUB_OAUTH_CLIENT_ID = original;
  });
  let calls = 0;
  t.mock.method(globalThis, "fetch", async () => {
    calls++;
    return Response.json({});
  });
  await assert.rejects(
    profileCredentials(),
    (error) =>
      error instanceof ProfileError && error.code === "github_configuration",
  );
  await assert.rejects(authenticatedPublicProfile(77, true));
  assert.equal(calls, 0);
});

test("runtime credential resolution requires the configured SecureString and never probes GitHub during presence checks", async (t) => {
  const { SSMClient, GetParameterCommand } =
    await import("@aws-sdk/client-ssm");
  const keys = [
    "MAR_GITHUB_OAUTH_CLIENT_ID",
    "MAR_GITHUB_OAUTH_SECRET_PARAMETER",
    "MAR_AWS_REGION",
  ];
  const before = Object.fromEntries(keys.map((key) => [key, process.env[key]]));
  t.after(() => {
    for (const key of keys) {
      if (before[key] === undefined) delete process.env[key];
      else process.env[key] = before[key];
    }
  });
  Object.assign(process.env, {
    MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
    MAR_GITHUB_OAUTH_SECRET_PARAMETER: "/test/profile",
    MAR_AWS_REGION: "us-east-1",
  });
  let expectedParameter = "/test/profile";
  let type = "String",
    value = "a".repeat(40),
    reads = 0;
  t.mock.method(SSMClient.prototype, "send", async (command: unknown) => {
    assert.ok(command instanceof GetParameterCommand);
    assert.deepEqual(command.input, {
      Name: expectedParameter,
      WithDecryption: true,
    });
    reads++;
    return { Parameter: { Type: type, Value: value } };
  });
  t.mock.method(globalThis, "fetch", async () => {
    throw new Error("presence check performed a live probe");
  });
  await assert.rejects(
    profileCredentials(),
    (error) =>
      error instanceof ProfileError && error.code === "github_configuration",
  );
  type = "SecureString";
  value = "invalid";
  await assert.rejects(
    profileCredentials(),
    (error) =>
      error instanceof ProfileError && error.code === "github_configuration",
  );
  value = "a".repeat(40);
  assert.equal((await profileCredentials()).client, "Ov23li0TX4SVLsZcnvo7");
  await profileCredentials();
  assert.equal(reads, 3);
  expectedParameter = "/test/changed-profile";
  process.env.MAR_GITHUB_OAUTH_SECRET_PARAMETER = expectedParameter;
  type = "String";
  await assert.rejects(profileCredentials(), ProfileError);
  type = "SecureString";
  await profileCredentials();
  assert.equal(reads, 5);
  process.env.MAR_AWS_REGION = "us-west-2";
  type = "String";
  const failures = await Promise.allSettled([
    profileCredentials(),
    profileCredentials(),
  ]);
  const requestIds = failures.map((result) => {
    assert.ok(result.status === "rejected");
    assert.ok(result.reason instanceof ProfileError);
    return result.reason.requestId;
  });
  assert.notEqual(requestIds[0], requestIds[1]);
  assert.equal(reads, 6);
});

test("organization mode authenticates one exact public login while account-management mode still rejects organizations", async () => {
  const transport = {
    credentials: async () => ({ client: "app", secret: "synthetic" }),
    now: Date.now,
    fetch: async (url: unknown, options?: RequestInit) => {
      assert.equal(url, "https://api.github.com/users/Example-Org");
      assert.ok(
        new Headers(options?.headers)
          .get("Authorization")
          ?.startsWith("Basic "),
      );
      return Response.json({
        id: 42,
        login: "example-org",
        type: "Organization",
      });
    },
  };
  assert.equal(
    (await authenticatedPublicProfile("Example-Org", "Organization", transport))
      .id,
    42,
  );
  await assert.rejects(
    authenticatedPublicProfile("Example-Org", false, transport),
    (e) => e instanceof ProfileError && e.code === "github_organization",
  );
  await assert.rejects(
    authenticatedPublicProfile("Example-Org", "Organization", {
      ...transport,
      fetch: async () =>
        Response.json({ id: 42, login: "other", type: "Organization" }),
    }),
    ProfileError,
  );
});

test("operator profile diagnostics retain correlation and classification without credentials or upstream bodies", async (t) => {
  const logs: string[] = [];
  t.mock.method(console, "error", (line: string) => {
    logs.push(line);
  });
  const secret = "sensitive-oauth-secret";
  await assert.rejects(
    authenticatedPublicProfile(77, true, {
      credentials: async () => ({ client: "app", secret }),
      now: Date.now,
      fetch: async () =>
        Response.json(
          { message: "private upstream body" },
          { status: 403, headers: { "x-github-request-id": "ABCD:1234" } },
        ),
    }),
    ProfileError,
  );
  assert.equal(logs.length, 1);
  const diagnostic = JSON.parse(logs[0]);
  assert.equal(diagnostic.event, "github_public_profile_failed");
  assert.equal(diagnostic.code, "github_configuration");
  assert.equal(diagnostic.upstream_request_id, "ABCD:1234");
  assert.match(diagnostic.request_id, /^[a-f\d-]{36}$/);
  assert.equal(logs[0].includes(secret), false);
  assert.equal(logs[0].includes("private upstream body"), false);
  assert.equal(
    logs[0].includes(Buffer.from(`app:${secret}`).toString("base64")),
    false,
  );
});

test("bare secondary-limit evidence is bounded, private and uses the documented one-minute minimum", async (t) => {
  const logs: string[] = [];
  t.mock.method(console, "error", (value: string) => logs.push(value));
  for (const [message, code, retry] of [
    [
      "You have exceeded a secondary rate limit. Please wait before you try again.",
      "github_limit",
      60,
    ],
    ["API rate limit exceeded for this request.", "github_limit", 60],
    [
      "Resource not accessible by integration",
      "github_configuration",
      undefined,
    ],
  ] as const) {
    await assert.rejects(
      authenticatedPublicProfile(77, true, {
        credentials: async () => ({ client: "app", secret: "synthetic" }),
        now: Date.now,
        fetch: async () => Response.json({ message }, { status: 403 }),
      }),
      (e) =>
        e instanceof ProfileError && e.code === code && e.retryAfter === retry,
    );
    assert.equal(logs.join(" ").includes(message), false);
  }
  await assert.rejects(
    authenticatedPublicProfile(77, true, {
      credentials: async () => ({ client: "app", secret: "synthetic" }),
      now: Date.now,
      fetch: async () =>
        Response.json(
          {
            message:
              "You have exceeded a secondary rate limit." + "x".repeat(65536),
          },
          { status: 403 },
        ),
    }),
    (e) => e instanceof ProfileError && e.code === "github_configuration",
  );
  await assert.rejects(
    authenticatedPublicProfile("example-org", "Organization", {
      credentials: async () => ({ client: "app", secret: "synthetic" }),
      now: Date.now,
      fetch: async () =>
        Response.json({ id: 77, login: "example-org", type: "User" }),
    }),
    (e) =>
      e instanceof ProfileError && e.status === 400 && e.code === "github_type",
  );
});

test("transient credential reads retry while missing, denied and invalid credentials fail closed with safe diagnostics", async (t) => {
  const { SSMClient } = await import("@aws-sdk/client-ssm");
  const keys = [
    "MAR_GITHUB_OAUTH_CLIENT_ID",
    "MAR_GITHUB_OAUTH_SECRET_PARAMETER",
    "MAR_AWS_REGION",
  ];
  const before = Object.fromEntries(keys.map((key) => [key, process.env[key]]));
  t.after(() => {
    for (const key of keys) {
      if (before[key] === undefined) delete process.env[key];
      else process.env[key] = before[key];
    }
  });
  Object.assign(process.env, {
    MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
    MAR_AWS_REGION: "us-east-1",
  });
  let failure: unknown;
  t.mock.method(SSMClient.prototype, "send", async () => {
    throw failure;
  });
  const logs: string[] = [];
  t.mock.method(console, "error", (line: string) => logs.push(line));
  const cases = [
    { name: "ThrottlingException" },
    { name: "TimeoutError" },
    { name: "Error", code: "ECONNRESET" },
    { name: "ServiceUnavailable", $metadata: { httpStatusCode: 503 } },
    { name: "AccessDeniedException" },
    { name: "ParameterNotFound" },
    { name: "ValidationException" },
  ];
  for (let i = 0; i < cases.length; i++) {
    process.env.MAR_GITHUB_OAUTH_SECRET_PARAMETER = `/test/transient-${i}`;
    failure = {
      ...cases[i],
      message: "SECRET MUST NEVER BE LOGGED",
      $metadata: {
        ...("$metadata" in cases[i] ? cases[i].$metadata : {}),
        requestId: "safe-request-id",
      },
    };
    const transient = i < 4;
    await assert.rejects(
      profileCredentials(),
      (e) =>
        e instanceof ProfileError &&
        e.code ===
          (transient ? "github_unavailable" : "github_configuration") &&
        e.retryAfter === (transient ? 60 : undefined),
    );
  }
  assert.equal(logs.length, cases.length);
  assert.equal(logs.join(" ").includes("SECRET MUST NEVER BE LOGGED"), false);
  assert.equal(
    logs.every((line) => JSON.parse(line).operation === "SSM.GetParameter"),
    true,
  );
});
