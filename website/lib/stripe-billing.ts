import { randomUUID } from "node:crypto";
import type Stripe from "stripe";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type AccountStore,
  type GitHubAccount,
} from "./account.ts";
import type { AccountTrial, BillingLicense } from "./licensing.ts";
import {
  logAnalyticsError,
  readAcquisition,
  type FirstPaymentProperties,
} from "./server-analytics.ts";
import {
  effectiveSummaryStatus,
  projectBillingLicense,
} from "./stripe-projection.ts";
import {
  StripeBillingStore,
  type BillingLease,
  type Stored,
} from "./stripe-store.ts";
import {
  BILLING_CURRENCY,
  BILLING_UNIT_AMOUNT_CENTS,
  QUOTE_TTL_MS,
  RECOVERY_WINDOW_SECONDS,
  type AccountBillingRecord,
  type BillingOperation,
  type BillingSubscriptionStatus,
  type BillingSummary,
  type PendingSeatRecord,
  type ProrationQuote,
  type QuoteResult,
  type ReconcileSummary,
  type SeatAddResult,
  type StripeGateway,
} from "./stripe-types.ts";

export type StripeBillingDependencies = {
  store: StripeBillingStore;
  stripe: StripeGateway;
  priceId: string;
  portalConfigurationId?: string;
  lookupGitHub: (login: string) => Promise<GitHubAccount>;
  limitLookup?: (owner: string) => Promise<void>;
  getAcquisition?: AccountStore["getAcquisition"];
  onFirstPayment?(
    accountId: string,
    properties: FirstPaymentProperties,
  ): Promise<void>;
  now?: () => number;
};

const ACTIVE_OR_RECOVERABLE_STATUSES = new Set<BillingSubscriptionStatus>([
  "active",
  "trialing",
  "past_due",
  "unpaid",
  "paused",
]);

function normalizeLogin(raw: string): string {
  const cleaned = raw.trim().replace(/^@/, "");
  if (
    !/^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(cleaned) ||
    cleaned.includes("--")
  ) {
    throw new AccountError(
      400,
      "github_username",
      "Enter a valid GitHub username.",
    );
  }
  return cleaned;
}

function isStripeCardError(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const e = error as { type?: string; statusCode?: number };
  return e.type === "StripeCardError" || e.statusCode === 402;
}

function isDefinitePreInvoiceStripeRejection(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const e = error as { type?: string; statusCode?: number };
  return (
    e.type === "StripeCardError" ||
    e.type === "StripeInvalidRequestError" ||
    e.statusCode === 400 ||
    e.statusCode === 402 ||
    e.statusCode === 404
  );
}

function defaultBillingRecord(
  accountId: string,
  nowMs: number,
): AccountBillingRecord {
  return {
    accountId,
    stripeCustomerId: null,
    stripeSubscriptionId: null,
    stripeSubscriptionItemId: null,
    stripeScheduleId: null,
    priceId: null,
    currency: BILLING_CURRENCY,
    unitAmountCents: BILLING_UNIT_AMOUNT_CENTS,
    subscriptionStatus: "none",
    paidCapacity: 0,
    scheduledQuantity: null,
    currentPeriodStart: null,
    currentPeriodEnd: null,
    cancelAtPeriodEnd: false,
    canceledAt: null,
    endedAt: null,
    hasEverPaid: false,
    recoveryStartedAt: null,
    recoveryAnchorInvoiceId: null,
    recoveryEndsAt: null,
    lastStripeEventCreated: 0,
    lastReconciledAt: null,
    staleReason: null,
    openCheckoutSessionId: null,
    openCheckoutOperationId: null,
    updatedAt: nowMs,
  };
}

function subscriptionItemOf(
  subscription: Stripe.Subscription,
): Stripe.SubscriptionItem {
  const item = subscription.items.data[0];
  if (!item) {
    throw new Error("Stripe subscription has no subscription item.");
  }
  return item;
}

function expandedInvoice(
  value: string | Stripe.Invoice | null | undefined,
): Stripe.Invoice | null {
  return value && typeof value === "object" ? value : null;
}

function invoiceSubscriptionId(invoice: Stripe.Invoice): string | null {
  const sub = invoice.parent?.subscription_details?.subscription;
  if (!sub) return null;
  return typeof sub === "string" ? sub : sub.id;
}

function scheduleIdOf(
  schedule: string | Stripe.SubscriptionSchedule | null | undefined,
): string | null {
  if (!schedule) return null;
  return typeof schedule === "string" ? schedule : schedule.id;
}

function scheduledNextQuantity(
  subscription: Stripe.Subscription,
  currentPeriodEnd: number,
  paidCapacity: number,
): number | null {
  const sched =
    subscription.schedule && typeof subscription.schedule === "object"
      ? subscription.schedule
      : null;
  if (!sched) return null;
  if (sched.status !== "active" && sched.status !== "not_started") return null;
  const nextPhase = sched.phases.find(
    (phase) => phase.start_date >= currentPeriodEnd,
  );
  const qty = nextPhase?.items?.[0]?.quantity;
  if (typeof qty === "number" && qty < paidCapacity) {
    return qty;
  }
  return null;
}

function buildSummary(params: {
  account: AccountRecord;
  github: GitHubAccount[];
  billing: AccountBillingRecord | null;
  trial: AccountTrial;
  pendingSeats: Stored<PendingSeatRecord>[];
  nowMs: number;
}): BillingSummary {
  const billing = params.billing;
  let billingLicense: BillingLicense | null = null;
  let staleReason = billing?.staleReason ?? null;
  try {
    billingLicense = projectBillingLicense(
      billing,
      params.github.map((item) => item.id),
      params.nowMs,
    );
  } catch {
    billingLicense = null;
    staleReason ??= "billing_projection_unavailable";
  }

  const paidCapacity =
    billingLicense &&
    (billingLicense.status === "paid" ||
      billingLicense.status === "payment_recovery")
      ? (billing?.paidCapacity ?? 0)
      : 0;
  const reusableSeats =
    billingLicense &&
    (billingLicense.status === "paid" ||
      billingLicense.status === "payment_recovery")
      ? Math.max(0, paidCapacity - params.github.length)
      : 0;

  return {
    accountId: params.account.id,
    accountRevision: params.account.revision,
    licenseStatus: effectiveSummaryStatus(billingLicense, params.trial),
    billingLicense,
    trial: params.trial,
    selectedAccounts: params.github,
    paidCapacity,
    reusableSeats,
    scheduledQuantity: billing?.scheduledQuantity ?? null,
    cancelAtPeriodEnd: billing?.cancelAtPeriodEnd ?? false,
    currentPeriodStart:
      billing?.currentPeriodStart && billing.currentPeriodStart > 0
        ? new Date(billing.currentPeriodStart * 1000).toISOString()
        : null,
    currentPeriodEnd:
      billing?.currentPeriodEnd && billing.currentPeriodEnd > 0
        ? new Date(billing.currentPeriodEnd * 1000).toISOString()
        : null,
    recoveryEndsAt:
      billing?.recoveryEndsAt && billing.recoveryEndsAt > 0
        ? new Date(billing.recoveryEndsAt * 1000).toISOString()
        : null,
    currency: billing?.currency ?? BILLING_CURRENCY,
    unitAmountCents: billing?.unitAmountCents ?? BILLING_UNIT_AMOUNT_CENTS,
    pendingSeats: params.pendingSeats.map((item) => ({
      githubAccount: item.data.githubAccount,
      status: item.data.status,
      hostedInvoiceUrl: item.data.hostedInvoiceUrl,
      stripeInvoiceId: item.data.stripeInvoiceId,
    })),
    staleReason,
  };
}

export class StripeBillingService {
  readonly store: StripeBillingStore;
  readonly stripe: StripeGateway;
  readonly priceId: string;
  private portalConfigurationId?: string;
  readonly lookupGitHub: (login: string) => Promise<GitHubAccount>;
  readonly limitLookup?: (owner: string) => Promise<void>;
  readonly getAcquisition?: StripeBillingDependencies["getAcquisition"];
  readonly onFirstPayment?: StripeBillingDependencies["onFirstPayment"];
  readonly now: () => number;

  constructor(deps: StripeBillingDependencies) {
    this.store = deps.store;
    this.stripe = deps.stripe;
    this.priceId = deps.priceId;
    this.portalConfigurationId = deps.portalConfigurationId;
    this.lookupGitHub = deps.lookupGitHub;
    this.limitLookup = deps.limitLookup;
    this.getAcquisition = deps.getAcquisition;
    this.onFirstPayment = deps.onFirstPayment;
    this.now = deps.now ?? Date.now;
  }

