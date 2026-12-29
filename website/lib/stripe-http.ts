import { AccountError, type AccountRecord } from "./account.ts";
import { data, json, readBytes, sameOrigin, withErrorPolicy } from "./http.ts";
import { licenseFailureDetails } from "./license-errors.ts";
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

export const readRawWebhookBody = (request: Request) =>
  readBytes(
    request,
    MAX_WEBHOOK_BYTES,
    "The webhook payload is too large.",
    "The webhook payload took too long to arrive.",
  );

// Billing keeps the public event name and 503 payload it has always shared
// with licensing.
export function billingBoundary(
  operation: string,
  run: () => Promise<Response>,
) {
  return withErrorPolicy(
    {
      rejected: (_failure, requestId) => ({ request_id: requestId }),
      retryAfter: (failure) =>
        failure.status === 429 ? (failure.retryAfter ?? 60) : undefined,
      log: (failure, requestId) => ({
        event: "licensing_operation_failed",
        operation,
        request_id: requestId,
        ...licenseFailureDetails(failure),
      }),
      unavailable: (requestId) => ({
        error: "licensing_unavailable",
        message:
          "The licensing service is unavailable. Retry shortly; your previous connection and trial are retained.",
        request_id: requestId,
      }),
      unavailableHeaders: { "Retry-After": "5" },
    },
    run,
  );
}

const billingActions = {
  "/api/account/billing": "summary",
  "/api/account/billing/checkout": "checkout",
  "/api/account/billing/portal": "portal",
  "/api/account/billing/quote": "quote",
  "/api/account/billing/seats/add": "seats/add",
  "/api/account/billing/seats/remove": "seats/remove",
  "/api/account/billing/cancel": "cancel",
  "/api/account/billing/restore": "restore",
  "/api/account/billing/sync": "sync",
} as const;
type BillingAction = (typeof billingActions)[keyof typeof billingActions];

export function billingAction(request: Request): BillingAction {
  const url = new URL(request.url);
  if (url.search) {
    badBillingRequest();
  }
  if (!Object.hasOwn(billingActions, url.pathname)) {
    throw new AccountError(
      404,
      "not_found",
      "This billing action does not exist.",
    );
  }
  const action = billingActions[url.pathname as keyof typeof billingActions];
  if (request.method !== (action === "summary" ? "GET" : "POST")) {
    throw new AccountError(
      405,
      "method_not_allowed",
      "This billing action uses a different HTTP method.",
    );
  }
  return action;
}

export async function handleAccountBilling(
  request: Request,
  action: BillingAction,
  service: StripeBillingService,
  account: AccountRecord,
  onInitialCheckout?: () => Promise<void>,
): Promise<Response> {
  if (action === "summary") {
    return json(200, await service.getBillingSummary(account));
  }

  sameOrigin(request);
  const origin = requestOrigin(request);

  switch (action) {
    case "checkout": {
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

    case "portal": {
      const body = await data(request, []);
      void body;
      return json(200, await service.createPortalSession(account, origin));
    }

    case "quote": {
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

    case "seats/add": {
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

    case "seats/remove": {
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

    case "cancel": {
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

    case "restore": {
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

    case "sync": {
      await data(request, []);
      return json(200, await service.syncAccount(account));
    }
  }
}
