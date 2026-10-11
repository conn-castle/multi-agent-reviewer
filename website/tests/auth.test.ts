import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import { authenticationConfigured } from "../lib/auth.ts";

test("request authentication reads a decrypted Clerk secret without placing it in output", async (context) => {
  const original = { ...process.env };
  let now = Date.now();
  context.mock.method(Date, "now", () => now);
  const calls: unknown[] = [];
  const errors: string[] = [];
  let dependencyUnavailable = false;
  context.mock.method(console, "error", (value: unknown) =>
    errors.push(String(value)),
  );
  let parameter = {
    Type: "SecureString",
    Value: "sk_test_SyntheticServerCredential",
  };
  const server = createServer(async (request, response) => {
    const chunks: Buffer[] = [];
    for await (const chunk of request) chunks.push(chunk);
    calls.push(JSON.parse(Buffer.concat(chunks).toString()));
    if (dependencyUnavailable) {
      response.writeHead(503, {
        "content-type": "application/x-amz-json-1.1",
        "x-amzn-requestid": "fixture-ssm-request",
      });
      response.end(
        JSON.stringify({
          __type: "ServiceUnavailable",
          message: "SyntheticServerCredential must stay private",
        }),
      );
      return;
    }
    response.writeHead(200, {
      "content-type": "application/x-amz-json-1.1",
    });
    response.end(JSON.stringify({ Parameter: parameter }));
  });
  try {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    assert.ok(address && typeof address !== "string");
    Object.assign(process.env, {
      NEXT_RUNTIME: "nodejs",
      MAR_AWS_REGION: "us-east-1",
      MAR_CLERK_SECRET_PARAMETER: "/test/website/clerk",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_example",
      AWS_ENDPOINT_URL_SSM: `http://127.0.0.1:${address.port}`,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    delete process.env.CLERK_SECRET_KEY;
    delete process.env.AWS_PROFILE;
    delete process.env.AWS_SESSION_TOKEN;

    process.env.NEXT_PHASE = "phase-production-build";
    await authenticationConfigured();
    assert.deepEqual(calls, []);
    assert.equal(process.env.CLERK_SECRET_KEY, undefined);

    delete process.env.NEXT_PHASE;
    await authenticationConfigured();
    assert.equal(process.env.CLERK_SECRET_KEY, parameter.Value);
    assert.deepEqual(calls, [
      { Name: "/test/website/clerk", WithDecryption: true },
    ]);
    assert.deepEqual(errors, []);

    for (const invalid of [
      { Type: "String", Value: "sk_test_SyntheticServerCredential" },
      { Type: "SecureString", Value: "sk_live_fixture" },
    ]) {
      delete process.env.CLERK_SECRET_KEY;
      parameter = invalid;
      assert.equal(await authenticationConfigured(), false);
      assert.equal(process.env.CLERK_SECRET_KEY, undefined);
      assert.equal(
        JSON.parse(errors.at(-1)!).event,
        "website_auth_configuration_failed",
      );
      assert.equal(JSON.parse(errors.at(-1)!).level, "error");
      const count: number = calls.length;
      assert.deepEqual(
        await Promise.all(
          Array.from({ length: 5 }, () => authenticationConfigured()),
        ),
        Array(5).fill(false),
      );
      assert.equal(calls.length, count);
      now += 5001;
    }
    parameter = {
      Type: "SecureString",
      Value: "sk_test_SyntheticServerCredential",
    };
    assert.deepEqual(
      await Promise.all(
        Array.from({ length: 5 }, () => authenticationConfigured()),
      ),
      Array(5).fill(true),
    );
    assert.equal(process.env.CLERK_SECRET_KEY, parameter.Value);
    delete process.env.CLERK_SECRET_KEY;
    delete process.env.MAR_AWS_REGION;
    assert.equal(await authenticationConfigured(), false);
    assert.equal(JSON.parse(errors.at(-1)!).operation, "configure_client");
    process.env.MAR_AWS_REGION = "us-east-1";
    now += 5001;
    dependencyUnavailable = true;
    assert.equal(await authenticationConfigured(), false);
    assert.equal(JSON.parse(errors.at(-1)!).operation, "read_parameter");
    assert.equal(
      JSON.parse(errors.at(-1)!).aws_request_id,
      "fixture-ssm-request",
    );
    assert.doesNotMatch(errors.join("\n"), /SyntheticServerCredential/);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});
