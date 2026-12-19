import { AccountError, type AccountRecord } from "./account.ts";
import { data, json, sameOrigin } from "./license-http.ts";
import { requestOrigin } from "./request-origin.ts";
import type { StripeBillingService } from "./stripe-billing.ts";

const MAX_WEBHOOK_BYTES = 262_144;

function badBillingRequest(code = "invalid_request", message?: string): never {
  throw new AccountError(
    400,
    code,
    message ?? "The billing request is incomplete or unsupported.",
  );
}

function assertRevision(value: unknown): number {
  if (!Number.isSafeInteger(value) || (value as number) < 0) {
    badBillingRequest(
      "revision",
      "Refresh your saved account before making billing changes.",
    );
  }
  return value as number;
}

function assertPositiveInt(
  value: unknown,
  code: string,
  message: string,
): number {
  if (!Number.isSafeInteger(value) || (value as number) <= 0) {
    badBillingRequest(code, message);
  }
  return value as number;
}

function assertNonEmptyString(
  value: unknown,
  code: string,
  message: string,
  maxLength = 128,
): string {
  if (typeof value !== "string" || !value.trim() || value.length > maxLength) {
    badBillingRequest(code, message);
  }
  return value.trim();
}

export async function readRawWebhookBody(
  request: Request,
  maximum = MAX_WEBHOOK_BYTES,
): Promise<Buffer> {
  if (!request.body) return Buffer.alloc(0);
  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0;
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    void reader.cancel();
  }, 10_000);
  try {
    while (true) {
      const result = await reader.read();
      if (timedOut) {
        throw new AccountError(
          408,
          "request_timeout",
          "The webhook payload took too long to arrive.",
        );
      }
      if (result.done) break;
      length += result.value.byteLength;
      if (length > maximum) {
        await reader.cancel();
        throw new AccountError(
          413,
          "request_too_large",
          "The webhook payload is too large.",
        );
      }
      chunks.push(result.value);
    }
  } finally {
    clearTimeout(timer);
    reader.releaseLock();
  }
  return Buffer.concat(chunks);
}

const KNOWN_BILLING_ROUTES = new Map<string, "GET" | "POST">([
  ["/api/account/billing", "GET"],
  ["/api/account/billing/checkout", "POST"],
  ["/api/account/billing/portal", "POST"],
  ["/api/account/billing/quote", "POST"],
  ["/api/account/billing/seats/add", "POST"],
  ["/api/account/billing/seats/remove", "POST"],
  ["/api/account/billing/cancel", "POST"],
  ["/api/account/billing/restore", "POST"],
  ["/api/account/billing/sync", "POST"],
]);

export function validateBillingRouteBoundary(request: Request): {
  pathname: string;
  method: "GET" | "POST";
} {
  const url = new URL(request.url);
  if (url.search) {
    badBillingRequest();
  }
  const expectedMethod = KNOWN_BILLING_ROUTES.get(url.pathname);
  if (!expectedMethod) {
    throw new AccountError(
      404,
      "not_found",
      "This billing action does not exist.",
    );
  }
  if (request.method !== expectedMethod) {
    throw new AccountError(
      405,
      "method_not_allowed",
      "This billing action uses a different HTTP method.",
    );
  }
  return { pathname: url.pathname, method: expectedMethod };
}

export async function handleAccountBilling(
  request: Request,
  service: StripeBillingService,
  account: AccountRecord,
  onInitialCheckout?: () => Promise<void>,
): Promise<Response> {
  const { pathname, method } = validateBillingRouteBoundary(request);
  if (method === "GET") {
    return json(200, await service.getBillingSummary(account));
  }

  sameOrigin(request);
  const origin = requestOrigin(request);

  switch (pathname) {
    case "/api/account/billing/checkout": {
      const body = await data(request, ["revision"]);
      const revision = assertRevision(body.revision);
      return json(
        200,
        await service.createCheckoutSession(
          account,
          origin,
          revision,
          onInitialCheckout,
        ),
      );
    }

    case "/api/account/billing/portal": {
      const body = await data(request, []);
      void body;
      return json(200, await service.createPortalSession(account, origin));
    }

    case "/api/account/billing/quote": {
      const body = await data(request, ["revision", "login"]);
      const revision = assertRevision(body.revision);
      const login = assertNonEmptyString(
        body.login,
        "github_username",
        "Enter a GitHub username.",
        64,
      );
      return json(
        200,
        await service.createProrationQuote(account, { revision, login }),
      );
    }

    case "/api/account/billing/seats/add": {
      const body = await data(request, [
        "revision",
        "login",
        "id",
        "quote_id",
        "confirmed",
      ]);
      const revision = assertRevision(body.revision);
      const login = assertNonEmptyString(
        body.login,
        "github_username",
        "Enter a GitHub username.",
        64,
      );
      const id = assertPositiveInt(
        body.id,
        "github_id",
        "Look up the GitHub account again.",
      );
      const quoteId =
        body.quote_id === undefined
          ? undefined
          : assertNonEmptyString(
              body.quote_id,
              "quote_required",
              "Invalid proration quote identifier.",
              128,
            );
      if (body.confirmed !== true) {
        badBillingRequest(
          "confirmation_required",
          "Confirm the seat addition before continuing.",
        );
      }
      const result = await service.commitSeatAdd(account, {
        revision,
        login,
        id,
        ...(quoteId ? { quote_id: quoteId } : {}),
        confirmed: true,
      });
      return json(result.status === "requires_action" ? 202 : 200, result);
    }

    case "/api/account/billing/seats/remove": {
      const body = await data(request, ["revision", "id", "confirmed"]);
      const revision = assertRevision(body.revision);
      const id = assertPositiveInt(
        body.id,
        "github_id",
        "Invalid GitHub account ID.",
      );
      if (body.confirmed !== true) {
        badBillingRequest(
          "confirmation_required",
          "Confirm removing this seat before continuing.",
        );
      }
      return json(
        200,
        await service.removeSeatAndScheduleReduction(account, {
          revision,
          id,
          confirmed: true,
        }),
      );
    }

    case "/api/account/billing/cancel": {
      const body = await data(request, ["revision", "confirmed"]);
      const revision = assertRevision(body.revision);
      if (body.confirmed !== true) {
        badBillingRequest(
          "confirmation_required",
          "Confirm canceling your renewal.",
        );
      }
      return json(
        200,
        await service.cancelRenewal(account, { revision, confirmed: true }),
      );
    }

    case "/api/account/billing/restore": {
      const body = await data(request, ["revision", "confirmed"]);
      const revision = assertRevision(body.revision);
      if (body.confirmed !== true) {
        badBillingRequest(
          "confirmation_required",
          "Confirm restoring your renewal.",
        );
      }
      return json(
        200,
        await service.restoreRenewal(account, { revision, confirmed: true }),
      );
    }

    case "/api/account/billing/sync": {
      await data(request, []);
      return json(200, await service.syncAccount(account));
    }

    default:
      throw new AccountError(
        404,
        "not_found",
        "This billing action does not exist.",
      );
  }
}
