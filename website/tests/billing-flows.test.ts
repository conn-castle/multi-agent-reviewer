import assert from "node:assert/strict";
import { test } from "node:test";
import type {
  AttributeValue,
  DynamoDBClient,
  TransactWriteItem,
} from "@aws-sdk/client-dynamodb";
import Stripe from "stripe";
import { AccountError, type GitHubAccount } from "../lib/account.ts";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { captureServerConversion } from "../lib/server-analytics.ts";
import { StripeBillingService } from "../lib/stripe-billing.ts";
import { StripeBillingStore } from "../lib/stripe-store.ts";
import { STRIPE_API_VERSION, type StripeGateway } from "../lib/stripe-types.ts";
import { processStripeWebhook } from "../lib/stripe-webhook.ts";

type DynamoRow = Record<string, AttributeValue>;

function createInMemoryDynamoClient(): DynamoDBClient {
  const rows = new Map<string, DynamoRow>();
  const keyOf = (k: Record<string, AttributeValue>) => `${k.pk.S}\0${k.sk.S}`;

  function matchesCondition(
    existing: DynamoRow | undefined,
    expr?: string,
    names?: Record<string, string>,
    values?: Record<string, AttributeValue>,
  ): boolean {
    if (!expr) return true;
    const resolveName = (token: string) => names?.[token] ?? token;
    if (expr === "attribute_not_exists(pk)") return existing === undefined;
    if (expr === "attribute_exists(pk)") return existing !== undefined;
    if (expr === "version = :version") {
      return (
        existing !== undefined &&
        existing.version?.N === values?.[":version"]?.N
      );
    }
    if (expr === "#owner = :owner AND revision = :revision") {
      return (
        existing !== undefined &&
        existing[resolveName("#owner")]?.S === values?.[":owner"]?.S &&
        existing.revision?.N === values?.[":revision"]?.N
      );
    }
    if (expr === "#data = :data AND leaseUntil > :now") {
      return (
        existing !== undefined &&
        existing[resolveName("#data")]?.S === values?.[":data"]?.S &&
        Number(existing.leaseUntil?.N ?? 0) > Number(values?.[":now"]?.N ?? 0)
      );
    }
    throw new Error(`Unsupported test ConditionExpression: ${expr}`);
  }

  return {
    async send(command: {
      constructor: { name: string };
      input: Record<string, unknown>;
    }) {
      const name = command.constructor.name;
      if (name === "GetItemCommand") {
        const k = command.input.Key as Record<string, AttributeValue>;
        const item = rows.get(keyOf(k));
        return { Item: item ? structuredClone(item) : undefined };
      }
      if (name === "QueryCommand") {
        const values = command.input.ExpressionAttributeValues as Record<
          string,
          AttributeValue
        >;
        const pk = values[":pk"].S!;
        const prefix = values[":prefix"]?.S ?? "";
        const exclusiveStartKey = command.input.ExclusiveStartKey as
          Record<string, AttributeValue> | undefined;
        const limit = command.input.Limit as number | undefined;
        let matched = [...rows.values()]
          .filter(
            (row) =>
              row.pk.S === pk && (!prefix || row.sk.S!.startsWith(prefix)),
          )
          .sort((a, b) => a.sk.S!.localeCompare(b.sk.S!));
        if (exclusiveStartKey?.sk?.S) {
          const startSk = exclusiveStartKey.sk.S;
          matched = matched.filter((row) => row.sk.S! > startSk);
        }
        const page =
          limit !== undefined && matched.length > limit
            ? matched.slice(0, limit)
            : matched;
        const last =
          limit !== undefined && matched.length > limit
            ? page[page.length - 1]
            : undefined;
        return {
          Items: page.map((row) => structuredClone(row)),
          ...(last ? { LastEvaluatedKey: { pk: last.pk, sk: last.sk } } : {}),
        };
      }
      if (name === "TransactWriteItemsCommand") {
        const txItems = command.input.TransactItems as TransactWriteItem[];
        const reasons: { Code: string }[] = [];
        let failed = false;
        for (const item of txItems) {
          const op =
            item.ConditionCheck ?? item.Put ?? item.Update ?? item.Delete;
          if (!op) continue;
          const k =
            "Key" in op && op.Key
              ? (op.Key as Record<string, AttributeValue>)
              : ((op as { Item: DynamoRow }).Item as Record<
                  string,
                  AttributeValue
                >);
          const existing = rows.get(keyOf(k));
          const ok = matchesCondition(
            existing,
            op.ConditionExpression,
            op.ExpressionAttributeNames,
            op.ExpressionAttributeValues,
          );
          reasons.push({ Code: ok ? "None" : "ConditionalCheckFailed" });
          if (!ok) failed = true;
        }
        if (failed) {
          const err = new Error("Transaction cancelled") as Error & {
            CancellationReasons: { Code: string }[];
          };
          err.name = "TransactionCanceledException";
          err.CancellationReasons = reasons;
          throw err;
        }
        for (const item of txItems) {
          if (item.Put) {
            const next = structuredClone(item.Put.Item as DynamoRow);
            rows.set(keyOf(next), next);
          } else if (item.Delete) {
            const k = item.Delete.Key as Record<string, AttributeValue>;
            rows.delete(keyOf(k));
          } else if (item.Update) {
            const k = item.Update.Key as Record<string, AttributeValue>;
            const existing = rows.get(keyOf(k))!;
            const next = structuredClone(existing);
            next.revision = { N: String(Number(next.revision.N) + 1) };
            rows.set(keyOf(k), next);
          }
        }
        return {};
      }
      throw new Error(`Unsupported DynamoDB test command: ${name}`);
    },
  } as unknown as DynamoDBClient;
}

class FakeStripeState {
  readonly realStripe = new Stripe("sk_test_fake_key_123", {
    apiVersion: STRIPE_API_VERSION,
  });
  readonly webhookSecret = "whsec_test_secret_123456";
  readonly priceId = "price_mar_500";
  nowSec = 1_760_000_000;
  nextId = 1;
  customers = new Map<string, Stripe.Customer>();
  sessions = new Map<string, Stripe.Checkout.Session>();
  subscriptions = new Map<string, Stripe.Subscription>();
  invoices = new Map<string, Stripe.Invoice>();
  schedules = new Map<string, Stripe.SubscriptionSchedule>();
  portalConfigs: Stripe.BillingPortal.Configuration[] = [];
  portalSessions: Stripe.BillingPortal.Session[] = [];
  idempotencyResponses = new Map<string, unknown>();

  // Test behavioral switches
  nextUpdateBehavior:
    | "paid"
    | "requires_action"
    | "open_invoice_no_pending_update"
    | "void_phase_race" = "paid";
  failOnSubscriptionUpdate: boolean | Error = false;
  createCalls = {
    checkout: 0,
    checkoutExpire: 0,
    portalConfig: 0,
    subUpdate: 0,
    scheduleCreate: 0,
    scheduleUpdate: 0,
    scheduleRelease: 0,
  };

