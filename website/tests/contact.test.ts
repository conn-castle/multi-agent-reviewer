import assert from "node:assert/strict";
import { test } from "node:test";
import { handleContact, type ContactSubmission } from "../lib/contact.ts";

const valid = {
  name: "Test Person",
  email: "person@example.com",
  topic: "Product question",
  message: "I would like to understand how the website works.",
};
function request(body: unknown = valid, headers: Record<string, string> = {}) {
  return new Request("https://multiagentreviewer.com/api/contact", {
    method: "POST",
    headers: {
      origin: "https://multiagentreviewer.com",
      "content-type": "application/json",
      ...headers,
    },
    body: typeof body === "string" ? body : JSON.stringify(body),
  });
}
function dependencies(overrides: object = {}) {
  const delivered: ContactSubmission[] = [];
  return {
    delivered,
    load: async () => ({
      clientAddress: "192.0.2.1",
      rateLimit: { limit: async () => ({ success: true }) },
      send: async (submission: ContactSubmission) => {
        delivered.push(submission);
      },
      ...overrides,
    }),
  };
}

test("same-origin contact request delivers once, with normalized fields, before success", async () => {
  const fixture = dependencies();
  const response = await handleContact(
    request({
      ...valid,
      name: " Test Person ",
      message: " " + valid.message + " ",
    }),
    fixture.load,
  );
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { ok: true });
  assert.equal(response.headers.get("cache-control"), "no-store");
  assert.deepEqual(fixture.delivered, [valid]);
});

test("untrusted origins and missing origins do not call the delivery service", async () => {
  for (const origin of ["https://attacker.example", "", "null"]) {
    const fixture = dependencies();
    const response = await handleContact(
      request(valid, { origin }),
      fixture.load,
    );
    assert.equal(response.status, 403);
    assert.deepEqual(fixture.delivered, []);
  }
});

test("contact validates the visitor's requested host even when the framework URL is internal", async () => {
  for (const origin of [
    "https://multiagentreviewer.com",
    "https://attacker.example",
    "http://multiagentreviewer.com",
  ]) {
    const fixture = dependencies();
    const response = await handleContact(
      new Request("https://internal.example:3000/api/contact", {
        method: "POST",
        headers: {
          host: "multiagentreviewer.com",
          origin,
          "content-type": "application/json",
        },
        body: JSON.stringify(valid),
      }),
      fixture.load,
    );
    const sameOrigin = origin === "https://multiagentreviewer.com";
    assert.equal(response.status, sameOrigin ? 200 : 403);
    assert.deepEqual(fixture.delivered, sameOrigin ? [valid] : []);
  }
});

test("invalid contact submissions are rejected without delivery", async () => {
  for (const body of [
    "{",
    null,
    [],
    { ...valid, name: ["Test Person"] },
    { ...valid, email: "user@example.com\r\nBcc:other@example.com" },
    { ...valid, name: "Test\r\nPerson" },
    { ...valid, topic: "An unlisted topic" },
    { ...valid, message: "short" },
    { ...valid, message: "x".repeat(4001) },
  ]) {
    const fixture = dependencies();
    const response = await handleContact(request(body), fixture.load);
    assert.equal(response.status, 400, JSON.stringify(body));
    assert.deepEqual(fixture.delivered, []);
  }
});

test("contact request body is bounded without trusting Content-Length", async () => {
  const fixture = dependencies();
  const response = await handleContact(
    request(" ".repeat(40000)),
    fixture.load,
  );
  assert.equal(response.status, 413);
  assert.deepEqual(fixture.delivered, []);
});

test("rate limit rejects the request before delivery", async () => {
  const fixture = dependencies({
    rateLimit: { limit: async () => ({ success: false }) },
  });
  const response = await handleContact(request(), fixture.load);
  assert.equal(response.status, 429);
  assert.deepEqual(fixture.delivered, []);
});

test("configuration, rate limit and delivery failures surface an error ID without logging message contents", async (context) => {
  const errors: string[] = [];
  context.mock.method(console, "error", (value: unknown) => {
    errors.push(String(value));
  });
  const fail = async () => {
    throw new Error("Private payload must not be logged: " + valid.message);
  };
  for (const load of [
    fail,
    dependencies({ clientAddress: "" }).load,
    dependencies({ rateLimit: { limit: fail } }).load,
    dependencies({ send: fail }).load,
  ]) {
    const response = await handleContact(request(), load);
    assert.equal(response.status, 503);
    const body = await response.json();
    assert.equal(body.ok, false);
    assert.match(body.errorId, /^[0-9a-f-]{36}$/);
    const record = JSON.parse(errors.at(-1)!);
    assert.equal(record.error_id, body.errorId);
    assert.equal(record.status, 503);
  }
  assert.equal(
    errors.some(
      (value) => value.includes(valid.message) || value.includes(valid.email),
    ),
    false,
  );
});

test("unsupported content types and request methods cannot deliver messages", async () => {
  const fixture = dependencies();
  assert.equal(
    (
      await handleContact(
        request(valid, { "content-type": "text/plain" }),
        fixture.load,
      )
    ).status,
    415,
  );
  assert.equal(
    (
      await handleContact(
        new Request("https://multiagentreviewer.com/api/contact"),
        fixture.load,
      )
    ).status,
    405,
  );
  assert.deepEqual(fixture.delivered, []);
});

test("an ambiguous delivery failure is not reported as a confirmed non-delivery", async (context) => {
  const errors: string[] = [];
  context.mock.method(console, "error", (value: unknown) =>
    errors.push(String(value)),
  );
  const fixture = dependencies({
    send: async () => {
      throw Object.assign(new Error("Private mail service response"), {
        name: "ServiceUnavailableException",
        $metadata: { requestId: "aws-request-example", httpStatusCode: 503 },
      });
    },
  });
  const response = await handleContact(request(), fixture.load);
  const body = await response.json();
  assert.equal(response.status, 503);
  assert.match(body.message, /couldn't confirm/);
  const record = JSON.parse(errors.at(-1)!);
  assert.equal(record.aws_request_id, "aws-request-example");
  assert.equal(record.error_name, "ServiceUnavailableException");
  assert.doesNotMatch(errors.join("\n"), /Private mail service response/);
});