  async billingLicenseForAccount(
    accountId: string,
  ): Promise<BillingLicense | null> {
    const [billing, workspace] = await Promise.all([
      this.store.getBilling(accountId),
      this.store.getWorkspaceByAccountId(accountId),
    ]);
    return projectBillingLicense(
      billing?.data ?? null,
      workspace.github.map((item) => item.id),
      this.now(),
    );
  }

  async getBillingSummary(account: AccountRecord): Promise<BillingSummary> {
    const [workspace, billing, trial, pendingSeats] = await Promise.all([
      this.store.getWorkspaceByAccountId(account.id),
      this.store.getBilling(account.id),
      this.store.getTrial(account.id),
      this.store.listPendingSeats(account.id),
    ]);
    if (workspace.account.owner !== account.owner) {
      throw new Error("Account ownership mismatch.");
    }
    return buildSummary({
      account: workspace.account,
      github: workspace.github,
      billing: billing?.data ?? null,
      trial,
      pendingSeats,
      nowMs: this.now(),
    });
  }

  private async ensurePortalConfigurationId(): Promise<string> {
    if (this.portalConfigurationId) {
      return this.portalConfigurationId;
    }
    const existing = await this.stripe.billingPortal.configurations.list({
      active: true,
      limit: 20,
    });
    const matched = existing.data.find(
      (config) =>
        config.metadata?.mar_portal_config === "commercial_v1" &&
        config.features.subscription_update.enabled === false,
    );
    if (matched) {
      this.portalConfigurationId = matched.id;
      return matched.id;
    }
    const created = await this.stripe.billingPortal.configurations.create({
      business_profile: {
        headline: "Multi-Agent Reviewer billing",
      },
      metadata: { mar_portal_config: "commercial_v1" },
      features: {
        customer_update: {
          enabled: true,
          allowed_updates: ["address", "email", "name", "tax_id"],
        },
        invoice_history: { enabled: true },
        payment_method_update: { enabled: true },
        subscription_cancel: {
          enabled: true,
          mode: "at_period_end",
          proration_behavior: "none",
        },
        subscription_pause: { enabled: false },
        subscription_update: { enabled: false },
      },
    });
    this.portalConfigurationId = created.id;
    return created.id;
  }

  async createCheckoutSession(
    account: AccountRecord,
    origin: string,
    expectedRevision: number,
    onInitialCheckout?: () => Promise<void>,
  ): Promise<{ url: string; session_id: string; operation_id: string }> {
    return this.store.withBillingLock(account.id, async (lease) => {
      const nowMs = this.now();
      const workspace = await this.store.getWorkspaceByAccountId(account.id);
      if (
        workspace.account.owner !== account.owner ||
        workspace.account.revision !== expectedRevision
      ) {
        accountConflict();
      }
      if (workspace.github.length < 1) {
        throw new AccountError(
          400,
          "no_accounts_selected",
          "Select at least one GitHub account before subscribing.",
        );
      }

      let storedBilling = await this.store.getBilling(account.id);
      if (storedBilling?.data.stripeSubscriptionId) {
        const sub = await this.stripe.subscriptions.retrieve(
          storedBilling.data.stripeSubscriptionId,
          { expand: ["latest_invoice", "pending_update", "schedule"] },
        );
        storedBilling = await this.reconcileSubscriptionInsideLock({
          lease,
          accountId: account.id,
          subscription: sub,
          beforeBilling: storedBilling,
          eventCreated: storedBilling.data.lastStripeEventCreated,
        });
        if (
          ACTIVE_OR_RECOVERABLE_STATUSES.has(
            storedBilling.data.subscriptionStatus,
          )
        ) {
          throw new AccountError(
            409,
            "subscription_exists",
            "This account already has an active or recoverable subscription.",
          );
        }
      }

      let billingRecord =
        storedBilling?.data ?? defaultBillingRecord(account.id, nowMs);
      if (!billingRecord.stripeCustomerId) {
        await onInitialCheckout?.();
        const customer = await this.stripe.customers.create(
          { metadata: { mar_account_id: account.id } },
          { idempotencyKey: `mar_cust_${account.id}` },
        );
        // Attribution can arrive between retries of the same customer creation.
        const attribution = await readAcquisition(
          account.id,
          this.getAcquisition,
        );
        if (attribution) {
          try {
            await this.stripe.customers.update(customer.id, {
              metadata: attribution,
            });
          } catch (error) {
            logAnalyticsError("stripe_acquisition_update_failed", error);
          }
        }
        billingRecord = {
          ...billingRecord,
          stripeCustomerId: customer.id,
          updatedAt: nowMs,
        };
        storedBilling = await this.store.saveBilling(
          billingRecord,
          storedBilling,
          { lease, ensureCustomerIndex: true },
        );
      }

      const expectedSuccessUrl = `${origin}/account?billing=checkout_success#billing`;
      if (billingRecord.openCheckoutSessionId) {
        let existingSession: Stripe.Checkout.Session | null = null;
        try {
          existingSession = await this.stripe.checkout.sessions.retrieve(
            billingRecord.openCheckoutSessionId,
          );
        } catch {
          existingSession = null;
        }

        if (
          existingSession?.status === "complete" &&
          existingSession.subscription
        ) {
          const completedSubId =
            typeof existingSession.subscription === "string"
              ? existingSession.subscription
              : existingSession.subscription.id;
          const completedSub = await this.stripe.subscriptions.retrieve(
            completedSubId,
            { expand: ["latest_invoice", "pending_update", "schedule"] },
          );
          storedBilling = await this.reconcileSubscriptionInsideLock({
            lease,
            accountId: account.id,
            subscription: completedSub,
            beforeBilling: storedBilling,
            eventCreated:
              storedBilling?.data.lastStripeEventCreated ??
              billingRecord.lastStripeEventCreated,
          });
          billingRecord = storedBilling.data;
          if (
            ACTIVE_OR_RECOVERABLE_STATUSES.has(billingRecord.subscriptionStatus)
          ) {
            throw new AccountError(
              409,
              "subscription_exists",
              "This account already has an active or recoverable subscription.",
            );
          }
        } else if (existingSession?.status === "open" && existingSession.url) {
          const matchesOpenSession =
            existingSession.client_reference_id === account.id &&
            existingSession.metadata?.mar_account_id === account.id &&
            Number(existingSession.metadata?.target_quantity ?? 0) ===
              workspace.github.length &&
            existingSession.metadata?.price_id === this.priceId &&
            existingSession.success_url === expectedSuccessUrl;
          if (matchesOpenSession) {
            return {
              url: existingSession.url,
              session_id: existingSession.id,
              operation_id:
                existingSession.metadata?.operation_id ??
                billingRecord.openCheckoutOperationId ??
                "",
            };
          }
          await this.stripe.checkout.sessions
            .expire(existingSession.id)
            .catch(() => {});
        }

        if (billingRecord.openCheckoutOperationId) {
          const priorOp = await this.store.getOperation(
            account.id,
            billingRecord.openCheckoutOperationId,
          );
          if (priorOp && priorOp.data.status === "pending") {
            await this.store.saveOperation(
              {
                ...priorOp.data,
                status: "expired",
                updatedAtMs: this.now(),
              },
              priorOp,
              lease,
            );
          }
        }
      }

      const operationId = randomUUID();
      const idempotencyKey = randomUUID();
      const initialOp: BillingOperation = {
        operationId,
        accountId: account.id,
        kind: "checkout",
        accountRevision: workspace.account.revision,
        targetQuantity: workspace.github.length,
        stripeIdempotencyKey: idempotencyKey,
        status: "pending",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };
      const savedOp = await this.store.saveOperation(initialOp, null, lease);

      const session = await this.stripe.checkout.sessions.create(
        {
          mode: "subscription",
          customer: billingRecord.stripeCustomerId!,
          client_reference_id: account.id,
          line_items: [
            {
              price: this.priceId,
              quantity: workspace.github.length,
            },
          ],
          payment_method_collection: "always",
          allow_promotion_codes: false,
          billing_address_collection: "auto",
          metadata: {
            mar_account_id: account.id,
            operation_id: operationId,
            target_quantity: String(workspace.github.length),
            price_id: this.priceId,
          },
          subscription_data: {
            metadata: {
              mar_account_id: account.id,
            },
          },
          success_url: expectedSuccessUrl,
          cancel_url: `${origin}/account?billing=checkout_canceled#billing`,
        },
        { idempotencyKey },
      );

      if (!session.url) {
        throw new Error("Stripe Checkout did not return a session URL.");
      }

      await this.store.saveOperation(
        {
          ...savedOp.data,
          stripeSessionId: session.id,
          updatedAtMs: this.now(),
        },
        savedOp,
        lease,
      );

      await this.store.saveBilling(
        {
          ...billingRecord,
          openCheckoutSessionId: session.id,
          openCheckoutOperationId: operationId,
          updatedAt: this.now(),
        },
        storedBilling,
        { lease, ensureCustomerIndex: true },
      );

      return {
        url: session.url,
        session_id: session.id,
        operation_id: operationId,
      };
    });
  }

