import { AccountError } from "../../../../lib/account";
import { json, serviceErrors, withErrorPolicy } from "../../../../lib/http";
import { processStripeWebhookRequest } from "../../../../lib/stripe-aws";
import { readRawWebhookBody } from "../../../../lib/stripe-http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

async function handle(request: Request) {
  return withErrorPolicy(serviceErrors("billing_webhook"), async () => {
    if (request.method !== "POST") {
      throw new AccountError(
        405,
        "method_not_allowed",
        "Stripe webhooks must use POST.",
      );
    }
    if (new URL(request.url).search) {
      throw new AccountError(
        400,
        "invalid_request",
        "Webhook requests must not include query parameters.",
      );
    }
    const signature = request.headers.get("stripe-signature") ?? "";
    if (!signature.trim()) {
      throw new AccountError(
        400,
        "invalid_signature",
        "Missing Stripe webhook signature.",
      );
    }
    const rawBody = await readRawWebhookBody(request);
    return json(200, await processStripeWebhookRequest(rawBody, signature));
  });
}

export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as PATCH,
  handle as DELETE,
};
