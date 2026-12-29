// ContactForm bundles this through contact.ts: keep it free of Node imports.
import { licenseFailureDetails } from "./license-errors.ts";
import { AccountError } from "./account.ts";
import { readBoundedBody } from "./request-body.ts";
import { requestOrigin } from "./request-origin.ts";

type HeaderFields = Record<string, string>;
export const responder =
  (defaults: HeaderFields) =>
  (status: number, value: unknown, headers: HeaderFields = {}) =>
    Response.json(value, { status, headers: { ...defaults, ...headers } });
export const json = responder({
  "Cache-Control": "private, no-store",
  "Referrer-Policy": "no-referrer",
  "X-Content-Type-Options": "nosniff",
});

export function reject(status: number, code: string, message: string): never {
  throw new AccountError(status, code, message);
}
export function bad(): never {
  reject(
    400,
    "invalid_request",
    "The request is incomplete or contains unsupported information.",
  );
}

// What one caller logs and returns when its handler throws.
export type ErrorPolicy = {
  respond?: typeof json;
  // Fields added to an AccountError's code and message.
  rejected?(failure: AccountError, requestId: string): Record<string, unknown>;
  retryAfter?(failure: AccountError): number | undefined;
  // Log record and 503 body for any other failure.
  log(
    failure: unknown,
    requestId: string,
  ): { event: string } & Record<string, unknown>;
  unavailable(requestId: string): Record<string, unknown>;
  unavailableHeaders?: HeaderFields;
};
export async function withErrorPolicy(
  policy: ErrorPolicy,
  run: () => Promise<Response>,
) {
  const respond = policy.respond ?? json;
  try {
    return await run();
  } catch (failure) {
    const requestId = crypto.randomUUID();
    if (failure instanceof AccountError) {
      const retryAfter = policy.retryAfter
        ? policy.retryAfter(failure)
        : failure.retryAfter || undefined;
      return respond(
        failure.status,
        {
          error: failure.code,
          message: failure.message,
          ...policy.rejected?.(failure, requestId),
        },
        retryAfter === undefined ? {} : { "Retry-After": String(retryAfter) },
      );
    }
    console.error(
      JSON.stringify({ level: "error", ...policy.log(failure, requestId) }),
    );
    return respond(
      503,
      policy.unavailable(requestId),
      policy.unavailableHeaders,
    );
  }
}

// Licensing and billing share the same public error contract and log event.
export function serviceErrors(
  operation: string | (() => string),
  unavailable = {
    error: "licensing_unavailable",
    message:
      "The licensing service is unavailable. Retry shortly; your previous connection and trial are retained.",
  },
): ErrorPolicy {
  return {
    rejected: (_failure, requestId) => ({ request_id: requestId }),
    retryAfter(failure) {
      if (failure.status !== 429) return;
      const short =
        operation === "claim" ||
        failure.code === "connection_busy" ||
        failure.code === "claim_limit";
      return failure.retryAfter ?? (short ? 2 : 60);
    },
    log: (failure, requestId) => ({
      event: "licensing_operation_failed",
      operation: typeof operation === "string" ? operation : operation(),
      request_id: requestId,
      ...licenseFailureDetails(failure),
    }),
    unavailable: (requestId) => ({ ...unavailable, request_id: requestId }),
    unavailableHeaders: { "Retry-After": "5" },
  };
}

export const isJSONRequest = (request: Request) =>
  request.headers.get("content-type")?.split(";")[0].trim().toLowerCase() ===
  "application/json";
export const parseJSON = (bytes: Uint8Array): unknown =>
  JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
export const isRecord = (value: unknown): value is Record<string, unknown> =>
  Boolean(value) && typeof value === "object" && !Array.isArray(value);

export async function readBytes(
  request: Request,
  maximum = 4096,
  tooLarge = "The request is too large.",
  timedOut = "The request body took too long to arrive.",
) {
  const body = await readBoundedBody(request, maximum, 10_000);
  if (body === 408) reject(408, "request_timeout", timedOut);
  if (body === 413) reject(413, "request_too_large", tooLarge);
  return body;
}
export async function data(
  request: Request,
  allowed: string[],
  maximum?: number,
) {
  if (!isJSONRequest(request))
    reject(415, "content_type", "Send a JSON request.");
  const raw = await readBytes(request, maximum);
  let value: unknown;
  try {
    value = parseJSON(raw);
  } catch {
    bad();
  }
  if (
    !isRecord(value) ||
    Object.keys(value).some((key) => !allowed.includes(key))
  )
    bad();
  return value;
}

export function sameOrigin(
  request: Request,
  message = "Refresh this page before making a change.",
) {
  if (request.headers.get("origin") !== requestOrigin(request))
    reject(403, "origin", message);
}