  async createPortalSession(
    account: AccountRecord,
    origin: string,
  ): Promise<{ url: string }> {
    const billing = await this.store.getBilling(account.id);
    if (!billing?.data.stripeCustomerId) {
      throw new AccountError(
        409,
        "billing_not_started",
        "Start a subscription before opening the billing portal.",
      );
    }
    const configuration = await this.ensurePortalConfigurationId();
    const session = await this.stripe.billingPortal.sessions.create({
      customer: billing.data.stripeCustomerId,
      return_url: `${origin}/account#billing`,
      configuration,
    });
    return { url: session.url };
  }

  async createProrationQuote(
    account: AccountRecord,
    input: { revision: number; login: string },
  ): Promise<QuoteResult> {
    const login = normalizeLogin(input.login);
    return this.store.withBillingLock(account.id, async (lease) => {
      const workspace = await this.store.getWorkspaceByAccountId(account.id);
      if (
        workspace.account.owner !== account.owner ||
        workspace.account.revision !== input.revision
      ) {
        accountConflict();
      }

      let storedBilling = await this.store.getBilling(account.id);
      if (!storedBilling?.data.stripeSubscriptionId) {
        throw new AccountError(
          409,
          "billing_not_started",
          "Subscribe before adding paid GitHub seats.",
        );
      }

      let sub = await this.stripe.subscriptions.retrieve(
        storedBilling.data.stripeSubscriptionId,
        { expand: ["latest_invoice", "pending_update", "schedule"] },
      );
      storedBilling = await this.reconcileSubscriptionInsideLock({
        lease,
        accountId: account.id,
        subscription: sub,
        beforeBilling: storedBilling,
        eventCreated: storedBilling.data.lastStripeEventCreated,
      });

      const billing = storedBilling.data;
      if (
        billing.subscriptionStatus === "past_due" ||
        billing.subscriptionStatus === "unpaid" ||
        billing.subscriptionStatus === "paused"
      ) {
        throw new AccountError(
          409,
          "payment_recovery_blocked",
          "Update your payment method and resolve your overdue invoice before adding paid seats.",
        );
      }
      if (
        billing.subscriptionStatus !== "active" &&
        billing.subscriptionStatus !== "trialing"
      ) {
        throw new AccountError(
          409,
          "subscription_inactive",
          "An active subscription is required to add paid seats.",
        );
      }
      if (billing.cancelAtPeriodEnd) {
        throw new AccountError(
          409,
          "renewal_canceled",
          "Restore subscription renewal before adding new paid seats.",
        );
      }

      await this.limitLookup?.(account.owner);
      const profile = await this.lookupGitHub(login);
      const refreshedWorkspace = await this.store.getWorkspaceByAccountId(
        account.id,
      );
      if (refreshedWorkspace.github.some((item) => item.id === profile.id)) {
        throw new AccountError(
          409,
          "already_selected",
          "This GitHub account is already selected. No additional seat or charge is needed.",
        );
      }

      const pendingSeats = await this.store.listPendingSeats(account.id);
      const activePendingSeat = pendingSeats.find(
        (item) =>
          item.data.status === "pending" ||
          item.data.status === "requires_action",
      );
      if (sub.pending_update || activePendingSeat) {
        const pendingInvoice = expandedInvoice(sub.latest_invoice);
        throw new AccountError(
          409,
          "payment_action_required",
          activePendingSeat?.data.hostedInvoiceUrl ||
            pendingInvoice?.hosted_invoice_url
            ? "Finish confirming your pending seat invoice before starting another addition."
            : "A seat addition payment is still pending confirmation.",
        );
      }

      if (refreshedWorkspace.github.length < billing.paidCapacity) {
        return {
          mode: "reuse_capacity",
          amount_due_cents: 0,
          currency: billing.currency,
          profile,
          revision: refreshedWorkspace.account.revision,
        };
      }

      const subItem = subscriptionItemOf(sub);
      const periodStart = subItem.current_period_start;
      const periodEnd = subItem.current_period_end;
      const targetQuantity = refreshedWorkspace.github.length + 1;
      const nowMs = this.now();
      const prorationDate = Math.min(
        Math.max(Math.floor(nowMs / 1000), periodStart),
        periodEnd - 1,
      );

      const preview = await this.stripe.invoices.createPreview({
        customer: billing.stripeCustomerId!,
        subscription: sub.id,
        subscription_details: {
          items: [{ id: subItem.id, quantity: targetQuantity }],
          proration_behavior: "always_invoice",
          proration_date: prorationDate,
        },
      });

      const taxCents = (preview.total_taxes ?? []).reduce(
        (sum, tax) => sum + tax.amount,
        0,
      );
      const expiresAtMs = Math.min(
        nowMs + QUOTE_TTL_MS,
        periodEnd * 1000 - 5_000,
      );
      if (expiresAtMs <= nowMs) {
        throw new AccountError(
          409,
          "period_ending",
          "The current billing period is ending. Refresh billing before adding a seat.",
        );
      }

      const quote: ProrationQuote = {
        quoteId: randomUUID(),
        accountId: account.id,
        accountRevision: refreshedWorkspace.account.revision,
        githubId: profile.id,
        githubLogin: profile.login,
        githubName: profile.name,
        githubEmail: profile.email,
        subscriptionId: sub.id,
        subscriptionItemId: subItem.id,
        priceId: subItem.price.id,
        quantity: targetQuantity,
        periodStart,
        periodEnd,
        currency: preview.currency,
        prorationDate,
        amountDueCents: preview.amount_due,
        subtotalCents: preview.subtotal,
        taxCents,
        status: "open",
        createdAtMs: nowMs,
        expiresAtMs,
      };

      await this.store.saveQuote(quote, null, lease);
      return { mode: "proration_quote", quote };
    });
  }

