import {
  BILLING_CURRENCY,
  BILLING_UNIT_AMOUNT_CENTS,
  type AccountBillingRecord,
} from "../lib/stripe-types.ts";

export function makeBilling(
  overrides: Partial<AccountBillingRecord> = {},
): AccountBillingRecord {
  return {
    accountId: "11111111-1111-4111-8111-111111111111",
    stripeCustomerId: "cus_test_123",
    stripeSubscriptionId: "sub_test_123",
    stripeSubscriptionItemId: "si_test_123",
    stripeScheduleId: null,
    priceId: "price_test_500",
    currency: BILLING_CURRENCY,
    unitAmountCents: BILLING_UNIT_AMOUNT_CENTS,
    subscriptionStatus: "active",
    paidCapacity: 2,
    scheduledQuantity: null,
    currentPeriodStart: 1_760_000_000,
    currentPeriodEnd: 1_762_678_400,
    cancelAtPeriodEnd: false,
    canceledAt: null,
    endedAt: null,
    hasEverPaid: true,
    recoveryStartedAt: null,
    recoveryAnchorInvoiceId: null,
    recoveryEndsAt: null,
    lastStripeEventCreated: 1_760_000_000,
    lastReconciledAt: 1_760_000_000_000,
    staleReason: null,
    updatedAt: 1_760_000_000_000,
    ...overrides,
  };
}
