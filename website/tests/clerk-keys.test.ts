import assert from "node:assert/strict";
import { test } from "node:test";
import { randomUUID } from "node:crypto";
import { ClerkKeys } from "../lib/licensing-aws.ts";
import { safely } from "../lib/license-http.ts";
import type { Link } from "../lib/licensing.ts";

test("multiple installations and reconnect create lasting candidates without retiring the working key", async () => {
  const previous = globalThis.fetch;
  const names = new Set<string>();
  const resources: Record<string, unknown>[] = [];
  globalThis.fetch = async (input, options) => {
    assert.equal(String(input), "https://api.clerk.com/v1/api_keys");
    assert.equal(options?.method, "POST");
    const body = JSON.parse(String(options?.body));
    if (names.has(body.name))
      return Response.json(
        { errors: [{ code: "token_creation_conflict" }] },
        { status: 409 },
      );
    names.add(body.name);
    const key = {
      id: randomUUID(),
      subject: body.subject,
      scopes: body.scopes,
      claims: body.claims,
      revoked: false,
      expired: false,
      expiration:
        body.seconds_until_expiration === null
          ? null
          : Date.now() + body.seconds_until_expiration * 1000,
      secret: "synthetic-key-for-contract-fixture",
    };
    resources.push(key);
    return Response.json(key);
  };
  try {
    const keys = new ClerkKeys("synthetic-clerk-backend-key");
    const installation = randomUUID();
    const link = (id: string): Link => ({
      id: randomUUID(),
      installation: id,
      label: "",
      owner: "synthetic-owner",
      account: randomUUID(),
      claimHash: "synthetic-hash",
      status: "approved",
      expires: Date.now() + 900_000,
    });
    const first = await keys.create(link(installation));
    const second = await keys.create(link(randomUUID()));
    const reconnect = await keys.create(link(installation));
    assert.equal(first.expiration, null);
    assert.equal(second.expiration, null);
    assert.equal(reconnect.expiration, null);
    assert.equal(resources.length, 3);
    assert.ok(resources.every((key) => key.revoked === false));
  } finally {
    globalThis.fetch = previous;
  }
});

test("provider configuration failures remain actionable in diagnostics without leaking provider messages or credentials", async () => {
  const previous = globalThis.fetch,
    previousLog = console.error;
  const logs: string[] = [];
  const secret = "synthetic-secret-that-must-never-be-logged";
  globalThis.fetch = async () =>
    Response.json(
      {
        errors: [
          {
            code: "feature_not_enabled",
            message: secret,
            long_message: secret,
          },
        ],
      },
      { status: 403 },
    );
  console.error = (value) => logs.push(String(value));
  try {
    const keys = new ClerkKeys(secret);
    const response = await safely("license", async () => {
      await keys.verify(secret);
      return Response.json({});
    });
    assert.equal(response.status, 503);
    const log = JSON.parse(logs[0]);
    assert.equal(log.dependency_status, 403);
    assert.deepEqual(log.dependency_codes, ["feature_not_enabled"]);
    assert.ok(log.request_id);
    assert.ok(!logs.join("").includes(secret));
    assert.ok(!JSON.stringify(await response.json()).includes(secret));
  } finally {
    globalThis.fetch = previous;
    console.error = previousLog;
  }
});

test("non-JSON Clerk failures retain HTTP diagnostics without exposing their body", async () => {
  const previous = globalThis.fetch,
    previousLog = console.error;
  const logs: string[] = [];
  const secret = "synthetic-private-gateway-page";
  globalThis.fetch = async () =>
    new Response(`<html>${secret}</html>`, { status: 502 });
  console.error = (value) => logs.push(String(value));
  try {
    const response = await safely("license", async () => {
      await new ClerkKeys(secret).verify(secret);
      return Response.json({});
    });
    assert.equal(response.status, 503);
    const log = JSON.parse(logs[0]);
    assert.equal(log.dependency_status, 502);
    assert.equal(log.dependency_operation, "POST /api_keys/verify");
    assert.ok(!logs.join("").includes(secret));
    assert.ok(!JSON.stringify(await response.json()).includes(secret));
  } finally {
    globalThis.fetch = previous;
    console.error = previousLog;
  }
});