  makeSub(params: {
    id?: string;
    customer: string;
    quantity: number;
    status: Stripe.Subscription.Status;
    periodStart?: number;
    periodEnd?: number;
    metadata?: Record<string, string>;
  }): Stripe.Subscription {
    const id = params.id ?? `sub_test_${this.nextId++}`;
    const itemId = `si_${id}`;
    const periodStart = params.periodStart ?? this.nowSec;
    const periodEnd = params.periodEnd ?? periodStart + 30 * 86_400;
    const invId = `in_init_${this.nextId++}`;
    const invStatus: Stripe.Invoice.Status =
      params.status === "active"
        ? "paid"
        : params.status === "incomplete"
          ? "open"
          : "open";
    const invoice = this.makeInvoice({
      id: invId,
      customer: params.customer,
      subscriptionId: id,
      status: invStatus,
      amountDue: params.quantity * 500,
      created: periodStart,
    });
    const sub = {
      id,
      object: "subscription",
      customer: params.customer,
      status: params.status,
      cancel_at_period_end: false,
      canceled_at: null,
      ended_at: null,
      created: periodStart,
      start_date: periodStart,
      metadata: params.metadata ?? {},
      latest_invoice: invoice,
      pending_update: null,
      schedule: null,
      items: {
        object: "list",
        data: [
          {
            id: itemId,
            object: "subscription_item",
            created: periodStart,
            current_period_start: periodStart,
            current_period_end: periodEnd,
            quantity: params.quantity,
            subscription: id,
            price: {
              id: this.priceId,
              object: "price",
              currency: "usd",
              unit_amount: 500,
              recurring: { interval: "month", interval_count: 1 },
            } as unknown as Stripe.Price,
          } as unknown as Stripe.SubscriptionItem,
        ],
      } as Stripe.ApiList<Stripe.SubscriptionItem>,
    } as unknown as Stripe.Subscription;
    this.subscriptions.set(id, sub);
    return sub;
  }

  makeInvoice(params: {
    id?: string;
    customer: string;
    subscriptionId: string;
    status: Stripe.Invoice.Status;
    amountDue: number;
    created?: number;
    hostedUrl?: string | null;
    clientSecret?: string;
    subMetadata?: Record<string, string>;
  }): Stripe.Invoice {
    const id = params.id ?? `in_test_${this.nextId++}`;
    const invoice = {
      id,
      object: "invoice",
      customer: params.customer,
      status: params.status,
      amount_due: params.amountDue,
      subtotal: params.amountDue,
      total: params.amountDue,
      total_taxes: [],
      currency: "usd",
      created: params.created ?? this.nowSec,
      hosted_invoice_url:
        params.hostedUrl === undefined
          ? `https://invoice.stripe.test/${id}`
          : params.hostedUrl,
      confirmation_secret: params.clientSecret
        ? { client_secret: params.clientSecret, type: "payment_intent" }
        : null,
      parent: {
        type: "subscription_details",
        quote_details: null,
        subscription_details: {
          subscription: params.subscriptionId,
          metadata: params.subMetadata ?? {},
        },
      },
    } as unknown as Stripe.Invoice;
    this.invoices.set(id, invoice);
    return invoice;
  }

  proratedCents(
    sub: Stripe.Subscription,
    targetQuantity: number,
    prorationDate: number,
  ): number {
    const item = sub.items.data[0];
    const currentQty = item.quantity ?? 0;
    const delta = targetQuantity - currentQty;
    const totalSpan = Math.max(
      1,
      item.current_period_end - item.current_period_start,
    );
    const remaining = Math.max(0, item.current_period_end - prorationDate);
    return Math.round((delta * 500 * remaining) / totalSpan);
  }

  signEvent(
    type: string,
    dataObject: Record<string, unknown>,
    options: { id?: string; created?: number; secret?: string } = {},
  ): { payload: string; signature: string; event: Stripe.Event } {
    const event = {
      id: options.id ?? `evt_test_${this.nextId++}`,
      object: "event",
      api_version: STRIPE_API_VERSION,
      created: options.created ?? this.nowSec,
      type,
      data: { object: dataObject },
    } as unknown as Stripe.Event;
    const payload = JSON.stringify(event);
    const signature = this.realStripe.webhooks.generateTestHeaderString({
      payload,
      secret: options.secret ?? this.webhookSecret,
    });
    return { payload, signature, event };
  }