  async commitSeatAdd(
    account: AccountRecord,
    input: {
      revision: number;
      login: string;
      id: number;
      quote_id?: string;
      confirmed: boolean;
    },
  ): Promise<SeatAddResult> {
    if (input.confirmed !== true) {
      throw new AccountError(
        400,
        "confirmation_required",
        "Confirm the seat addition before continuing.",
      );
    }
    const login = normalizeLogin(input.login);
    if (!Number.isSafeInteger(input.id) || input.id <= 0) {
      throw new AccountError(
        400,
        "github_id",
        "Look up the GitHub account again before adding.",
      );
    }

    return this.store.withBillingLock(account.id, async (lease) => {
      const nowMs = this.now();
      let workspace = await this.store.getWorkspaceByAccountId(account.id);
      if (
        workspace.account.owner !== account.owner ||
        workspace.account.revision !== input.revision
      ) {
        accountConflict();
      }
      if (workspace.github.some((item) => item.id === input.id)) {
        throw new AccountError(
          409,
          "already_selected",
          "This GitHub account is already selected.",
        );
      }

      let storedBilling = await this.store.getBilling(account.id);
      if (!storedBilling?.data.stripeSubscriptionId) {
        throw new AccountError(
          409,
          "billing_not_started",
          "Subscribe before adding GitHub seats.",
        );
      }

      let subscriptionId = storedBilling.data.stripeSubscriptionId;
      let pendingSeats = await this.store.listPendingSeats(account.id);
      if (pendingSeats.length > 0) {
        const hadMatchingPending = Boolean(
          input.quote_id &&
          pendingSeats.some(
            (item) =>
              item.data.githubAccount.id === input.id &&
              item.data.quoteId === input.quote_id,
          ),
        );
        const sub = await this.stripe.subscriptions.retrieve(subscriptionId, {
          expand: ["latest_invoice", "pending_update", "schedule"],
        });
        storedBilling = await this.reconcileSubscriptionInsideLock({
          lease,
          accountId: account.id,
          subscription: sub,
          beforeBilling: storedBilling,
          eventCreated: storedBilling.data.lastStripeEventCreated,
        });
        workspace = await this.store.getWorkspaceByAccountId(account.id);
        pendingSeats = await this.store.listPendingSeats(account.id);
        subscriptionId =
          storedBilling.data.stripeSubscriptionId ?? subscriptionId;

        if (hadMatchingPending) {
          if (workspace.github.some((item) => item.id === input.id)) {
            return {
              status: "succeeded",
              summary: await this.getBillingSummary(account),
            };
          }
          const stillPending = pendingSeats.find(
            (item) =>
              item.data.githubAccount.id === input.id &&
              item.data.quoteId === input.quote_id,
          );
          if (stillPending) {
            return {
              status: "requires_action",
              invoice_id: stillPending.data.stripeInvoiceId,
              hosted_invoice_url: stillPending.data.hostedInvoiceUrl,
              client_secret: null,
              summary: await this.getBillingSummary(account),
            };
          }
          throw new AccountError(
            409,
            "quote_expired",
            "The previous seat upgrade could not be completed. Request a fresh quote.",
          );
        }

        if (
          pendingSeats.some(
            (item) =>
              item.data.status === "pending" ||
              item.data.status === "requires_action",
          )
        ) {
          throw new AccountError(
            409,
            "payment_action_required",
            "Finish confirming your pending seat invoice before adding another seat.",
          );
        }

        if (workspace.account.revision !== input.revision) {
          accountConflict();
        }
        if (workspace.github.some((item) => item.id === input.id)) {
          throw new AccountError(
            409,
            "already_selected",
            "This GitHub account is already selected.",
          );
        }
      }

      const currentBilling = storedBilling.data;
      const projection = projectBillingLicense(
        currentBilling,
        workspace.github.map((item) => item.id),
        nowMs,
      );
      if (
        !projection ||
        (projection.status !== "paid" &&
          projection.status !== "payment_recovery")
      ) {
        throw new AccountError(
          409,
          "subscription_inactive",
          "An active subscription is required to assign seats.",
        );
      }

      // Case A: $0 reuse within already-paid capacity
      if (workspace.github.length < currentBilling.paidCapacity) {
        await this.limitLookup?.(account.owner);
        const profile = await this.lookupGitHub(login);
        if (profile.id !== input.id) {
          throw new AccountError(
            409,
            "github_identity_changed",
            "This username now identifies a different GitHub account. Look it up again.",
          );
        }

        const newCount = workspace.github.length + 1;
        const operationId = randomUUID();
        let nextScheduleId = currentBilling.stripeScheduleId;
        let nextScheduledQuantity = currentBilling.scheduledQuantity;

        if (
          currentBilling.subscriptionStatus === "active" ||
          currentBilling.subscriptionStatus === "trialing"
        ) {
          const sub = await this.stripe.subscriptions.retrieve(subscriptionId, {
            expand: ["schedule"],
          });
          if (sub.pending_update) {
            throw new AccountError(
              409,
              "payment_action_required",
              "Finish confirming your pending seat invoice before adding another seat.",
            );
          }
          const schedId = scheduleIdOf(sub.schedule);
          if (schedId) {
            if (newCount >= currentBilling.paidCapacity) {
              await this.stripe.subscriptionSchedules.release(
                schedId,
                undefined,
                {
                  idempotencyKey: `${operationId}_release`,
                },
              );
              nextScheduleId = null;
              nextScheduledQuantity = null;
            } else if (!sub.cancel_at_period_end) {
              const subItem = subscriptionItemOf(sub);
              await this.stripe.subscriptionSchedules.update(
                schedId,
                {
                  end_behavior: "release",
                  proration_behavior: "none",
                  phases: [
                    {
                      items: [
                        {
                          price: subItem.price.id,
                          quantity: currentBilling.paidCapacity,
                        },
                      ],
                      start_date: subItem.current_period_start,
                      end_date: subItem.current_period_end,
                      proration_behavior: "none",
                    },
                    {
                      items: [{ price: subItem.price.id, quantity: newCount }],
                      start_date: subItem.current_period_end,
                      duration: {
                        interval: subItem.price.recurring?.interval ?? "month",
                        interval_count:
                          subItem.price.recurring?.interval_count ?? 1,
                      },
                      proration_behavior: "none",
                    },
                  ],
                },
                { idempotencyKey: `${operationId}_sched` },
              );
              nextScheduleId = schedId;
              nextScheduledQuantity = newCount;
            }
          } else if (currentBilling.scheduledQuantity !== null) {
            nextScheduledQuantity =
              newCount < currentBilling.paidCapacity ? newCount : null;
          }
        }

        const nextBilling: AccountBillingRecord = {
          ...currentBilling,
          stripeScheduleId: nextScheduleId,
          scheduledQuantity: nextScheduledQuantity,
          updatedAt: nowMs,
        };
        const op: BillingOperation = {
          operationId,
          accountId: account.id,
          kind: "seat_add",
          accountRevision: workspace.account.revision,
          targetGitHubAccount: profile,
          targetQuantity: newCount,
          stripeIdempotencyKey: operationId,
          ...(nextScheduleId ? { stripeScheduleId: nextScheduleId } : {}),
          status: "succeeded",
          createdAtMs: nowMs,
          updatedAtMs: nowMs,
        };
        await this.store.commitSeatAssignmentTx({
          lease,
          account: workspace.account,
          githubAccount: profile,
          mode: "add",
          billing: nextBilling,
          beforeBilling: storedBilling,
          operation: op,
        });
        return {
          status: "succeeded",
          summary: await this.getBillingSummary(account),
        };
      }

      // Case B: Paid addition beyond paidCapacity
      if (projection.status === "payment_recovery") {
        throw new AccountError(
          409,
          "payment_recovery_blocked",
          "Adding paid seats is disabled during payment recovery. Update your payment method first.",
        );
      }
      if (currentBilling.cancelAtPeriodEnd) {
        throw new AccountError(
          409,
          "renewal_canceled",
          "Restore subscription renewal before adding new paid seats.",
        );
      }
      if (!input.quote_id) {
        throw new AccountError(
          400,
          "quote_required",
          "Review a proration quote before confirming this seat.",
        );
      }

      const storedQuote = await this.store.getQuote(account.id, input.quote_id);
      const quote = storedQuote?.data ?? null;
      const targetQuantity = workspace.github.length + 1;
      const quoteValid =
        quote !== null &&
        quote.status === "open" &&
        nowMs < quote.expiresAtMs &&
        quote.accountId === account.id &&
        quote.accountRevision === workspace.account.revision &&
        quote.githubId === input.id &&
        quote.githubLogin.toLowerCase() === login.toLowerCase() &&
        quote.quantity === targetQuantity &&
        quote.periodStart === currentBilling.currentPeriodStart &&
        quote.periodEnd === currentBilling.currentPeriodEnd &&
        quote.subscriptionId === currentBilling.stripeSubscriptionId &&
        (currentBilling.stripeSubscriptionItemId === null ||
          quote.subscriptionItemId ===
            currentBilling.stripeSubscriptionItemId) &&
        (currentBilling.priceId === null ||
          quote.priceId === currentBilling.priceId) &&
        quote.currency === currentBilling.currency;

      if (!quoteValid) {
        if (storedQuote && storedQuote.data.status === "open") {
          await this.store.saveQuote(
            { ...storedQuote.data, status: "expired" },
            storedQuote,
            lease,
          );
        }
        throw new AccountError(
          409,
          "quote_expired",
          "This proration quote expired or no longer matches your account. Request a new quote.",
        );
      }

      let sub = await this.stripe.subscriptions.retrieve(subscriptionId, {
        expand: ["latest_invoice", "pending_update", "schedule"],
      });
      const subItem = subscriptionItemOf(sub);
      if (sub.status !== "active" && sub.status !== "trialing") {
        storedBilling = await this.reconcileSubscriptionInsideLock({
          lease,
          accountId: account.id,
          subscription: sub,
          beforeBilling: storedBilling,
          eventCreated: storedBilling.data.lastStripeEventCreated,
        });
        throw new AccountError(
          409,
          "subscription_inactive",
          "Your subscription status changed. Refresh billing before adding a seat.",
        );
      }
      if (
        subItem.current_period_start !== quote.periodStart ||
        subItem.current_period_end !== quote.periodEnd ||
        quote.subscriptionId !== sub.id ||
        quote.subscriptionItemId !== subItem.id ||
        quote.priceId !== subItem.price.id ||
        quote.currency !== (subItem.price.currency ?? currentBilling.currency)
      ) {
        await this.store.saveQuote(
          { ...quote, status: "expired" },
          storedQuote,
          lease,
        );
        await this.reconcileSubscriptionInsideLock({
          lease,
          accountId: account.id,
          subscription: sub,
          beforeBilling: storedBilling,
          eventCreated: storedBilling.data.lastStripeEventCreated,
        });
        throw new AccountError(
          409,
          "quote_expired",
          "The billing cycle changed before payment completed. Review a fresh quote.",
        );
      }
      if (sub.pending_update) {
        throw new AccountError(
          409,
          "payment_action_required",
          "Complete the pending seat payment before starting another upgrade.",
        );
      }

      const operationId = randomUUID();
      const idempotencyKey = randomUUID();
      const targetProfile: GitHubAccount = {
        id: quote.githubId,
        login: quote.githubLogin,
        name: quote.githubName,
        email: quote.githubEmail,
      };
      const initialOp: BillingOperation = {
        operationId,
        accountId: account.id,
        kind: "seat_add",
        accountRevision: workspace.account.revision,
        targetGitHubAccount: targetProfile,
        targetQuantity: quote.quantity,
        quoteId: quote.quoteId,
        stripeIdempotencyKey: idempotencyKey,
        status: "pending",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };
      const initialPending: PendingSeatRecord = {
        accountId: account.id,
        githubAccount: targetProfile,
        operationId,
        quoteId: quote.quoteId,
        targetQuantity: quote.quantity,
        stripeSubscriptionId: sub.id,
        stripeInvoiceId: null,
        hostedInvoiceUrl: null,
        status: "pending",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };

      const preCommitted = await this.store.commitPreStripeSeatMutation({
        lease,
        quote,
        beforeQuote: storedQuote!,
        operation: initialOp,
        pendingSeat: initialPending,
      });

      let updated: Stripe.Subscription;
      try {
        const activeScheduleId = scheduleIdOf(sub.schedule);
        if (activeScheduleId) {
          await this.stripe.subscriptionSchedules.release(
            activeScheduleId,
            undefined,
            { idempotencyKey: `${idempotencyKey}_rel` },
          );
        }

        updated = await this.stripe.subscriptions.update(
          sub.id,
          {
            items: [{ id: subItem.id, quantity: quote.quantity }],
            payment_behavior: "pending_if_incomplete",
            proration_behavior: "always_invoice",
            proration_date: quote.prorationDate,
            expand: ["latest_invoice", "pending_update"],
          },
          { idempotencyKey },
        );
      } catch (stripeError) {
        let reconciled = false;
        try {
          const latestSub = await this.stripe.subscriptions.retrieve(sub.id, {
            expand: ["latest_invoice", "pending_update", "schedule"],
          });
          await this.reconcileSubscriptionInsideLock({
            lease,
            accountId: account.id,
            subscription: latestSub,
            beforeBilling: storedBilling,
            eventCreated: storedBilling.data.lastStripeEventCreated,
          });
          reconciled = true;
        } catch {
          /* Fall back to direct cleanup for definite client/card rejections */
        }
        if (!reconciled && isDefinitePreInvoiceStripeRejection(stripeError)) {
          await this.store
            .deletePendingSeat(preCommitted.pendingSeat, lease)
            .catch(() => {});
          await this.store
            .saveOperation(
              {
                ...preCommitted.operation.data,
                status: "failed",
                failureCode: "stripe_rejected",
                updatedAtMs: this.now(),
              },
              preCommitted.operation,
              lease,
            )
            .catch(() => {});
        }
        if (isStripeCardError(stripeError)) {
          const msg =
            stripeError instanceof Error && stripeError.message
              ? stripeError.message
              : "Your payment method was declined.";
          throw new AccountError(402, "payment_failed", msg);
        }
        throw stripeError;
      }

      const updatedItem = subscriptionItemOf(updated);
      const latestInvoice = expandedInvoice(updated.latest_invoice);

      if (
        !updated.pending_update &&
        latestInvoice?.status === "paid" &&
        (updatedItem.quantity ?? 0) >= quote.quantity
      ) {
        const nextBilling: AccountBillingRecord = {
          ...currentBilling,
          stripeSubscriptionItemId: updatedItem.id,
          stripeScheduleId: null,
          scheduledQuantity: null,
          paidCapacity: updatedItem.quantity ?? quote.quantity,
          currentPeriodStart: updatedItem.current_period_start,
          currentPeriodEnd: updatedItem.current_period_end,
          hasEverPaid: true,
          lastReconciledAt: this.now(),
          staleReason: null,
          updatedAt: this.now(),
        };
        await this.store.commitSeatAssignmentTx({
          lease,
          account: workspace.account,
          githubAccount: targetProfile,
          mode: "add",
          billing: nextBilling,
          beforeBilling: storedBilling,
          operation: {
            ...preCommitted.operation.data,
            stripeInvoiceId: latestInvoice.id,
            status: "succeeded",
            updatedAtMs: this.now(),
          },
          beforeOperation: preCommitted.operation,
          deletePendingSeat: preCommitted.pendingSeat,
        });
        return {
          status: "succeeded",
          summary: await this.getBillingSummary(account),
        };
      }

      if (updated.pending_update || latestInvoice?.status === "open") {
        const invoiceId = latestInvoice?.id ?? null;
        const hostedUrl = latestInvoice?.hosted_invoice_url ?? null;
        const clientSecret =
          latestInvoice?.confirmation_secret?.client_secret ?? null;

        await this.store.saveOperation(
          {
            ...preCommitted.operation.data,
            ...(invoiceId ? { stripeInvoiceId: invoiceId } : {}),
            hostedInvoiceUrl: hostedUrl,
            status: "requires_action",
            updatedAtMs: this.now(),
          },
          preCommitted.operation,
          lease,
        );
        await this.store.savePendingSeat(
          {
            ...preCommitted.pendingSeat.data,
            stripeInvoiceId: invoiceId,
            hostedInvoiceUrl: hostedUrl,
            status: "requires_action",
            updatedAtMs: this.now(),
          },
          preCommitted.pendingSeat,
          lease,
        );

        return {
          status: "requires_action",
          invoice_id: invoiceId,
          hosted_invoice_url: hostedUrl,
          client_secret: clientSecret,
          summary: await this.getBillingSummary(account),
        };
      }

      // Invoice voided or update discarded (e.g., schedule phase transition raced)
      await this.store.deletePendingSeat(preCommitted.pendingSeat, lease);
      await this.store.saveOperation(
        {
          ...preCommitted.operation.data,
          ...(latestInvoice?.id ? { stripeInvoiceId: latestInvoice.id } : {}),
          status: "failed",
          failureCode: "invoice_voided",
          updatedAtMs: this.now(),
        },
        preCommitted.operation,
        lease,
      );
      await this.reconcileSubscriptionInsideLock({
        lease,
        accountId: account.id,
        subscription: updated,
        beforeBilling: storedBilling,
        eventCreated: storedBilling.data.lastStripeEventCreated,
      });
      throw new AccountError(
        409,
        "quote_expired",
        "The billing cycle changed before payment completed. Review a fresh quote.",
      );
    });
  }

