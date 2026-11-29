import type Stripe from "stripe";
import { AccountError } from "./account.ts";
import {
  extractSubscriptionIdFromInvoice,
  StripeBillingService,
} from "./stripe-billing.ts";

export type WebhookProcessResult = {
  received: true;
  event_id: string;
  duplicate?: boolean;
  ignored?: boolean;
};

function stringId(
  value: string | { id: string } | null | undefined,
): string | null {
  if (!value) return null;
  return typeof value === "string" ? value : value.id;
}

async function resolveEventTarget(
  event: Stripe.Event,
  service: StripeBillingService,
): Promise<{
  accountId: string | null;
  subscriptionId: string | null;
  customerId: string | null;
  checkoutSessionId: string | null;
}> {
  const obj = event.data.object as unknown as Record<string, unknown>;
  const metadata =
    obj && typeof obj.metadata === "object" && obj.metadata !== null
      ? (obj.metadata as Record<string, string | undefined>)
      : undefined;

  let accountId: string | null = metadata?.mar_account_id ?? null;
  let subscriptionId: string | null = null;
  let customerId: string | null = stringId(
    obj?.customer as string | { id: string } | null | undefined,
  );
  let checkoutSessionId: string | null = null;

  if (event.type.startsWith("checkout.session.")) {
    const session = event.data.object as Stripe.Checkout.Session;
    checkoutSessionId = session.id;
    accountId ??= session.client_reference_id ?? null;
    subscriptionId = stringId(session.subscription);
    customerId ??= stringId(session.customer);
  } else if (event.type.startsWith("customer.subscription.")) {
    const subscription = event.data.object as Stripe.Subscription;
    subscriptionId = subscription.id;
    customerId ??= stringId(subscription.customer);
  } else if (event.type.startsWith("invoice.")) {
    const invoice = event.data.object as Stripe.Invoice;
    subscriptionId = extractSubscriptionIdFromInvoice(invoice);
    customerId ??= stringId(invoice.customer);
    const subMeta = invoice.parent?.subscription_details?.metadata;
    accountId ??= subMeta?.mar_account_id ?? null;
  } else if (event.type.startsWith("subscription_schedule.")) {
    const schedule = event.data.object as Stripe.SubscriptionSchedule;
    subscriptionId = stringId(schedule.subscription);
    customerId ??= stringId(schedule.customer);
  }

  if (!accountId && subscriptionId) {
    accountId = await service.store.findAccountIdBySubscription(subscriptionId);
  }
  if (!accountId && customerId) {
    accountId = await service.store.findAccountIdByCustomer(customerId);
  }

  return { accountId, subscriptionId, customerId, checkoutSessionId };
}

export async function processStripeWebhook(params: {
  rawBody: Buffer | Uint8Array | string;
  signature: string;
  webhookSecret: string;
  service: StripeBillingService;
}): Promise<WebhookProcessResult> {
  const signature = params.signature.trim();
  if (!signature) {
    throw new AccountError(
      400,
      "invalid_signature",
      "Missing Stripe webhook signature.",
    );
  }

  let event: Stripe.Event;
  try {
    event = params.service.stripe.webhooks.constructEvent(
      params.rawBody,
      signature,
      params.webhookSecret,
    );
  } catch {
    throw new AccountError(
      400,
      "invalid_signature",
      "Invalid Stripe webhook signature.",
    );
  }

  const started = await params.service.store.beginWebhookEvent(
    event.id,
    event.type,
    event.created,
  );
  if (started.outcome === "duplicate") {
    return { received: true, event_id: event.id, duplicate: true };
  }
  if (started.outcome === "in_progress" || !started.record) {
    throw new AccountError(
      503,
      "webhook_in_progress",
      "Stripe webhook event is already being processed.",
    );
  }

  try {
    const target = await resolveEventTarget(event, params.service);
    if (!target.accountId) {
      await params.service.store.finishWebhookEvent(
        started.record,
        "processed",
      );
      return { received: true, event_id: event.id, ignored: true };
    }

    const accountId = target.accountId;
    await params.service.store.withBillingLock(accountId, async (lease) => {
      let subscriptionId = target.subscriptionId;
      let checkoutOpId: string | undefined;
      let checkoutPaymentStatus: string | undefined;

      if (target.checkoutSessionId) {
        const session = await params.service.stripe.checkout.sessions.retrieve(
          target.checkoutSessionId,
          { expand: ["subscription"] },
        );
        subscriptionId = stringId(session.subscription) ?? subscriptionId;
        checkoutOpId = session.metadata?.operation_id;
        checkoutPaymentStatus = session.payment_status;
      }

      if (subscriptionId) {
        const storedBilling = await params.service.store.getBilling(accountId);
        const authoritativeSub =
          await params.service.stripe.subscriptions.retrieve(subscriptionId, {
            expand: ["latest_invoice", "pending_update", "schedule"],
          });
        await params.service.reconcileSubscriptionInsideLock({
          lease,
          accountId,
          subscription: authoritativeSub,
          beforeBilling: storedBilling,
          eventCreated: event.created,
        });
      } else {
        await params.service.syncAccountInsideLock(
          accountId,
          lease,
          event.created,
        );
      }

      if (target.checkoutSessionId && !subscriptionId) {
        const storedBilling = await params.service.store.getBilling(accountId);
        if (
          storedBilling &&
          storedBilling.data.openCheckoutSessionId ===
            target.checkoutSessionId &&
          (event.type === "checkout.session.expired" ||
            event.type === "checkout.session.async_payment_failed")
        ) {
          await params.service.store.saveBilling(
            {
              ...storedBilling.data,
              openCheckoutSessionId: null,
              openCheckoutOperationId: null,
              updatedAt: params.service.now(),
            },
            storedBilling,
            { lease },
          );
        }
      }

      if (checkoutOpId) {
        const op = await params.service.store.getOperation(
          accountId,
          checkoutOpId,
        );
        if (op && op.data.status === "pending") {
          const nextStatus =
            event.type === "checkout.session.async_payment_failed" ||
            event.type === "checkout.session.expired"
              ? "failed"
              : checkoutPaymentStatus === "paid" ||
                  event.type === "checkout.session.async_payment_succeeded"
                ? "succeeded"
                : null;
          if (nextStatus) {
            await params.service.store.saveOperation(
              {
                ...op.data,
                status: nextStatus,
                updatedAtMs: params.service.now(),
              },
              op,
              lease,
            );
          }
        }
      }
    });

    await params.service.store.finishWebhookEvent(started.record, "processed");
    return { received: true, event_id: event.id };
  } catch (error) {
    try {
      await params.service.store.finishWebhookEvent(started.record, "failed");
    } catch {
      /* Ignore secondary failure when marking event failed */
    }
    throw error;
  }
}