  gateway(): StripeGateway {
    const self = this;
    return {
      customers: {
        async create(params, options) {
          const idem = options?.idempotencyKey;
          if (idem && self.idempotencyResponses.has(`cust:${idem}`)) {
            const prior = self.idempotencyResponses.get(`cust:${idem}`) as {
              params: Stripe.CustomerCreateParams;
              customer: Stripe.Customer;
            };
            assert.deepEqual(params, prior.params);
            return prior.customer;
          }
          const customer = {
            id: `cus_test_${self.nextId++}`,
            object: "customer",
            metadata: params.metadata ?? {},
          } as unknown as Stripe.Customer;
          self.customers.set(customer.id, customer);
          if (idem)
            self.idempotencyResponses.set(`cust:${idem}`, { params, customer });
          return customer;
        },
        async update(id, params) {
          const customer = self.customers.get(id)!;
          const updated = {
            ...customer,
            metadata: { ...customer.metadata, ...params.metadata },
          } as Stripe.Customer;
          self.customers.set(id, updated);
          return updated;
        },
      },
      checkout: {
        sessions: {
          async create(params, options) {
            const idem = options?.idempotencyKey;
            if (idem && self.idempotencyResponses.has(`cs:${idem}`)) {
              return self.idempotencyResponses.get(
                `cs:${idem}`,
              ) as Stripe.Checkout.Session;
            }
            self.createCalls.checkout++;
            const id = `cs_test_${self.nextId++}`;
            const session = {
              id,
              object: "checkout.session",
              status: "open",
              url: `https://checkout.stripe.test/c/${id}`,
              customer: params.customer as string,
              client_reference_id: params.client_reference_id ?? null,
              payment_status: "unpaid",
              subscription: null,
              success_url: params.success_url ?? null,
              cancel_url: params.cancel_url ?? null,
              metadata: params.metadata ?? {},
            } as unknown as Stripe.Checkout.Session;
            self.sessions.set(id, session);
            if (idem) self.idempotencyResponses.set(`cs:${idem}`, session);
            return session;
          },
          async retrieve(id) {
            const found = self.sessions.get(id);
            if (!found) throw new Error(`Missing checkout session ${id}`);
            return structuredClone(found);
          },
          async expire(id) {
            const found = self.sessions.get(id);
            if (!found) throw new Error(`Missing checkout session ${id}`);
            self.createCalls.checkoutExpire++;
            found.status = "expired";
            return structuredClone(found);
          },
        },
      },
      billingPortal: {
        configurations: {
          async list() {
            return { data: self.portalConfigs };
          },
          async create(params) {
            self.createCalls.portalConfig++;
            const cfg = {
              id: `bpc_test_${self.nextId++}`,
              object: "billing_portal.configuration",
              active: true,
              metadata: params.metadata ?? {},
              features: params.features,
            } as unknown as Stripe.BillingPortal.Configuration;
            self.portalConfigs.push(cfg);
            return cfg;
          },
        },
        sessions: {
          async create(params) {
            const sess = {
              id: `bps_test_${self.nextId++}`,
              object: "billing_portal.session",
              customer: params.customer,
              configuration: params.configuration,
              return_url: params.return_url,
              url: `https://billing.stripe.test/p/${self.nextId}`,
            } as unknown as Stripe.BillingPortal.Session;
            self.portalSessions.push(sess);
            return sess;
          },
        },
      },
      invoices: {
        async createPreview(params) {
          const sub = self.subscriptions.get(params.subscription!);
          if (!sub) throw new Error("Missing subscription for createPreview");
          const item = sub.items.data[0];
          const targetQty =
            params.subscription_details?.items?.[0]?.quantity ??
            item.quantity ??
            0;
          const prorationDate =
            params.subscription_details?.proration_date ?? self.nowSec;
          const amountDue = self.proratedCents(sub, targetQty, prorationDate);
          return {
            object: "invoice",
            currency: "usd",
            amount_due: amountDue,
            subtotal: amountDue,
            total: amountDue,
            total_taxes: [],
            period_start: item.current_period_start,
            period_end: item.current_period_end,
          } as unknown as Stripe.Invoice;
        },
        async retrieve(id) {
          const inv = self.invoices.get(id);
          if (!inv) throw new Error(`Missing invoice ${id}`);
          return structuredClone(inv);
        },
      },
      subscriptions: {
        async retrieve(id) {
          const sub = self.subscriptions.get(id);
          if (!sub) throw new Error(`Missing subscription ${id}`);
          const copy = structuredClone(sub);
          if (typeof copy.schedule === "string") {
            const sched = self.schedules.get(copy.schedule);
            if (sched) copy.schedule = structuredClone(sched);
          }
          if (typeof copy.latest_invoice === "string") {
            const inv = self.invoices.get(copy.latest_invoice);
            if (inv) copy.latest_invoice = structuredClone(inv);
          }
          return copy;
        },
        async update(id, params, options) {
          const idem = options?.idempotencyKey;
          if (idem && self.idempotencyResponses.has(`sub_upd:${idem}`)) {
            return structuredClone(
              self.idempotencyResponses.get(
                `sub_upd:${idem}`,
              ) as Stripe.Subscription,
            );
          }
          if (self.failOnSubscriptionUpdate) {
            if (self.failOnSubscriptionUpdate instanceof Error) {
              throw self.failOnSubscriptionUpdate;
            }
            throw new Error("Simulated Stripe subscription update failure");
          }
          self.createCalls.subUpdate++;
          const sub = self.subscriptions.get(id);
          if (!sub) throw new Error(`Missing subscription ${id}`);

          if (params.cancel_at_period_end !== undefined) {
            sub.cancel_at_period_end = params.cancel_at_period_end;
          }

          if (params.items?.[0]?.quantity !== undefined) {
            const targetQty = params.items[0].quantity;
            const prorationDate = params.proration_date ?? self.nowSec;
            const amountDue = self.proratedCents(sub, targetQty, prorationDate);
            const customerId =
              typeof sub.customer === "string" ? sub.customer : sub.customer.id;

            if (self.nextUpdateBehavior === "paid") {
              sub.items.data[0].quantity = targetQty;
              sub.pending_update = null;
              sub.latest_invoice = self.makeInvoice({
                customer: customerId,
                subscriptionId: sub.id,
                status: "paid",
                amountDue,
              });
            } else if (self.nextUpdateBehavior === "requires_action") {
              sub.pending_update = {
                expires_at: self.nowSec + 86_400,
                subscription_items: [
                  { ...sub.items.data[0], quantity: targetQty },
                ],
                billing_cycle_anchor: null,
                trial_end: null,
                trial_from_plan: null,
              } as Stripe.Subscription.PendingUpdate;
              sub.latest_invoice = self.makeInvoice({
                customer: customerId,
                subscriptionId: sub.id,
                status: "open",
                amountDue,
                clientSecret: `pi_secret_${self.nextId}`,
              });
            } else if (
              self.nextUpdateBehavior === "open_invoice_no_pending_update"
            ) {
              sub.items.data[0].quantity = targetQty;
              sub.pending_update = null;
              sub.latest_invoice = self.makeInvoice({
                customer: customerId,
                subscriptionId: sub.id,
                status: "open",
                amountDue,
                clientSecret: `pi_secret_${self.nextId}`,
              });
            } else if (self.nextUpdateBehavior === "void_phase_race") {
              sub.pending_update = null;
              sub.latest_invoice = self.makeInvoice({
                customer: customerId,
                subscriptionId: sub.id,
                status: "void",
                amountDue,
              });
            }
          }

          const copy = structuredClone(sub);
          if (idem) self.idempotencyResponses.set(`sub_upd:${idem}`, copy);
          return copy;
        },
        async list(params) {
          const list = [...self.subscriptions.values()]
            .filter((s) =>
              params?.customer
                ? (typeof s.customer === "string"
                    ? s.customer
                    : s.customer.id) === params.customer
                : true,
            )
            .map((s) => structuredClone(s));
          return { data: list };
        },
      },
      subscriptionSchedules: {
        async create(params, options) {
          const idem = options?.idempotencyKey;
          if (idem && self.idempotencyResponses.has(`sc_c:${idem}`)) {
            return structuredClone(
              self.idempotencyResponses.get(
                `sc_c:${idem}`,
              ) as Stripe.SubscriptionSchedule,
            );
          }
          self.createCalls.scheduleCreate++;
          const sub = self.subscriptions.get(params.from_subscription!);
          if (!sub) throw new Error("Missing subscription for schedule create");
          const schedId = `sub_sched_${self.nextId++}`;
          const item = sub.items.data[0];
          const sched = {
            id: schedId,
            object: "subscription_schedule",
            status: "active",
            subscription: sub.id,
            customer: sub.customer,
            end_behavior: "release",
            phases: [
              {
                start_date: item.current_period_start,
                end_date: item.current_period_end,
                items: [{ price: item.price.id, quantity: item.quantity }],
              },
            ],
          } as unknown as Stripe.SubscriptionSchedule;
          self.schedules.set(schedId, sched);
          sub.schedule = schedId;
          if (idem) self.idempotencyResponses.set(`sc_c:${idem}`, sched);
          return structuredClone(sched);
        },
        async update(id, params) {
          self.createCalls.scheduleUpdate++;
          const sched = self.schedules.get(id);
          if (!sched) throw new Error(`Missing schedule ${id}`);
          if (params.phases) {
            sched.phases = params.phases.map((p) => ({
              start_date:
                typeof p.start_date === "number" ? p.start_date : self.nowSec,
              end_date:
                typeof p.end_date === "number"
                  ? p.end_date
                  : (typeof p.start_date === "number"
                      ? p.start_date
                      : self.nowSec) +
                    30 * 86_400,
              items: p.items.map((it) => ({
                price: it.price ?? self.priceId,
                quantity: it.quantity ?? 0,
              })),
            })) as unknown as Stripe.SubscriptionSchedule.Phase[];
          }
          if (params.end_behavior) {
            sched.end_behavior =
              params.end_behavior as Stripe.SubscriptionSchedule.EndBehavior;
          }
          return structuredClone(sched);
        },
        async release(id) {
          self.createCalls.scheduleRelease++;
          const sched = self.schedules.get(id);
          if (!sched) throw new Error(`Missing schedule ${id}`);
          sched.status = "released";
          const subId =
            typeof sched.subscription === "string"
              ? sched.subscription
              : sched.subscription?.id;
          if (subId) {
            const sub = self.subscriptions.get(subId);
            if (sub) sub.schedule = null;
          }
          return structuredClone(sched);
        },
      },
      webhooks: self.realStripe.webhooks,
    };
  }
}

function setupHarness(onFirstPayment?: StripeBillingService["onFirstPayment"]) {
  const dynamo = createInMemoryDynamoClient();
  const table = "mar-billing-unit";
  const accountStore = new DynamoAccountStore(dynamo, table);
  const stripeState = new FakeStripeState();
  const billingStore = new StripeBillingStore(
    dynamo,
    table,
    () => stripeState.nowSec * 1000,
  );
  const profiles: Record<string, GitHubAccount> = {
    alice: { id: 101, login: "alice", name: "Alice", email: null },
    bob: { id: 202, login: "bob", name: "Bob", email: "bob@example.com" },
    carol: { id: 303, login: "carol", name: "Carol", email: null },
    dependabot: {
      id: 49699333,
      login: "dependabot[bot]",
      name: null,
      email: null,
    },
  };
  const service = new StripeBillingService({
    store: billingStore,
    stripe: stripeState.gateway(),
    priceId: stripeState.priceId,
    lookupGitHub: async (login) => {
      const found = profiles[login.toLowerCase()];
      if (!found) throw new AccountError(404, "github_not_found", "Not found");
      return found;
    },
    now: () => stripeState.nowSec * 1000,
    getAcquisition: (id) => accountStore.getAcquisition(id),
    onFirstPayment,
  });
  return { accountStore, billingStore, stripeState, service, profiles };
}