  async removeSeatAndScheduleReduction(
    account: AccountRecord,
    input: { revision: number; id: number; confirmed: boolean },
  ): Promise<BillingSummary> {
    if (input.confirmed !== true) {
      throw new AccountError(
        400,
        "confirmation_required",
        "Confirm removing this GitHub seat.",
      );
    }
    if (!Number.isSafeInteger(input.id) || input.id <= 0) {
      throw new AccountError(400, "github_id", "Invalid GitHub account ID.");
    }

    return this.store.withBillingLock(account.id, async (lease) => {
      const nowMs = this.now();
      let workspace = await this.store.getWorkspaceByAccountId(account.id);
      if (
        workspace.account.owner !== account.owner ||
        workspace.account.revision !== input.revision
      ) {
        accountConflict();
      }
      if (!workspace.github.some((item) => item.id === input.id)) {
        throw new AccountError(
          404,
          "github_not_selected",
          "This GitHub account is not currently selected.",
        );
      }

      let storedBilling = await this.store.getBilling(account.id);
      if (!storedBilling?.data.stripeSubscriptionId) {
        throw new AccountError(
          409,
          "billing_not_started",
          "No paid subscription exists for this account.",
        );
      }

      const subscriptionId = storedBilling.data.stripeSubscriptionId;
      const sub = await this.stripe.subscriptions.retrieve(subscriptionId, {
        expand: ["latest_invoice", "pending_update", "schedule"],
      });
      storedBilling = await this.reconcileSubscriptionInsideLock({
        lease,
        accountId: account.id,
        subscription: sub,
        beforeBilling: storedBilling,
        eventCreated: storedBilling.data.lastStripeEventCreated,
      });

      workspace = await this.store.getWorkspaceByAccountId(account.id);
      const pendingSeats = await this.store.listPendingSeats(account.id);
      if (
        sub.pending_update ||
        pendingSeats.some(
          (item) =>
            item.data.status === "pending" ||
            item.data.status === "requires_action",
        )
      ) {
        throw new AccountError(
          409,
          "payment_action_required",
          "Finish or resolve your pending seat payment before removing a seat.",
        );
      }

      const target = workspace.github.find((item) => item.id === input.id);
      if (!target) {
        throw new AccountError(
          404,
          "github_not_selected",
          "This GitHub account is not currently selected.",
        );
      }

      const currentBilling = storedBilling.data;
      const nextQuantity = workspace.github.length - 1;
      const operationId = randomUUID();

      let nextScheduleId = currentBilling.stripeScheduleId;
      let nextScheduledQuantity: number | null =
        nextQuantity < currentBilling.paidCapacity ? nextQuantity : null;

      if (
        currentBilling.subscriptionStatus === "active" ||
        currentBilling.subscriptionStatus === "trialing" ||
        currentBilling.subscriptionStatus === "past_due"
      ) {
        const subItem = subscriptionItemOf(sub);
        const currentQty = Math.min(
          subItem.quantity ?? currentBilling.paidCapacity,
          currentBilling.paidCapacity,
        );
        const existingScheduleId = scheduleIdOf(sub.schedule);

        if (nextQuantity >= currentQty || sub.cancel_at_period_end) {
          if (existingScheduleId) {
            await this.stripe.subscriptionSchedules.release(
              existingScheduleId,
              undefined,
              { idempotencyKey: `${operationId}_rel` },
            );
          }
          nextScheduleId = null;
          nextScheduledQuantity =
            nextQuantity < currentQty ? nextQuantity : null;
        } else {
          const scheduleId =
            existingScheduleId ??
            (
              await this.stripe.subscriptionSchedules.create(
                { from_subscription: sub.id },
                { idempotencyKey: `${operationId}_create` },
              )
            ).id;
          await this.stripe.subscriptionSchedules.update(
            scheduleId,
            {
              end_behavior: "release",
              proration_behavior: "none",
              phases: [
                {
                  items: [{ price: subItem.price.id, quantity: currentQty }],
                  start_date: subItem.current_period_start,
                  end_date: subItem.current_period_end,
                  proration_behavior: "none",
                },
                {
                  items: [{ price: subItem.price.id, quantity: nextQuantity }],
                  start_date: subItem.current_period_end,
                  duration: {
                    interval: subItem.price.recurring?.interval ?? "month",
                    interval_count:
                      subItem.price.recurring?.interval_count ?? 1,
                  },
                  proration_behavior: "none",
                },
              ],
            },
            { idempotencyKey: `${operationId}_update` },
          );
          nextScheduleId = scheduleId;
          nextScheduledQuantity = nextQuantity;
        }
      }

      const nextBilling: AccountBillingRecord = {
        ...currentBilling,
        stripeScheduleId: nextScheduleId,
        scheduledQuantity: nextScheduledQuantity,
        updatedAt: nowMs,
      };
      const op: BillingOperation = {
        operationId,
        accountId: account.id,
        kind: "seat_remove",
        accountRevision: workspace.account.revision,
        targetGitHubAccount: target,
        targetQuantity: nextQuantity,
        stripeIdempotencyKey: operationId,
        ...(nextScheduleId ? { stripeScheduleId: nextScheduleId } : {}),
        status: "succeeded",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };

      await this.store.commitSeatAssignmentTx({
        lease,
        account: workspace.account,
        githubAccount: target,
        mode: "remove",
        billing: nextBilling,
        beforeBilling: storedBilling,
        operation: op,
      });

      return this.getBillingSummary(account);
    });
  }

