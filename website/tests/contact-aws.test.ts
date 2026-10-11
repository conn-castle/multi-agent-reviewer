import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import { handleContact } from "../lib/contact.ts";
import { loadContactDependencies } from "../lib/contact-aws.ts";

test("AWS contact delivery enforces a shared limit and reports an unconfirmed send without retrying", async (context) => {
  const original = { ...process.env };
  const now = Date.now();
  context.mock.method(Date, "now", () => now);
  const errors: string[] = [];
  context.mock.method(console, "info", () => {});
  context.mock.method(console, "error", (value: unknown) =>
    errors.push(String(value)),
  );
  const counters = new Map<string, number>();
  const messages: Record<string, unknown>[] = [];
  let rejectDelivery = false;
  const server = createServer(async (request, response) => {
    const chunks: Buffer[] = [];
    for await (const chunk of request) chunks.push(chunk);
    const input = JSON.parse(Buffer.concat(chunks).toString());
    response.setHeader("content-type", "application/x-amz-json-1.1");
    if (request.headers["x-amz-target"] === "DynamoDB_20120810.UpdateItem") {
      const key: string = input.Key.id.S;
      const attempts = counters.get(key) ?? 0;
      if (attempts >= 5) {
        response.writeHead(400);
        response.end(
          JSON.stringify({ __type: "ConditionalCheckFailedException" }),
        );
      } else {
        counters.set(key, attempts + 1);
        response.end("{}");
      }
    } else if (request.url === "/v2/email/outbound-emails") {
      messages.push(input);
      if (rejectDelivery) {
        response.writeHead(503);
        response.end(JSON.stringify({ message: "Synthetic service failure" }));
      } else response.end(JSON.stringify({ MessageId: "synthetic-message" }));
    } else {
      response.writeHead(400);
      response.end("{}");
    }
  });
  const submission = {
    name: "Test Person",
    email: "sender@example.com",
    topic: "Product question",
    message: "Please explain how the website installation works.",
  };
  async function submit(address = "192.0.2.1") {
    const request = new Request("https://multiagentreviewer.com/api/contact", {
      method: "POST",
      headers: {
        origin: "https://multiagentreviewer.com",
        "content-type": "application/json",
        // The first address is supplied by the caller, the last by CloudFront.
        "x-forwarded-for": `198.51.100.1, ${address}`,
      },
      body: JSON.stringify(submission),
    });
    return handleContact(request, () => loadContactDependencies(request));
  }
  try {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    assert.ok(address && typeof address !== "string");
    Object.assign(process.env, {
      MAR_AWS_REGION: "us-east-1",
      MAR_CONTACT_RATE_LIMIT_TABLE: "synthetic-contact-limits",
      MAR_CONTACT_FROM: "no-reply@example.com",
      MAR_CONTACT_TO: "contact@example.com",
      AWS_ENDPOINT_URL: `http://127.0.0.1:${address.port}`,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    delete process.env.AWS_PROFILE;
    delete process.env.AWS_SESSION_TOKEN;
    delete process.env.AWS_ENDPOINT_URL_DYNAMODB;
    delete process.env.AWS_ENDPOINT_URL_SES_V2;

    const results = await Promise.all(
      Array.from({ length: 6 }, () => submit()),
    );
    assert.deepEqual(
      results.map((result) => result.status).sort(),
      [200, 200, 200, 200, 200, 429],
    );
    assert.equal(messages.length, 5);
    assert.equal(counters.size, 1);
    assert.doesNotMatch([...counters.keys()].join(), /192\.0\.2|sender@/);
    assert.deepEqual(messages[0].Destination, {
      ToAddresses: ["contact@example.com"],
    });
    assert.deepEqual(messages[0].ReplyToAddresses, [submission.email]);
    assert.equal(messages[0].FromEmailAddress, "no-reply@example.com");

    rejectDelivery = true;
    const failure = await submit("192.0.2.2");
    assert.equal(failure.status, 503);
    assert.match((await failure.json()).message, /couldn't confirm/);
    assert.equal(messages.length, 6, "SES must not silently retry a send");
    assert.equal(JSON.parse(errors.at(-1)!).operation, "delivery");
    assert.doesNotMatch(
      errors.join("\n"),
      /sender@example.com|Synthetic service failure/,
    );

    const invalidAddress = await submit("not-an-address");
    assert.equal(invalidAddress.status, 503);
    assert.equal(messages.length, 6);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});