test("Checkout lifecycle: requires >= 1 seat, incomplete checkout never grants paid, completed webhook activates paid, Portal disables quantity edits, duplicate active blocked", async (t) => {
  const original = process.env;
  t.after(() => (process.env = original));
  process.env = { ...original, MAR_ANALYTICS_ENABLED: "true" };
  const post = t.mock.method(
    globalThis,
    "fetch",
    async () => new Response(null, { status: 500 }),
  );
  t.mock.method(console, "error", () => {});
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness(async (id, properties) => {
      // A concurrent billing request must be able to acquire the lock during delivery.
      await billingStore.withBillingLock(id, async () => {});
      await captureServerConversion(
        "first_payment_received",
        id,
        (key) => accountStore.getAcquisition(key),
        properties,
      );
    });
  let account = await accountStore.ownerAccount("owner_checkout");
  const start = (handoff?: () => Promise<void>) =>
    service.createCheckoutSession(
      account,
      "https://multiagentreviewer.com",
      account.revision,
      handoff,
    );
  // 0 selected accounts cannot start Checkout
  await assert.rejects(
    start(),
    (err: unknown) =>
      err instanceof AccountError && err.code === "no_accounts_selected",
  );

  // Select 2 seats pre-purchase
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_checkout");
  await accountStore.add(account, profiles.bob);
  account = await accountStore.ownerAccount("owner_checkout");

  // Customer created, but its ID wasn't saved. Attribution arrives before retry.
  t.mock.method(
    billingStore,
    "saveBilling",
    async () => {
      throw new Error("ddb");
    },
    { times: 1 },
  );
  await assert.rejects(start(), /ddb/);
  const acquisition = { utm_source: "google", gclid: "g_1" };
  const checkout = await start(() =>
    accountStore.saveAcquisition(account.id, acquisition),
  );
  await accountStore.saveAcquisition(account.id, { utm_source: "overwrite" });
  assert.deepEqual(await accountStore.getAcquisition(account.id), acquisition);
  assert.equal(
    (await accountStore.account(account.id)).revision,
    account.revision,
  );

  assert.equal(stripeState.customers.size, 1);
  assert.match(checkout.url, /^https:\/\/checkout\.stripe\.test\//);

  // Incomplete checkout session -> subscription incomplete -> billingLicenseForAccount stays null (no premature grant!)
  const session = stripeState.sessions.get(checkout.session_id)!;
  assert.deepEqual(
    stripeState.customers.get(session.customer as string)?.metadata,
    {
      mar_account_id: account.id,
      ...acquisition,
    },
  );
  const sub = stripeState.makeSub({
    customer: session.customer as string,
    quantity: 2,
    status: "incomplete",
    metadata: { mar_account_id: account.id },
  });
  session.subscription = sub.id;

  const incompleteEvent = stripeState.signEvent(
    "customer.subscription.created",
    {
      id: sub.id,
      customer: sub.customer,
      metadata: { mar_account_id: account.id },
    },
  );
  await processStripeWebhook({
    rawBody: incompleteEvent.payload,
    signature: incompleteEvent.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(await service.billingLicenseForAccount(account.id), null);

  assert.equal(post.mock.callCount(), 0);
  const invoice = sub.latest_invoice as Stripe.Invoice;
  invoice.status = "paid";
  invoice.amount_paid = 1000;

  // Now payment succeeds and checkout completes
  sub.status = "active";
  session.payment_status = "paid";
  const completedEvent = stripeState.signEvent("checkout.session.completed", {
    id: session.id,
    customer: session.customer,
    client_reference_id: account.id,
    subscription: sub.id,
    payment_status: "paid",
    metadata: session.metadata,
  });
  await processStripeWebhook({
    rawBody: completedEvent.payload,
    signature: completedEvent.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });

  const [url, init] = post.mock.calls[0].arguments;
  assert.equal(url, "https://us.i.posthog.com/i/v0/e/");
  assert.deepEqual(JSON.parse(String(init?.body)), {
    api_key: "phc_BHtwwAqkFjpvoWoJ2KwLTeRK9W9k5SWLw8ENhUZW2web",
    event: "first_payment_received",
    distinct_id: account.id,
    properties: {
      ...acquisition,
      amount_minor: 1000,
      currency: "usd",
      seat_count: 2,
      product: "mar",
      $process_person_profile: false,
    },
  });
  const paid = stripeState.signEvent("invoice.paid", { ...invoice });
  await processStripeWebhook({
    rawBody: paid.payload,
    signature: paid.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  delete process.env.MAR_ANALYTICS_ENABLED;
  await captureServerConversion("first_payment_received", account.id);
  assert.equal(post.mock.callCount(), 1);

  const license = await service.billingLicenseForAccount(account.id);
  assert.deepEqual(license, {
    status: "paid",
    paid_through: new Date(
      (stripeState.nowSec + 30 * 86_400) * 1000,
    ).toISOString(),
    licensed_github_ids: [101, 202],
  });

  // Duplicate active subscription checkout is blocked
  await assert.rejects(
    service.createCheckoutSession(
      account,
      "https://multiagentreviewer.com",
      account.revision,
    ),
    (err: unknown) =>
      err instanceof AccountError && err.code === "subscription_exists",
  );

  // Billing Portal enforces subscription_update.enabled = false
  const portal = await service.createPortalSession(
    account,
    "https://multiagentreviewer.com",
  );
  assert.match(portal.url, /^https:\/\/billing\.stripe\.test\//);
  assert.equal(stripeState.portalConfigs.length, 1);
  assert.equal(
    stripeState.portalConfigs[0].features.subscription_update.enabled,
    false,
  );
});

test("scheduled reconciliation only converts a paid, positive invoice with currency", async (t) => {
  for (const [status, amount_paid, currency, count] of [
    ["open", 500, "usd", 0],
    ["paid", 0, "usd", 0],
    ["paid", 500, "", 0],
    ["paid", 500, "eur", 1],
  ] as const) {
    const send = t.mock.fn(async () => {});
    const { service, accountStore, profiles, stripeState } = setupHarness(send);
    await accountStore.add(
      await accountStore.ownerAccount("sync"),
      profiles.alice,
    );
    const account = await accountStore.ownerAccount("sync");
    const checkout = await service.createCheckoutSession(
      account,
      "https://multiagentreviewer.com",
      account.revision,
    );
    const customer = stripeState.sessions.get(checkout.session_id)!
      .customer as string;
    const sub = stripeState.makeSub({
      customer,
      quantity: 1,
      status: "active",
    });
    Object.assign(sub.latest_invoice!, { status, amount_paid, currency });
    const summary = await service.reconcileBillingAccounts({ maxAgeMs: 0 });
    assert.equal(summary.updated, 1);
    assert.equal(send.mock.callCount(), count);
  }
});

test("Proration quote == charge, double-click & tamper & expiry & period-rollover guards, 3DS pending_if_incomplete promotion, and schedule+pending phase void", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_quote");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_quote");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    const saved = await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
    void saved;
  });

  // Advance 10 days into 30-day cycle -> prorated charge should equal ~2/3 of $5.00 = 333 cents
  stripeState.nowSec += 10 * 86_400;
  const quoteRes = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(quoteRes.mode, "proration_quote");
  const q1 = quoteRes.quote;
  assert.equal(q1.amountDueCents, 333);

  // Tampering with github id or login rejects with 409 quote_expired and does NOT call Stripe update
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "carol",
      id: 303,
      quote_id: q1.quoteId,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError && err.code === "quote_expired",
  );
  assert.equal(stripeState.createCalls.subUpdate, 0);

  // Valid quote commit -> exact charge matches quote & grants seat
  const q2Res = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(q2Res.mode, "proration_quote");
  const commitOk = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "bob",
    id: profiles.bob.id,
    quote_id: q2Res.quote.quoteId,
    confirmed: true,
  });
  assert.equal(commitOk.status, "succeeded");
  assert.equal(
    (sub.latest_invoice as Stripe.Invoice).amount_due,
    q2Res.quote.amountDueCents,
  );
  assert.deepEqual(
    (await service.billingLicenseForAccount(account.id))?.status === "paid"
      ? (
          (await service.billingLicenseForAccount(account.id)) as {
            licensed_github_ids: number[];
          }
        ).licensed_github_ids
      : [],
    [101, 202],
  );

  // Double-click replay with stale revision rejected without charging again
  const callsBeforeDoubleClick = stripeState.createCalls.subUpdate;
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "bob",
      id: profiles.bob.id,
      quote_id: q2Res.quote.quoteId,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError && err.code === "account_changed",
  );
  assert.equal(stripeState.createCalls.subUpdate, callsBeforeDoubleClick);

  // Period rollover between quote & commit rejects with 409 quote_expired and charges $0
  account = await accountStore.ownerAccount("owner_quote");
  const q3Res = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "carol",
  });
  assert.equal(q3Res.mode, "proration_quote");
  sub.items.data[0].current_period_start = sub.items.data[0].current_period_end;
  sub.items.data[0].current_period_end += 30 * 86_400;
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "carol",
      id: profiles.carol.id,
      quote_id: q3Res.quote.quoteId,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError && err.code === "quote_expired",
  );

  // 3DS / SCA requires_action -> keeps seat pending, does NOT add to licensed_github_ids until webhook invoice.paid
  stripeState.nextUpdateBehavior = "requires_action";
  const q4Res = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "carol",
  });
  assert.equal(q4Res.mode, "proration_quote");
  const scaResult = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "carol",
    id: profiles.carol.id,
    quote_id: q4Res.quote.quoteId,
    confirmed: true,
  });
  assert.equal(scaResult.status, "requires_action");
  assert.ok(scaResult.hosted_invoice_url);
  assert.equal(scaResult.summary.paidCapacity, 2);
  assert.equal(scaResult.summary.pendingSeats.length, 1);
  // Still only [101, 202] licensed!
  const before3dsLic = await service.billingLicenseForAccount(account.id);
  assert.deepEqual(
    before3dsLic?.status === "paid" ? before3dsLic.licensed_github_ids : [],
    [101, 202],
  );

  // Now 3DS authentication completes -> Stripe clears pending_update, updates quantity=3, invoice=paid -> webhook promotes carol!
  sub.pending_update = null;
  sub.items.data[0].quantity = 3;
  const pendingInv = sub.latest_invoice as Stripe.Invoice;
  pendingInv.status = "paid";
  const paidEvent = stripeState.signEvent(
    "customer.subscription.pending_update_applied",
    {
      id: sub.id,
      customer: sub.customer,
      metadata: { mar_account_id: account.id },
    },
  );
  await processStripeWebhook({
    rawBody: paidEvent.payload,
    signature: paidEvent.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  const after3dsSummary = await service.getBillingSummary(account);
  assert.equal(after3dsSummary.paidCapacity, 3);
  assert.equal(after3dsSummary.pendingSeats.length, 0);
  assert.deepEqual(
    after3dsSummary.selectedAccounts.map((g) => g.id).sort(),
    [101, 202, 303],
  );
});