  async cancelRenewal(
    account: AccountRecord,
    input: { revision: number; confirmed: boolean },
  ): Promise<BillingSummary> {
    if (input.confirmed !== true) {
      throw new AccountError(
        400,
        "confirmation_required",
        "Confirm canceling your renewal.",
      );
    }
    return this.updateRenewalCancellation(account, input.revision, true);
  }

  async restoreRenewal(
    account: AccountRecord,
    input: { revision: number; confirmed: boolean },
  ): Promise<BillingSummary> {
    if (input.confirmed !== true) {
      throw new AccountError(
        400,
        "confirmation_required",
        "Confirm restoring your renewal.",
      );
    }
    return this.updateRenewalCancellation(account, input.revision, false);
  }

  private async updateRenewalCancellation(
    account: AccountRecord,
    expectedRevision: number,
    cancelAtPeriodEnd: boolean,
  ): Promise<BillingSummary> {
    return this.store.withBillingLock(account.id, async (lease) => {
      const nowMs = this.now();
      const workspace = await this.store.getWorkspaceByAccountId(account.id);
      if (
        workspace.account.owner !== account.owner ||
        workspace.account.revision !== expectedRevision
      ) {
        accountConflict();
      }
      const storedBilling = await this.store.getBilling(account.id);
      if (!storedBilling?.data.stripeSubscriptionId) {
        throw new AccountError(
          409,
          "billing_not_started",
          "No subscription exists for this account.",
        );
      }
      if (
        !["active", "trialing", "past_due"].includes(
          storedBilling.data.subscriptionStatus,
        )
      ) {
        throw new AccountError(
          409,
          "subscription_inactive",
          "Renewal settings can only be changed on an active subscription.",
        );
      }

      const operationId = randomUUID();
      const op = await this.store.saveOperation(
        {
          operationId,
          accountId: account.id,
          kind: cancelAtPeriodEnd ? "cancel" : "restore",
          accountRevision: workspace.account.revision,
          stripeIdempotencyKey: operationId,
          status: "pending",
          createdAtMs: nowMs,
          updatedAtMs: nowMs,
        },
        null,
        lease,
      );

      let sub = await this.stripe.subscriptions.retrieve(
        storedBilling.data.stripeSubscriptionId,
        { expand: ["latest_invoice", "pending_update", "schedule"] },
      );
      const schedId = scheduleIdOf(sub.schedule);
      if (cancelAtPeriodEnd && schedId) {
        await this.stripe.subscriptionSchedules.release(schedId, undefined, {
          idempotencyKey: `${operationId}_rel`,
        });
      }

      sub = await this.stripe.subscriptions.update(
        sub.id,
        {
          cancel_at_period_end: cancelAtPeriodEnd,
          expand: ["latest_invoice", "pending_update", "schedule"],
        },
        { idempotencyKey: `${operationId}_sub` },
      );

      if (!cancelAtPeriodEnd && !sub.schedule) {
        const subItem = subscriptionItemOf(sub);
        const currentQty = subItem.quantity ?? 0;
        if (workspace.github.length < currentQty) {
          const created = await this.stripe.subscriptionSchedules.create(
            { from_subscription: sub.id },
            { idempotencyKey: `${operationId}_sc_create` },
          );
          await this.stripe.subscriptionSchedules.update(
            created.id,
            {
              end_behavior: "release",
              proration_behavior: "none",
              phases: [
                {
                  items: [{ price: subItem.price.id, quantity: currentQty }],
                  start_date: subItem.current_period_start,
                  end_date: subItem.current_period_end,
                  proration_behavior: "none",
                },
                {
                  items: [
                    {
                      price: subItem.price.id,
                      quantity: workspace.github.length,
                    },
                  ],
                  start_date: subItem.current_period_end,
                  duration: {
                    interval: subItem.price.recurring?.interval ?? "month",
                    interval_count:
                      subItem.price.recurring?.interval_count ?? 1,
                  },
                  proration_behavior: "none",
                },
              ],
            },
            { idempotencyKey: `${operationId}_sc_update` },
          );
          sub = await this.stripe.subscriptions.retrieve(sub.id, {
            expand: ["latest_invoice", "pending_update", "schedule"],
          });
        }
      }

      await this.reconcileSubscriptionInsideLock({
        lease,
        accountId: account.id,
        subscription: sub,
        beforeBilling: storedBilling,
        eventCreated: storedBilling.data.lastStripeEventCreated,
      });

      await this.store.saveOperation(
        {
          ...op.data,
          status: "succeeded",
          updatedAtMs: this.now(),
        },
        op,
        lease,
      );

      return this.getBillingSummary(account);
    });
  }

