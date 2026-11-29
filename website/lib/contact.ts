export const contactTopics = [
  "Product question",
  "Billing",
  "Partnership",
  "Privacy",
  "Report a problem",
  "Something else",
] as const;
export type ContactSubmission = {
  name: string;
  email: string;
  topic: (typeof contactTopics)[number];
  message: string;
};
export type ContactDependencies = {
  clientAddress: string;
  rateLimit: { limit(options: { key: string }): Promise<{ success: boolean }> };
  send(submission: ContactSubmission): Promise<void>;
};
const bodyLimit = 6 * (80 + 254 + 30 + 4000) + 1024;
const allowedFields = ["name", "email", "topic", "message", "website"] as const;

function reply(status: number, message: string, errorId?: string) {
  return Response.json(
    { ok: false, message, ...(errorId ? { errorId } : {}) },
    { status, headers: { "Cache-Control": "no-store" } },
  );
}

function parse(value: unknown): ContactSubmission | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const record = value as Record<string, unknown>;
  if (
    ["name", "email", "topic", "message"].some(
      (key) => typeof record[key] !== "string",
    )
  )
    return null;
  const name = (record.name as string).trim();
  const email = (record.email as string).trim();
  const topic = (record.topic as string).trim();
  const message = (record.message as string).trim();
  if (name.length < 2 || name.length > 80 || /[\r\n\x00-\x1f]/.test(name))
    return null;
  if (
    email.length > 254 ||
    !/^[^\s@<>]+@[^\s@<>]+\.[^\s@<>]+$/.test(email) ||
    /[\x00-\x1f]/.test(email)
  )
    return null;
  if (!(contactTopics as readonly string[]).includes(topic)) return null;
  if (message.length < 20 || message.length > 4000) return null;
  return { name, email, topic: topic as ContactSubmission["topic"], message };
}

export async function handleContact(
  request: Request,
  loadDependencies: () => Promise<ContactDependencies>,
  options?: { bodyTimeoutMs?: number },
) {
  const errorId = crypto.randomUUID();
  const started = Date.now();
  function fail(operation: string, error?: unknown) {
    const metadata =
      error && typeof error === "object" && "$metadata" in error
        ? (error.$metadata as { requestId?: string; httpStatusCode?: number })
        : undefined;
    console.error(
      JSON.stringify({
        level: "error",
        event: "contact_failed",
        operation,
        error_name: error instanceof Error ? error.name : undefined,
        aws_request_id: metadata?.requestId,
        aws_http_status: metadata?.httpStatusCode,
        error_id: errorId,
        status: 503,
        duration_ms: Date.now() - started,
      }),
    );
    return reply(
      503,
      operation === "delivery"
        ? "We couldn't confirm your message was sent. Please try again shortly."
        : "Your message was not sent. Please try again shortly.",
      errorId,
    );
  }
  if (request.method !== "POST")
    return reply(405, "Use the contact form to send a message.");
  // Next.js can expose an internal hostname in request.url. The HTTP Host
  // header identifies the address the visitor actually requested.
  const url = new URL(request.url);
  const origin = `${url.protocol}//${request.headers.get("host") ?? url.host}`;
  if (request.headers.get("origin") !== origin)
    return reply(403, "Refresh the page and try again.");
  if (
    request.headers.get("content-type")?.split(";")[0].trim().toLowerCase() !==
    "application/json"
  )
    return reply(415, "Refresh the page and try again.");
  if (!request.body) return reply(400, "Complete every field and try again.");
  const timeoutMs = options?.bodyTimeoutMs ?? 10_000;
  const reader = request.body.getReader();
  let bytes = 0;
  let timedOut = false;
  const chunks: Uint8Array[] = [];
  const timer = setTimeout(() => {
    timedOut = true;
    void reader.cancel().catch(() => {});
  }, timeoutMs);
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (timedOut)
        return reply(
          408,
          "Your message took too long to send. Please try again.",
        );
      if (done) break;
      bytes += value.byteLength;
      if (bytes > bodyLimit) {
        await reader.cancel();
        return reply(
          413,
          "Your message is too large. Use at most 4,000 characters.",
        );
      }
      chunks.push(value);
    }
  } catch {
    if (timedOut)
      return reply(
        408,
        "Your message took too long to send. Please try again.",
      );
    return reply(400, "Your message could not be read. Please try again.");
  } finally {
    clearTimeout(timer);
    reader.releaseLock();
  }
  const body = new Uint8Array(bytes);
  let offset = 0;
  for (const chunk of chunks) {
    body.set(chunk, offset);
    offset += chunk.byteLength;
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(body));
  } catch {
    return reply(400, "Your message could not be read. Please try again.");
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed))
    return reply(
      400,
      "Check your name, email, topic, and message. Use between 20 and 4,000 characters for your message.",
    );
  const record = parsed as Record<string, unknown>;
  if (
    Object.keys(record).some(
      (key) => !(allowedFields as readonly string[]).includes(key),
    )
  )
    return reply(
      400,
      "Check your name, email, topic, and message. Use between 20 and 4,000 characters for your message.",
    );
  if (record.website !== undefined) {
    if (typeof record.website !== "string")
      return reply(
        400,
        "Check your name, email, topic, and message. Use between 20 and 4,000 characters for your message.",
      );
    if (record.website.length > 0) {
      console.info(
        JSON.stringify({
          level: "info",
          event: "contact_honeypot_blocked",
          request_id: errorId,
          status: 200,
          duration_ms: Date.now() - started,
        }),
      );
      return Response.json(
        { ok: true },
        { headers: { "Cache-Control": "no-store" } },
      );
    }
  }
  const submission = parse(record);
  if (!submission)
    return reply(
      400,
      "Check your name, email, topic, and message. Use between 20 and 4,000 characters for your message.",
    );
  let dependencies: ContactDependencies;
  try {
    dependencies = await loadDependencies();
  } catch (error) {
    return fail("configuration", error);
  }
  const ip = dependencies.clientAddress;
  if (!ip) return fail("client_address");
  try {
    const result = await dependencies.rateLimit.limit({ key: "contact:" + ip });
    if (!result.success)
      return reply(
        429,
        "You have sent too many messages. Wait a minute, then try again.",
      );
  } catch (error) {
    return fail("rate_limit", error);
  }
  try {
    await dependencies.send(submission);
  } catch (error) {
    return fail("delivery", error);
  }
  console.info(
    JSON.stringify({
      level: "info",
      event: "contact_sent",
      request_id: errorId,
      status: 200,
      duration_ms: Date.now() - started,
    }),
  );
  return Response.json(
    { ok: true },
    { headers: { "Cache-Control": "no-store" } },
  );
}