test("Remove seat preserves paidCapacity, schedules reduction, $0 reuse updates/releases schedule, 0 seats & cancel/restore renewal work cleanly", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_schedule");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_schedule");
  await accountStore.add(account, profiles.bob);
  account = await accountStore.ownerAccount("owner_schedule");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 2,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 2,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  // Remove bob -> immediately unassigns bob, keeps paidCapacity=2, creates schedule for next cycle quantity=1
  const afterRemove = await service.removeSeatAndScheduleReduction(account, {
    revision: account.revision,
    id: profiles.bob.id,
    confirmed: true,
  });
  assert.equal(afterRemove.paidCapacity, 2);
  assert.equal(afterRemove.reusableSeats, 1);
  assert.equal(afterRemove.scheduledQuantity, 1);
  assert.equal(stripeState.createCalls.scheduleCreate, 1);
  assert.equal(
    (
      (await service.billingLicenseForAccount(account.id)) as {
        licensed_github_ids: number[];
      }
    ).licensed_github_ids.length,
    1,
  );

  // $0 reuse for carol -> quotes as reuse_capacity ($0), commits at $0, releases schedule!
  account = await accountStore.ownerAccount("owner_schedule");
  const reuseQuote = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "carol",
  });
  assert.equal(reuseQuote.mode, "reuse_capacity");
  assert.equal(reuseQuote.amount_due_cents, 0);
  const subUpdatesBefore = stripeState.createCalls.subUpdate;
  const reuseCommit = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "carol",
    id: profiles.carol.id,
    confirmed: true,
  });
  assert.equal(reuseCommit.status, "succeeded");
  assert.equal(stripeState.createCalls.subUpdate, subUpdatesBefore);
  assert.equal(stripeState.createCalls.scheduleRelease, 1);
  assert.equal(reuseCommit.summary.scheduledQuantity, null);

  // Remove down to 0 seats -> schedules quantity 0, retained paidCapacity=2 through period end
  account = await accountStore.ownerAccount("owner_schedule");
  await service.removeSeatAndScheduleReduction(account, {
    revision: account.revision,
    id: profiles.alice.id,
    confirmed: true,
  });
  account = await accountStore.ownerAccount("owner_schedule");
  const zeroSeatSummary = await service.removeSeatAndScheduleReduction(
    account,
    {
      revision: account.revision,
      id: profiles.carol.id,
      confirmed: true,
    },
  );
  assert.equal(zeroSeatSummary.selectedAccounts.length, 0);
  assert.equal(zeroSeatSummary.paidCapacity, 2);
  assert.equal(zeroSeatSummary.scheduledQuantity, 0);
  const zeroLicense = await service.billingLicenseForAccount(account.id);
  assert.equal(zeroLicense?.status, "paid");

  // Cancel renewal releases schedule and sets cancel_at_period_end=true; Restore re-attaches schedule at 0 seats!
  account = await accountStore.ownerAccount("owner_schedule");
  const canceled = await service.cancelRenewal(account, {
    revision: account.revision,
    confirmed: true,
  });
  assert.equal(canceled.cancelAtPeriodEnd, true);
  assert.equal(sub.schedule, null);

  const restored = await service.restoreRenewal(account, {
    revision: account.revision,
    confirmed: true,
  });
  assert.equal(restored.cancelAtPeriodEnd, false);
  assert.equal(restored.scheduledQuantity, 0);
  assert.ok(sub.schedule);
});