  async syncAccount(account: AccountRecord): Promise<BillingSummary> {
    await this.store.withBillingLock(account.id, async (lease) => {
      await this.syncAccountInsideLock(account.id, lease);
    });
    return this.getBillingSummary(account);
  }

  async syncAccountById(
    accountId: string,
    eventCreated?: number,
  ): Promise<void> {
    await this.store.withBillingLock(accountId, async (lease) => {
      await this.syncAccountInsideLock(accountId, lease, eventCreated);
    });
  }

  async syncAccountInsideLock(
    accountId: string,
    lease: BillingLease,
    eventCreated?: number,
  ): Promise<void> {
    const storedBilling = await this.store.getBilling(accountId);
    if (!storedBilling) return;

    let sub: Stripe.Subscription | null = null;
    if (storedBilling.data.stripeSubscriptionId) {
      sub = await this.stripe.subscriptions.retrieve(
        storedBilling.data.stripeSubscriptionId,
        { expand: ["latest_invoice", "pending_update", "schedule"] },
      );
      if (
        !ACTIVE_OR_RECOVERABLE_STATUSES.has(
          sub.status as BillingSubscriptionStatus,
        ) &&
        storedBilling.data.stripeCustomerId
      ) {
        const listed = await this.stripe.subscriptions.list({
          customer: storedBilling.data.stripeCustomerId,
          status: "all",
          limit: 10,
          expand: [
            "data.latest_invoice",
            "data.pending_update",
            "data.schedule",
          ],
        });
        sub = selectCanonicalSubscription(listed.data) ?? sub;
      }
    } else if (storedBilling.data.stripeCustomerId) {
      const listed = await this.stripe.subscriptions.list({
        customer: storedBilling.data.stripeCustomerId,
        status: "all",
        limit: 10,
        expand: ["data.latest_invoice", "data.pending_update", "data.schedule"],
      });
      sub = selectCanonicalSubscription(listed.data);
    }

    if (!sub) {
      await this.store.saveBilling(
        {
          ...storedBilling.data,
          lastReconciledAt: this.now(),
          staleReason: null,
          updatedAt: this.now(),
        },
        storedBilling,
        { lease },
      );
      return;
    }

    await this.reconcileSubscriptionInsideLock({
      lease,
      accountId,
      subscription: sub,
      beforeBilling: storedBilling,
      eventCreated: eventCreated ?? storedBilling.data.lastStripeEventCreated,
    });
  }

  async reconcileSubscriptionInsideLock(params: {
    lease: BillingLease;
    accountId: string;
    subscription: Stripe.Subscription;
    beforeBilling: Stored<AccountBillingRecord> | null;
    eventCreated: number;
  }): Promise<Stored<AccountBillingRecord>> {
    const nowMs = this.now();
    const prev =
      params.beforeBilling?.data ??
      defaultBillingRecord(params.accountId, nowMs);

    const incomingStatus = params.subscription
      .status as BillingSubscriptionStatus;
    const isTerminalOrIncomplete =
      incomingStatus === "canceled" ||
      incomingStatus === "incomplete" ||
      incomingStatus === "incomplete_expired";

    // Protect an active/recoverable subscription from late webhooks for a different
    // canceled/incomplete/incomplete_expired subscription, and protect a previously-paid
    // canceled subscription from being overwritten by an incomplete resubscription.
    if (
      prev.stripeSubscriptionId &&
      prev.stripeSubscriptionId !== params.subscription.id &&
      ((ACTIVE_OR_RECOVERABLE_STATUSES.has(prev.subscriptionStatus) &&
        isTerminalOrIncomplete) ||
        (prev.subscriptionStatus === "canceled" &&
          prev.hasEverPaid &&
          (incomingStatus === "incomplete" ||
            incomingStatus === "incomplete_expired")))
    ) {
      return params.beforeBilling!;
    }

    const sub = params.subscription;
    const subItem = subscriptionItemOf(sub);
    const latestInvoice = expandedInvoice(sub.latest_invoice);
    const customerId =
      typeof sub.customer === "string" ? sub.customer : sub.customer.id;
    const itemQty = subItem.quantity ?? 0;

    const status = sub.status as BillingSubscriptionStatus;
    const isActiveOrTrialing = status === "active" || status === "trialing";
    const hasEverPaid =
      prev.hasEverPaid ||
      isActiveOrTrialing ||
      status === "past_due" ||
      status === "unpaid" ||
      status === "paused";

    // Inspect pending seat additions BEFORE finalizing paidCapacity so an open
    // upgrade invoice (even when pending_update is null) cannot inflate capacity.
    const pendingSeats = await this.store.listPendingSeats(params.accountId);
    const workspace = await this.store.getWorkspaceByAccountId(
      params.accountId,
    );
    const promoteSeats: Parameters<
      StripeBillingStore["reconcileBillingTx"]
    >[0]["promoteSeats"] = [];
    const voidPendingSeats: Parameters<
      StripeBillingStore["reconcileBillingTx"]
    >[0]["voidPendingSeats"] = [];
    const updatePendingSeats: Parameters<
      StripeBillingStore["reconcileBillingTx"]
    >[0]["updatePendingSeats"] = [];
    let minUnresolvedTargetQty: number | null = null;

    for (const pending of pendingSeats) {
      if (pending.data.stripeSubscriptionId !== sub.id) continue;
      const op = await this.store.getOperation(
        params.accountId,
        pending.data.operationId,
      );

      let invoiceStatus = latestInvoice?.status ?? null;
      let invoiceId = pending.data.stripeInvoiceId ?? latestInvoice?.id ?? null;
      let hostedUrl =
        latestInvoice?.hosted_invoice_url ?? pending.data.hostedInvoiceUrl;

      if (
        pending.data.stripeInvoiceId &&
        latestInvoice?.id !== pending.data.stripeInvoiceId
      ) {
        const fetchedInvoice = await this.stripe.invoices.retrieve(
          pending.data.stripeInvoiceId,
        );
        invoiceStatus = fetchedInvoice.status;
        invoiceId = fetchedInvoice.id;
        hostedUrl = fetchedInvoice.hosted_invoice_url ?? hostedUrl;
      }

      if (
        !sub.pending_update &&
        isActiveOrTrialing &&
        itemQty >= pending.data.targetQuantity &&
        invoiceStatus === "paid"
      ) {
        promoteSeats.push({
          account: workspace.account,
          pending,
          operation: op,
          alreadySelected: workspace.github.some(
            (item) => item.id === pending.data.githubAccount.id,
          ),
        });
      } else if (
        (!sub.pending_update &&
          (invoiceStatus === "void" ||
            invoiceStatus === "uncollectible" ||
            itemQty < pending.data.targetQuantity)) ||
        status === "canceled" ||
        status === "incomplete_expired"
      ) {
        voidPendingSeats.push({
          pending,
          operation: op,
          failureCode:
            invoiceStatus === "void" ? "invoice_voided" : "payment_failed",
        });
      } else {
        minUnresolvedTargetQty =
          minUnresolvedTargetQty === null
            ? pending.data.targetQuantity
            : Math.min(minUnresolvedTargetQty, pending.data.targetQuantity);
        if (sub.pending_update || invoiceStatus === "open") {
          if (
            pending.data.status !== "requires_action" ||
            pending.data.stripeInvoiceId !== invoiceId ||
            pending.data.hostedInvoiceUrl !== hostedUrl
          ) {
            updatePendingSeats.push({
              pending,
              next: {
                ...pending.data,
                status: "requires_action",
                stripeInvoiceId: invoiceId,
                hostedInvoiceUrl: hostedUrl ?? null,
                updatedAtMs: nowMs,
              },
              operation: op,
              nextOperation: op
                ? {
                    ...op.data,
                    status: "requires_action",
                    ...(invoiceId ? { stripeInvoiceId: invoiceId } : {}),
                    hostedInvoiceUrl: hostedUrl ?? null,
                    updatedAtMs: nowMs,
                  }
                : undefined,
            });
          }
        }
      }
    }

    let paidCapacity =
      status === "incomplete" || status === "incomplete_expired"
        ? 0
        : isActiveOrTrialing ||
            status === "past_due" ||
            status === "unpaid" ||
            status === "paused"
          ? itemQty
          : prev.paidCapacity;
    if (
      minUnresolvedTargetQty !== null &&
      paidCapacity >= minUnresolvedTargetQty
    ) {
      paidCapacity = Math.max(0, minUnresolvedTargetQty - 1);
    }

    // 14-day recovery anchor: set ONCE on first unpaid renewal; never shifted on retries.
    let recoveryStartedAt = prev.recoveryStartedAt;
    let recoveryAnchorInvoiceId = prev.recoveryAnchorInvoiceId;
    let recoveryEndsAt = prev.recoveryEndsAt;

    if (isActiveOrTrialing) {
      recoveryStartedAt = null;
      recoveryAnchorInvoiceId = null;
      recoveryEndsAt = null;
    } else if (status === "past_due" || status === "unpaid") {
      if (recoveryStartedAt === null || recoveryEndsAt === null) {
        const unpaidInvoice =
          latestInvoice &&
          latestInvoice.status !== "paid" &&
          latestInvoice.status !== "void"
            ? latestInvoice
            : null;
        recoveryStartedAt =
          unpaidInvoice?.created ??
          prev.currentPeriodEnd ??
          subItem.current_period_start;
        recoveryAnchorInvoiceId =
          unpaidInvoice?.id ?? prev.recoveryAnchorInvoiceId;
        recoveryEndsAt = recoveryStartedAt + RECOVERY_WINDOW_SECONDS;
      }
    } else if (status === "paused") {
      if (recoveryStartedAt === null || recoveryEndsAt === null) {
        recoveryStartedAt =
          prev.currentPeriodEnd ?? subItem.current_period_start;
        recoveryEndsAt = recoveryStartedAt + RECOVERY_WINDOW_SECONDS;
      }
    }

    const schedId = status === "canceled" ? null : scheduleIdOf(sub.schedule);
    const schedQty =
      status === "canceled"
        ? null
        : scheduledNextQuantity(sub, subItem.current_period_end, paidCapacity);

    const nextRecord: AccountBillingRecord = {
      accountId: params.accountId,
      stripeCustomerId: customerId,
      stripeSubscriptionId: sub.id,
      stripeSubscriptionItemId: subItem.id,
      stripeScheduleId: schedId,
      priceId: subItem.price.id,
      currency: subItem.price.currency ?? prev.currency,
      unitAmountCents: subItem.price.unit_amount ?? prev.unitAmountCents,
      subscriptionStatus: status,
      paidCapacity,
      scheduledQuantity: schedQty,
      currentPeriodStart: subItem.current_period_start,
      currentPeriodEnd: subItem.current_period_end,
      cancelAtPeriodEnd: Boolean(sub.cancel_at_period_end),
      canceledAt: sub.canceled_at,
      endedAt: sub.ended_at,
      hasEverPaid,
      recoveryStartedAt,
      recoveryAnchorInvoiceId,
      recoveryEndsAt,
      lastStripeEventCreated: Math.max(
        prev.lastStripeEventCreated,
        params.eventCreated,
      ),
      lastReconciledAt: nowMs,
      staleReason: null,
      openCheckoutSessionId:
        status === "incomplete" ? (prev.openCheckoutSessionId ?? null) : null,
      openCheckoutOperationId:
        status === "incomplete" ? (prev.openCheckoutOperationId ?? null) : null,
      updatedAt: nowMs,
    };

    const saved = await this.store.reconcileBillingTx({
      lease: params.lease,
      billing: nextRecord,
      beforeBilling: params.beforeBilling,
      ensureSubscriptionIndex:
        status !== "incomplete" && status !== "incomplete_expired",
      promoteSeats,
      voidPendingSeats,
      updatePendingSeats,
    });

    const { onFirstPayment } = this;
    if (
      onFirstPayment &&
      !prev.hasEverPaid &&
      hasEverPaid &&
      latestInvoice?.status === "paid" &&
      latestInvoice.amount_paid > 0 &&
      typeof latestInvoice.currency === "string" &&
      latestInvoice.currency.length > 0
    ) {
      const properties = {
        amount_minor: latestInvoice.amount_paid,
        currency: latestInvoice.currency,
        seat_count: itemQty,
      };
      params.lease.afterUnlock.push(() =>
        onFirstPayment(params.accountId, properties),
      );
    }
    return saved;
  }

