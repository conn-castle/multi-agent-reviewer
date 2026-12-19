import type Stripe from "stripe";
import type { GitHubAccount } from "./account.ts";
import type { AccountTrial, BillingLicense } from "./licensing.ts";

export const STRIPE_API_VERSION = "2026-11-18.endive" as const;
export const BILLING_UNIT_AMOUNT_CENTS = 500;
export const BILLING_CURRENCY = "usd";
export const RECOVERY_WINDOW_SECONDS = 14 * 86_400;
export const QUOTE_TTL_MS = 5 * 60_000;

export type BillingSubscriptionStatus =
  | "none"
  | "incomplete"
  | "incomplete_expired"
  | "trialing"
  | "active"
  | "past_due"
  | "paused"
  | "canceled"
  | "unpaid";

export type AccountBillingRecord = {
  accountId: string;
  stripeCustomerId: string | null;
  stripeSubscriptionId: string | null;
  stripeSubscriptionItemId: string | null;
  stripeScheduleId: string | null;
  priceId: string | null;
  currency: string;
  unitAmountCents: number;
  subscriptionStatus: BillingSubscriptionStatus;
  paidCapacity: number;
  scheduledQuantity: number | null;
  currentPeriodStart: number | null;
  currentPeriodEnd: number | null;
  cancelAtPeriodEnd: boolean;
  canceledAt: number | null;
  endedAt: number | null;
  hasEverPaid: boolean;
  recoveryStartedAt: number | null;
  recoveryAnchorInvoiceId: string | null;
  recoveryEndsAt: number | null;
  lastStripeEventCreated: number;
  lastReconciledAt: number | null;
  staleReason: string | null;
  openCheckoutSessionId?: string | null;
  openCheckoutOperationId?: string | null;
  updatedAt: number;
};

export type ProrationQuote = {
  quoteId: string;
  accountId: string;
  accountRevision: number;
  githubId: number;
  githubLogin: string;
  githubName: string | null;
  githubEmail: string | null;
  subscriptionId: string;
  subscriptionItemId: string;
  priceId: string;
  quantity: number;
  periodStart: number;
  periodEnd: number;
  currency: string;
  prorationDate: number;
  amountDueCents: number;
  subtotalCents: number;
  taxCents: number;
  status: "open" | "consumed" | "expired" | "voided";
  createdAtMs: number;
  expiresAtMs: number;
};

export type BillingOperation = {
  operationId: string;
  accountId: string;
  kind:
    | "checkout"
    | "seat_add"
    | "seat_remove"
    | "cancel"
    | "restore"
    | "reconcile";
  accountRevision: number;
  targetGitHubAccount?: GitHubAccount;
  targetQuantity?: number;
  quoteId?: string;
  stripeIdempotencyKey: string;
  stripeSessionId?: string;
  stripeInvoiceId?: string;
  stripeScheduleId?: string;
  hostedInvoiceUrl?: string | null;
  status: "pending" | "requires_action" | "succeeded" | "failed" | "expired";
  failureCode?: string;
  createdAtMs: number;
  updatedAtMs: number;
};

export type PendingSeatRecord = {
  accountId: string;
  githubAccount: GitHubAccount;
  operationId: string;
  quoteId: string;
  targetQuantity: number;
  stripeSubscriptionId: string;
  stripeInvoiceId: string | null;
  hostedInvoiceUrl: string | null;
  status: "pending" | "requires_action" | "applied" | "voided";
  createdAtMs: number;
  updatedAtMs: number;
};

export type WebhookEventRecord = {
  eventId: string;
  type: string;
  created: number;
  status: "processing" | "processed" | "failed";
  startedAtMs: number;
  processedAtMs?: number;
};

export type ActiveBillingEntry = {
  accountId: string;
  stripeCustomerId: string | null;
  stripeSubscriptionId: string | null;
  lastReconciledAt: number | null;
  updatedAtMs: number;
};