test("14-day single-anchor payment_recovery -> payment_paused -> blocked seat add -> verified recovery -> reconciliation & forged/out-of-order webhooks", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_recovery");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_recovery");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const periodStart = stripeState.nowSec;
  const periodEnd = periodStart + 30 * 86_400;
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    periodStart,
    periodEnd,
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: periodStart,
        currentPeriodEnd: periodEnd,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: periodStart,
        lastReconciledAt: periodStart * 1000,
        staleReason: null,
        updatedAt: periodStart * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  // Renewal fails at periodEnd
  stripeState.nowSec = periodEnd;
  sub.status = "past_due";
  sub.items.data[0].current_period_start = periodEnd;
  sub.items.data[0].current_period_end = periodEnd + 30 * 86_400;
  const failedInvoice = stripeState.makeInvoice({
    customer: customer.id,
    subscriptionId: sub.id,
    status: "open",
    amountDue: 500,
    created: periodEnd,
    subMetadata: { mar_account_id: account.id },
  });
  sub.latest_invoice = failedInvoice;

  // Forged signature rejected before touching DB
  const forged = stripeState.signEvent(
    "invoice.payment_failed",
    failedInvoice as unknown as Record<string, unknown>,
    { secret: "whsec_wrong_secret" },
  );
  await assert.rejects(
    processStripeWebhook({
      rawBody: forged.payload,
      signature: forged.signature,
      webhookSecret: stripeState.webhookSecret,
      service,
    }),
    (err: unknown) =>
      err instanceof AccountError &&
      err.status === 400 &&
      err.code === "invalid_signature",
  );

  // Genuine first failure anchors recoveryEndsAt = periodEnd + 14 days
  const failEv1 = stripeState.signEvent(
    "invoice.payment_failed",
    failedInvoice as unknown as Record<string, unknown>,
    { created: periodEnd },
  );
  const res1 = await processStripeWebhook({
    rawBody: failEv1.payload,
    signature: failEv1.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(res1.received, true);

  // Duplicate event is a safe no-op
  const dup = await processStripeWebhook({
    rawBody: failEv1.payload,
    signature: failEv1.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(dup.duplicate, true);

  const expectedRecoveryEndIso = new Date(
    (periodEnd + 14 * 86_400) * 1000,
  ).toISOString();
  assert.deepEqual(await service.billingLicenseForAccount(account.id), {
    status: "payment_recovery",
    recovery_ends_at: expectedRecoveryEndIso,
    licensed_github_ids: [101],
  });

  // Payment retry 5 days later MUST NOT shift recovery_ends_at!
  stripeState.nowSec = periodEnd + 5 * 86_400;
  const retryInv = stripeState.makeInvoice({
    customer: customer.id,
    subscriptionId: sub.id,
    status: "open",
    amountDue: 500,
    created: stripeState.nowSec,
    subMetadata: { mar_account_id: account.id },
  });
  sub.latest_invoice = retryInv;
  const failEv2 = stripeState.signEvent(
    "invoice.payment_failed",
    retryInv as unknown as Record<string, unknown>,
    { created: stripeState.nowSec },
  );
  await processStripeWebhook({
    rawBody: failEv2.payload,
    signature: failEv2.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  const duringRetry = await service.billingLicenseForAccount(account.id);
  assert.equal(duringRetry?.status, "payment_recovery");
  assert.equal(
    duringRetry?.status === "payment_recovery"
      ? duringRetry.recovery_ends_at
      : "",
    expectedRecoveryEndIso,
  );

  // Adding paid seats during recovery is blocked
  await assert.rejects(
    service.createProrationQuote(account, {
      revision: account.revision,
      login: "bob",
    }),
    (err: unknown) =>
      err instanceof AccountError && err.code === "payment_recovery_blocked",
  );

  // Exact 14-day boundary -> payment_paused (no licensed_github_ids, no paid_through)
  stripeState.nowSec = periodEnd + 14 * 86_400;
  assert.deepEqual(await service.billingLicenseForAccount(account.id), {
    status: "payment_paused",
    recovery_ends_at: expectedRecoveryEndIso,
  });

  // Missed webhook recovery: Stripe becomes active again -> reconcileBillingAccounts repairs state!
  stripeState.nowSec = periodEnd + 16 * 86_400;
  sub.status = "active";
  retryInv.status = "paid";
  const reconcileResult = await service.reconcileBillingAccounts({
    maxAgeMs: 60_000,
  });
  assert.equal(reconcileResult.checked, 1);
  assert.equal(reconcileResult.updated, 1);
  assert.equal(reconcileResult.failures.length, 0);

  const recovered = await service.billingLicenseForAccount(account.id);
  assert.deepEqual(recovered, {
    status: "paid",
    paid_through: new Date((periodEnd + 30 * 86_400) * 1000).toISOString(),
    licensed_github_ids: [101],
  });
});

test("Crash-after-payment recovery promotes pending seat on sync, and schedule+pending_update invoice void safely rejects grant", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_crash");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_crash");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  // Case 1: Schedule phase transition voids invoice -> rejects commit and leaves seat unassigned
  stripeState.nextUpdateBehavior = "void_phase_race";
  const quoteVoid = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(quoteVoid.mode, "proration_quote");
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "bob",
      id: profiles.bob.id,
      quote_id: quoteVoid.quote.quoteId,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError && err.code === "quote_expired",
  );
  assert.equal(
    (await service.getBillingSummary(account)).pendingSeats.length,
    0,
  );
  assert.equal(
    (await service.getBillingSummary(account)).selectedAccounts.length,
    1,
  );

  // Case 2: Simulated crash after Stripe 3DS invoice paid (pending seat still in DB) -> sync promotes seat!
  stripeState.nextUpdateBehavior = "requires_action";
  const quoteCrash = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(quoteCrash.mode, "proration_quote");
  const pendingRes = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "bob",
    id: profiles.bob.id,
    quote_id: quoteCrash.quote.quoteId,
    confirmed: true,
  });
  assert.equal(pendingRes.status, "requires_action");

  // Stripe completes payment while website missed the webhook
  sub.pending_update = null;
  sub.items.data[0].quantity = 2;
  (sub.latest_invoice as Stripe.Invoice).status = "paid";

  const synced = await service.syncAccount(account);
  assert.equal(synced.paidCapacity, 2);
  assert.equal(synced.pendingSeats.length, 0);
  assert.deepEqual(synced.selectedAccounts.map((g) => g.id).sort(), [101, 202]);
});