  async reconcileBillingAccounts(options?: {
    maxAgeMs?: number;
    limit?: number;
    pageSize?: number;
  }): Promise<ReconcileSummary> {
    const maxAgeMs = options?.maxAgeMs ?? 15 * 60_000;
    const maxEntries = options?.limit;
    const pageSize = Math.max(1, options?.pageSize ?? 100);
    const entries: Awaited<
      ReturnType<StripeBillingStore["listActiveBillingPage"]>
    >["items"] = [];
    let cursor:
      | Awaited<
          ReturnType<StripeBillingStore["listActiveBillingPage"]>
        >["nextCursor"]
      | undefined;

    do {
      const remaining =
        maxEntries !== undefined ? maxEntries - entries.length : pageSize;
      if (remaining <= 0) break;
      const page = await this.store.listActiveBillingPage({
        limit: Math.min(pageSize, remaining),
        cursor,
      });
      entries.push(...page.items);
      cursor = page.nextCursor;
    } while (
      cursor &&
      (maxEntries === undefined || entries.length < maxEntries)
    );

    const nowMs = this.now();

    let checked = 0;
    let updated = 0;
    let oldestReconciledAgeMs: number | null = null;
    const failures: Array<{ accountId: string; errorName: string }> = [];

    for (const entry of entries) {
      const stored = await this.store.getBilling(entry.data.accountId);
      if (!stored) continue;
      const b = stored.data;
      if (!b.stripeSubscriptionId && !b.stripeCustomerId) continue;

      const lastReconciled = b.lastReconciledAt ?? b.updatedAt;
      const ageMs = Math.max(0, nowMs - lastReconciled);
      const pendingSeats = await this.store.listPendingSeats(b.accountId);
      const periodDue =
        b.currentPeriodEnd !== null && b.currentPeriodEnd * 1000 <= nowMs;
      const recoveryDue =
        b.recoveryEndsAt !== null && b.recoveryEndsAt * 1000 <= nowMs;
      const needsSync =
        ageMs >= maxAgeMs ||
        periodDue ||
        recoveryDue ||
        pendingSeats.length > 0 ||
        b.staleReason !== null;

      if (!needsSync) {
        oldestReconciledAgeMs =
          oldestReconciledAgeMs === null
            ? ageMs
            : Math.max(oldestReconciledAgeMs, ageMs);
        continue;
      }

      checked++;
      try {
        await this.syncAccountById(b.accountId);
        updated++;
      } catch (error) {
        const errorName = error instanceof Error ? error.name : "UnknownError";
        failures.push({ accountId: b.accountId, errorName });
        oldestReconciledAgeMs =
          oldestReconciledAgeMs === null
            ? ageMs
            : Math.max(oldestReconciledAgeMs, ageMs);

        // If a period rollover or pending payment is ambiguous and Stripe failed,
        // mark staleReason so licensing fails closed (503) instead of guessing denial or infinite free access.
        if ((periodDue && !b.cancelAtPeriodEnd) || pendingSeats.length > 0) {
          try {
            await this.store.withBillingLock(b.accountId, async (lease) => {
              const latest = await this.store.getBilling(b.accountId);
              if (latest && !latest.data.staleReason) {
                await this.store.saveBilling(
                  {
                    ...latest.data,
                    staleReason: "stripe_reconciliation_failed",
                    updatedAt: this.now(),
                  },
                  latest,
                  { lease },
                );
              }
            });
          } catch {
            /* Lock contention or DynamoDB error already accounted for in failures */
          }
        }
      }
    }

    return { checked, updated, oldestReconciledAgeMs, failures };
  }
}

function selectCanonicalSubscription(
  subscriptions: Stripe.Subscription[],
): Stripe.Subscription | null {
  if (!subscriptions.length) return null;
  const priority = (status: Stripe.Subscription.Status) => {
    switch (status) {
      case "active":
      case "trialing":
        return 5;
      case "past_due":
      case "unpaid":
        return 4;
      case "paused":
        return 3;
      case "canceled":
        return 2;
      case "incomplete":
        return 1;
      default:
        return 0;
    }
  };
  return [...subscriptions].sort((a, b) => {
    const diff = priority(b.status) - priority(a.status);
    return diff !== 0 ? diff : b.created - a.created;
  })[0];
}

export function extractSubscriptionIdFromInvoice(
  invoice: Stripe.Invoice,
): string | null {
  return invoiceSubscriptionId(invoice);
}