export type BillingSummary = {
  accountId: string;
  accountRevision: number;
  licenseStatus: BillingLicense["status"] | AccountTrial["status"];
  billingLicense: BillingLicense | null;
  trial: AccountTrial;
  selectedAccounts: GitHubAccount[];
  paidCapacity: number;
  reusableSeats: number;
  scheduledQuantity: number | null;
  cancelAtPeriodEnd: boolean;
  currentPeriodStart: string | null;
  currentPeriodEnd: string | null;
  recoveryEndsAt: string | null;
  currency: string;
  unitAmountCents: number;
  pendingSeats: Array<{
    githubAccount: GitHubAccount;
    status: PendingSeatRecord["status"];
    hostedInvoiceUrl: string | null;
    stripeInvoiceId: string | null;
  }>;
  staleReason: string | null;
};

export type QuoteResult =
  | {
      mode: "reuse_capacity";
      amount_due_cents: 0;
      currency: string;
      profile: GitHubAccount;
      revision: number;
    }
  | {
      mode: "proration_quote";
      quote: ProrationQuote;
    };

export type SeatAddResult =
  | {
      status: "succeeded";
      summary: BillingSummary;
    }
  | {
      status: "requires_action";
      invoice_id: string | null;
      hosted_invoice_url: string | null;
      client_secret: string | null;
      summary: BillingSummary;
    };

export type ReconcileSummary = {
  checked: number;
  updated: number;
  oldestReconciledAgeMs: number | null;
  failures: Array<{ accountId: string; errorName: string }>;
};

export type StripeGateway = {
  customers: {
    create(
      params: Stripe.CustomerCreateParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.Customer>;
    update(
      id: string,
      params: Stripe.CustomerUpdateParams,
    ): Promise<Stripe.Customer>;
  };
  checkout: {
    sessions: {
      create(
        params: Stripe.Checkout.SessionCreateParams,
        options?: Stripe.RequestOptions,
      ): Promise<Stripe.Checkout.Session>;
      retrieve(
        id: string,
        params?: Stripe.Checkout.SessionRetrieveParams,
        options?: Stripe.RequestOptions,
      ): Promise<Stripe.Checkout.Session>;
      expire(
        id: string,
        params?: Stripe.Checkout.SessionExpireParams,
        options?: Stripe.RequestOptions,
      ): Promise<Stripe.Checkout.Session>;
    };
  };
  billingPortal: {
    configurations: {
      list(
        params?: Stripe.BillingPortal.ConfigurationListParams,
        options?: Stripe.RequestOptions,
      ): Promise<{ data: Stripe.BillingPortal.Configuration[] }>;
      create(
        params: Stripe.BillingPortal.ConfigurationCreateParams,
        options?: Stripe.RequestOptions,
      ): Promise<Stripe.BillingPortal.Configuration>;
    };
    sessions: {
      create(
        params: Stripe.BillingPortal.SessionCreateParams,
        options?: Stripe.RequestOptions,
      ): Promise<Stripe.BillingPortal.Session>;
    };
  };
  invoices: {
    createPreview(
      params: Stripe.InvoiceCreatePreviewParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.Invoice>;
    retrieve(
      id: string,
      params?: Stripe.InvoiceRetrieveParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.Invoice>;
  };
  subscriptions: {
    retrieve(
      id: string,
      params?: Stripe.SubscriptionRetrieveParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.Subscription>;
    update(
      id: string,
      params: Stripe.SubscriptionUpdateParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.Subscription>;
    list(
      params?: Stripe.SubscriptionListParams,
      options?: Stripe.RequestOptions,
    ): Promise<{ data: Stripe.Subscription[] }>;
  };
  subscriptionSchedules: {
    create(
      params: Stripe.SubscriptionScheduleCreateParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.SubscriptionSchedule>;
    update(
      id: string,
      params: Stripe.SubscriptionScheduleUpdateParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.SubscriptionSchedule>;
    release(
      id: string,
      params?: Stripe.SubscriptionScheduleReleaseParams,
      options?: Stripe.RequestOptions,
    ): Promise<Stripe.SubscriptionSchedule>;
  };
  webhooks: {
    constructEvent(
      payload: string | Buffer | Uint8Array,
      header: string | string[] | Buffer,
      secret: string,
    ): Stripe.Event;
  };
};