test("Late incomplete_expired & canceled resubscription incomplete webhooks do not brick active or expired licensing", async (t) => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_late_sub");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_late_sub");

  t.mock.method(console, "error", () => {});
  const read = t.mock.method(accountStore, "getAcquisition", async () => {
    throw new Error("ddb");
  });
  // 1. First checkout creates sub_1 (incomplete)
  const cs1 = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  assert.equal(read.mock.callCount(), 1);
  read.mock.restore();
  const sess1 = stripeState.sessions.get(cs1.session_id)!;
  const sub1 = stripeState.makeSub({
    id: "sub_abandoned_1",
    customer: sess1.customer as string,
    quantity: 1,
    status: "incomplete",
    metadata: { mar_account_id: account.id },
  });
  sess1.subscription = sub1.id;

  const evSub1Created = stripeState.signEvent("customer.subscription.created", {
    id: sub1.id,
    customer: sub1.customer,
    metadata: { mar_account_id: account.id },
  });
  await processStripeWebhook({
    rawBody: evSub1Created.payload,
    signature: evSub1Created.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(await service.billingLicenseForAccount(account.id), null);

  // 2. User changes seats and starts checkout #2 -> sub_2 becomes active!
  await accountStore.add(account, profiles.bob);
  account = await accountStore.ownerAccount("owner_late_sub");
  const cs2 = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  assert.notEqual(cs2.session_id, cs1.session_id);
  assert.equal(sess1.status, "expired");

  const sess2 = stripeState.sessions.get(cs2.session_id)!;
  const sub2 = stripeState.makeSub({
    id: "sub_active_2",
    customer: sess2.customer as string,
    quantity: 2,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  sess2.subscription = sub2.id;
  sess2.payment_status = "paid";
  sess2.status = "complete";

  const evSub2Completed = stripeState.signEvent("checkout.session.completed", {
    id: sess2.id,
    customer: sess2.customer,
    client_reference_id: account.id,
    subscription: sub2.id,
    payment_status: "paid",
    metadata: sess2.metadata,
  });
  await processStripeWebhook({
    rawBody: evSub2Completed.payload,
    signature: evSub2Completed.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });

  // 3. Late webhook for abandoned sub_1 (incomplete_expired) must NOT overwrite sub_2!
  sub1.status = "incomplete_expired";
  const evSub1Expired = stripeState.signEvent("customer.subscription.updated", {
    id: sub1.id,
    customer: sub1.customer,
    metadata: { mar_account_id: account.id },
  });
  await processStripeWebhook({
    rawBody: evSub1Expired.payload,
    signature: evSub1Expired.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  const evSub1Deleted = stripeState.signEvent("customer.subscription.deleted", {
    id: sub1.id,
    customer: sub1.customer,
    metadata: { mar_account_id: account.id },
  });
  await processStripeWebhook({
    rawBody: evSub1Deleted.payload,
    signature: evSub1Deleted.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });

  const activeLic = await service.billingLicenseForAccount(account.id);
  assert.equal(activeLic?.status, "paid");
  assert.deepEqual(
    activeLic?.status === "paid" ? activeLic.licensed_github_ids : [],
    [101, 202],
  );
  assert.equal(
    (await billingStore.getBilling(account.id))?.data.stripeSubscriptionId,
    sub2.id,
  );

  await accountStore.saveAcquisition(account.id, { utm_source: "late" });
  assert.equal(await accountStore.getAcquisition(account.id), null);

  // 4. sub_2 cancels at period end -> subscription_expired (hasEverPaid: true)
  stripeState.nowSec += 31 * 86_400;
  sub2.status = "canceled";
  sub2.ended_at = stripeState.nowSec - 86_400;
  const evSub2Canceled = stripeState.signEvent(
    "customer.subscription.deleted",
    {
      id: sub2.id,
      customer: sub2.customer,
      metadata: { mar_account_id: account.id },
    },
  );
  await processStripeWebhook({
    rawBody: evSub2Canceled.payload,
    signature: evSub2Canceled.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(
    (await service.billingLicenseForAccount(account.id))?.status,
    "subscription_expired",
  );

  await accountStore.saveAcquisition(account.id, { utm_source: "late" });
  assert.equal(await accountStore.getAcquisition(account.id), null);

  // 5. Resubscription checkout creates sub_3 in "incomplete" -> must preserve subscription_expired (no 503!)
  const cs3 = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  const sess3 = stripeState.sessions.get(cs3.session_id)!;
  const sub3 = stripeState.makeSub({
    id: "sub_resub_3",
    customer: sess3.customer as string,
    quantity: 2,
    status: "incomplete",
    metadata: { mar_account_id: account.id },
  });
  sess3.subscription = sub3.id;

  const evSub3Incomplete = stripeState.signEvent(
    "customer.subscription.created",
    {
      id: sub3.id,
      customer: sub3.customer,
      metadata: { mar_account_id: account.id },
    },
  );
  await processStripeWebhook({
    rawBody: evSub3Incomplete.payload,
    signature: evSub3Incomplete.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(
    (await service.billingLicenseForAccount(account.id))?.status,
    "subscription_expired",
  );

  sub3.status = "incomplete_expired";
  const evSub3Expired = stripeState.signEvent("customer.subscription.updated", {
    id: sub3.id,
    customer: sub3.customer,
    metadata: { mar_account_id: account.id },
  });
  await processStripeWebhook({
    rawBody: evSub3Expired.payload,
    signature: evSub3Expired.signature,
    webhookSecret: stripeState.webhookSecret,
    service,
  });
  assert.equal(
    (await service.billingLicenseForAccount(account.id))?.status,
    "subscription_expired",
  );

  // 6. Once a new resubscription sub_4 becomes active, syncAccount discovers & activates it
  const sub4 = stripeState.makeSub({
    id: "sub_resub_4",
    customer: sess3.customer as string,
    quantity: 2,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  const syncedSummary = await service.syncAccount(account);
  assert.equal(syncedSummary.licenseStatus, "paid");
  assert.equal(
    (await billingStore.getBilling(account.id))?.data.stripeSubscriptionId,
    sub4.id,
  );
});

test("Open seat invoice without pending_update blocks $0 reuse_capacity bypass, and failed subscriptions.update cleans up PendingSeatRecord for retry", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_open_inv");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_open_inv");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  // 1. Failed subscriptions.update cleans up PendingSeatRecord so retry with a fresh quote succeeds
  const cardErr = Object.assign(new Error("Your card was declined."), {
    type: "StripeCardError",
    statusCode: 402,
  });
  stripeState.failOnSubscriptionUpdate = cardErr;
  const qFail = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(qFail.mode, "proration_quote");
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "bob",
      id: profiles.bob.id,
      quote_id: qFail.quote.quoteId,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError &&
      err.status === 402 &&
      err.code === "payment_failed",
  );
  assert.equal((await billingStore.listPendingSeats(account.id)).length, 0);

  // Retry immediately with a new quote
  stripeState.failOnSubscriptionUpdate = false;
  stripeState.nextUpdateBehavior = "open_invoice_no_pending_update";
  const qOpen = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(qOpen.mode, "proration_quote");

  const openRes = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "bob",
    id: profiles.bob.id,
    quote_id: qOpen.quote.quoteId,
    confirmed: true,
  });
  assert.equal(openRes.status, "requires_action");
  assert.equal(sub.pending_update, null);
  assert.equal(sub.items.data[0].quantity, 2);

  // 2. syncAccount must NOT inflate paidCapacity while invoice is still open!
  const syncedWhileOpen = await service.syncAccount(account);
  assert.equal(syncedWhileOpen.paidCapacity, 1);
  assert.equal(syncedWhileOpen.reusableSeats, 0);
  assert.deepEqual(
    syncedWhileOpen.billingLicense?.status === "paid"
      ? syncedWhileOpen.billingLicense.licensed_github_ids
      : [],
    [101],
  );

  // 3. Quoting or committing carol ($0 reuse bypass attempt) MUST reject with 409 payment_action_required
  await assert.rejects(
    service.createProrationQuote(account, {
      revision: account.revision,
      login: "carol",
    }),
    (err: unknown) =>
      err instanceof AccountError &&
      err.status === 409 &&
      err.code === "payment_action_required",
  );
  await assert.rejects(
    service.commitSeatAdd(account, {
      revision: account.revision,
      login: "carol",
      id: profiles.carol.id,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError &&
      err.status === 409 &&
      err.code === "payment_action_required",
  );

  // 4. Once bob's invoice is paid, sync promotes bob cleanly
  (sub.latest_invoice as Stripe.Invoice).status = "paid";
  const syncedPaid = await service.syncAccount(account);
  assert.equal(syncedPaid.paidCapacity, 2);
  assert.equal(syncedPaid.pendingSeats.length, 0);
  assert.deepEqual(
    syncedPaid.selectedAccounts.map((g) => g.id).sort(),
    [101, 202],
  );
});

test("removeSeatAndScheduleReduction reconciles newly paid 3DS seat before computing nextQuantity and blocks mid-3DS removal", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_remove_reconcile");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_remove_reconcile");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  stripeState.nextUpdateBehavior = "requires_action";
  const quote = await service.createProrationQuote(account, {
    revision: account.revision,
    login: "bob",
  });
  assert.equal(quote.mode, "proration_quote");
  const pendingRes = await service.commitSeatAdd(account, {
    revision: account.revision,
    login: "bob",
    id: profiles.bob.id,
    quote_id: quote.quote.quoteId,
    confirmed: true,
  });
  assert.equal(pendingRes.status, "requires_action");

  // Mid-3DS removal is blocked
  await assert.rejects(
    service.removeSeatAndScheduleReduction(account, {
      revision: account.revision,
      id: profiles.alice.id,
      confirmed: true,
    }),
    (err: unknown) =>
      err instanceof AccountError &&
      err.status === 409 &&
      err.code === "payment_action_required",
  );

  // Now 3DS invoice is paid in Stripe BEFORE webhook arrives; user immediately removes alice
  sub.pending_update = null;
  sub.items.data[0].quantity = 2;
  (sub.latest_invoice as Stripe.Invoice).status = "paid";

  const afterRemove = await service.removeSeatAndScheduleReduction(account, {
    revision: account.revision,
    id: profiles.alice.id,
    confirmed: true,
  });
  assert.equal(afterRemove.paidCapacity, 2);
  assert.equal(afterRemove.scheduledQuantity, 1);
  assert.equal(afterRemove.reusableSeats, 1);
  assert.deepEqual(
    afterRemove.selectedAccounts.map((g) => g.id),
    [202],
  );
  assert.equal(afterRemove.pendingSeats.length, 0);
});

test("commitSeatAdd rejects quote tampering on currency, priceId, subscriptionId, and subscriptionItemId", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();
  let account = await accountStore.ownerAccount("owner_quote_bind");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_quote_bind");

  const customer = await stripeState.gateway().customers.create({
    metadata: { mar_account_id: account.id },
  });
  const sub = stripeState.makeSub({
    customer: customer.id,
    quantity: 1,
    status: "active",
    metadata: { mar_account_id: account.id },
  });
  await billingStore.withBillingLock(account.id, async (lease) => {
    await billingStore.saveBilling(
      {
        accountId: account.id,
        stripeCustomerId: customer.id,
        stripeSubscriptionId: sub.id,
        stripeSubscriptionItemId: sub.items.data[0].id,
        stripeScheduleId: null,
        priceId: stripeState.priceId,
        currency: "usd",
        unitAmountCents: 500,
        subscriptionStatus: "active",
        paidCapacity: 1,
        scheduledQuantity: null,
        currentPeriodStart: sub.items.data[0].current_period_start,
        currentPeriodEnd: sub.items.data[0].current_period_end,
        cancelAtPeriodEnd: false,
        canceledAt: null,
        endedAt: null,
        hasEverPaid: true,
        recoveryStartedAt: null,
        recoveryAnchorInvoiceId: null,
        recoveryEndsAt: null,
        lastStripeEventCreated: stripeState.nowSec,
        lastReconciledAt: stripeState.nowSec * 1000,
        staleReason: null,
        updatedAt: stripeState.nowSec * 1000,
      },
      null,
      { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
    );
  });

  for (const field of [
    "currency",
    "priceId",
    "subscriptionId",
    "subscriptionItemId",
  ] as const) {
    const qRes = await service.createProrationQuote(account, {
      revision: account.revision,
      login: "bob",
    });
    assert.equal(qRes.mode, "proration_quote");
    const storedQ = await billingStore.getQuote(account.id, qRes.quote.quoteId);
    assert.ok(storedQ);
    await billingStore.saveQuote(
      {
        ...storedQ.data,
        [field]: `${storedQ.data[field]}_tampered`,
      },
      storedQ,
    );
    await assert.rejects(
      service.commitSeatAdd(account, {
        revision: account.revision,
        login: "bob",
        id: profiles.bob.id,
        quote_id: qRes.quote.quoteId,
        confirmed: true,
      }),
      (err: unknown) =>
        err instanceof AccountError && err.code === "quote_expired",
    );
  }
  assert.equal(stripeState.createCalls.subUpdate, 0);
});

test("Concurrent double-click Checkout reuses matching open session and expires stale session on seat change", async () => {
  const { accountStore, service, stripeState, profiles } = setupHarness();
  let account = await accountStore.ownerAccount("owner_checkout_dedupe");
  await accountStore.add(account, profiles.alice);
  account = await accountStore.ownerAccount("owner_checkout_dedupe");

  const first = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  const second = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  assert.equal(second.session_id, first.session_id);
  assert.equal(second.url, first.url);
  assert.equal(stripeState.createCalls.checkout, 1);
  assert.equal(stripeState.createCalls.checkoutExpire, 0);

  // Adding a second seat expires the prior open session and creates a new 2-seat session
  await accountStore.add(account, profiles.bob);
  account = await accountStore.ownerAccount("owner_checkout_dedupe");
  const third = await service.createCheckoutSession(
    account,
    "https://multiagentreviewer.com",
    account.revision,
  );
  assert.notEqual(third.session_id, first.session_id);
  assert.equal(stripeState.createCalls.checkout, 2);
  assert.equal(stripeState.createCalls.checkoutExpire, 1);
  assert.equal(stripeState.sessions.get(first.session_id)?.status, "expired");
});

test("reconcileBillingAccounts paginates across >100 active accounts via ExclusiveStartKey", async () => {
  const { accountStore, billingStore, service, stripeState, profiles } =
    setupHarness();

  const totalAccounts = 105;
  for (let i = 0; i < totalAccounts; i++) {
    const owner = `owner_page_${i.toString().padStart(3, "0")}`;
    const account = await accountStore.ownerAccount(owner);
    await accountStore.add(account, profiles.alice);
    const customer = await stripeState.gateway().customers.create({
      metadata: { mar_account_id: account.id },
    });
    const sub = stripeState.makeSub({
      customer: customer.id,
      quantity: 1,
      status: "active",
      metadata: { mar_account_id: account.id },
    });
    await billingStore.withBillingLock(account.id, async (lease) => {
      await billingStore.saveBilling(
        {
          accountId: account.id,
          stripeCustomerId: customer.id,
          stripeSubscriptionId: sub.id,
          stripeSubscriptionItemId: sub.items.data[0].id,
          stripeScheduleId: null,
          priceId: stripeState.priceId,
          currency: "usd",
          unitAmountCents: 500,
          subscriptionStatus: "active",
          paidCapacity: 1,
          scheduledQuantity: null,
          currentPeriodStart: sub.items.data[0].current_period_start,
          currentPeriodEnd: sub.items.data[0].current_period_end,
          cancelAtPeriodEnd: false,
          canceledAt: null,
          endedAt: null,
          hasEverPaid: true,
          recoveryStartedAt: null,
          recoveryAnchorInvoiceId: null,
          recoveryEndsAt: null,
          lastStripeEventCreated: stripeState.nowSec,
          lastReconciledAt: (stripeState.nowSec - 3_600) * 1000,
          staleReason: null,
          updatedAt: (stripeState.nowSec - 3_600) * 1000,
        },
        null,
        { lease, ensureCustomerIndex: true, ensureSubscriptionIndex: true },
      );
    });
  }

  const summary = await service.reconcileBillingAccounts({
    maxAgeMs: 60_000,
  });
  assert.equal(summary.checked, totalAccounts);
  assert.equal(summary.updated, totalAccounts);
  assert.equal(summary.failures.length, 0);
});
