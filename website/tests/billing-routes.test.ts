import { bundleModule } from "./bundle-fixture.ts";
import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { createElement, isValidElement, type ReactElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import Stripe from "stripe";
import {
  STRIPE_API_VERSION,
  type BillingSummary,
} from "../lib/stripe-types.ts";

function billingSummary(
  overrides: Partial<BillingSummary> = {},
): BillingSummary {
  return {
    accountId: "11111111-1111-4111-8111-111111111111",
    accountRevision: 2,
    licenseStatus: "trial_active",
    billingLicense: null,
    trial: {
      status: "trial_active",
      trial_started_at: "2026-10-01T00:00:00.000Z",
      trial_ends_at: "2026-10-15T00:00:00.000Z",
    },
    selectedAccounts: [{ id: 101, login: "alice", name: "Alice", email: null }],
    paidCapacity: 0,
    reusableSeats: 0,
    scheduledQuantity: null,
    cancelAtPeriodEnd: false,
    currentPeriodStart: null,
    currentPeriodEnd: null,
    recoveryEndsAt: null,
    currency: "usd",
    unitAmountCents: 500,
    pendingSeats: [],
    staleReason: null,
    ...overrides,
  };
}

async function bundleBillingRoute(
  entry: string,
  options: {
    owner?: string | null;
    authReady?: boolean;
    webhookSecret?: string;
  },
) {
  const authReady = options.authReady ?? options.owner !== undefined;
  const owner = options.owner;

  return bundleModule(entry, [
    [
      /^@clerk\/nextjs\/server$/,
      owner === undefined
        ? 'throw new Error("Clerk SDK loaded before auth was ready")'
        : `export async function auth() { return { userId: ${JSON.stringify(owner ?? null)} }; }`,
    ],
    [
      /^next\/headers$/,
      `export async function headers() { return new Headers(${JSON.stringify(
        authReady ? { "x-mar-authentication": "ready" } : {},
      )}); }`,
    ],
    [
      /\/account-store$/,
      `export function accountStore() {
          if (${owner === undefined}) throw new Error("Storage touched when unready");
          return {
            async ownerAccount(u) {
              return { id: "11111111-1111-4111-8111-111111111111", owner: u, revision: 3, createdAt: "2026-10-01T00:00:00.000Z" };
            }
          };
        }`,
    ],
    [
      /\/stripe-aws$/,
      `import Stripe from "stripe";
        import { AccountError } from "./lib/account.ts";
        const stripe = new Stripe("sk_test_route", { apiVersion: ${JSON.stringify(STRIPE_API_VERSION)} });
        export async function stripeBillingService() {
          return {
            async getBillingSummary(account) {
              return {
                ...${JSON.stringify(billingSummary({ selectedAccounts: [] }))},
                accountId: account.id,
                accountRevision: account.revision,
              };
            },
            async createCheckoutSession() {
              return { url: "https://checkout.stripe.test/session_1", session_id: "cs_1", operation_id: "op_1" };
            },
          };
        }
        export async function processStripeWebhookRequest(rawBody, signature) {
          try {
            const event = stripe.webhooks.constructEvent(rawBody, signature, ${JSON.stringify(options.webhookSecret ?? "whsec_route_test")});
            return { received: true, event_id: event.id };
          } catch {
            throw new AccountError(400, "invalid_signature", "Invalid Stripe webhook signature.");
          }
        }`,
    ],
  ]);
}

test("Account billing route enforces 404/405 before auth, 503 unready Clerk, 401 signed-out, 403 CSRF, and input validation", async (t) => {
  t.mock.method(console, "error", () => {});

  // 1. Unready Clerk still enforces 404/405 BEFORE touching Clerk, and 503 on valid paths
  const unready = await bundleBillingRoute(
    "app/api/account/billing/[[...action]]/route.ts",
    { owner: undefined, authReady: false },
  );

  const notFound = await unready.GET(
    new Request("https://multiagentreviewer.com/api/account/billing/unknown"),
  );
  assert.equal(notFound.status, 404);
  const notFoundBody = await notFound.json();
  assert.equal(notFoundBody.error, "not_found");
  assert.ok(notFoundBody.request_id);

  const wrongMethod = await unready.GET(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout"),
  );
  assert.equal(wrongMethod.status, 405);
  assert.equal((await wrongMethod.json()).error, "method_not_allowed");

  const unreadyRes = await unready.GET(
    new Request("https://multiagentreviewer.com/api/account/billing"),
  );
  assert.equal(unreadyRes.status, 503);
  assert.equal(unreadyRes.headers.get("retry-after"), "5");
  assert.equal((await unreadyRes.json()).error, "licensing_unavailable");
  assert.equal(unreadyRes.headers.get("cache-control"), "private, no-store");

  // 2. Signed-out returns 401 sign_in_required with request_id
  const signedOut = await bundleBillingRoute(
    "app/api/account/billing/[[...action]]/route.ts",
    { owner: null, authReady: true },
  );
  const res401 = await signedOut.GET(
    new Request("https://multiagentreviewer.com/api/account/billing"),
  );
  assert.equal(res401.status, 401);
  const body401 = await res401.json();
  assert.equal(body401.error, "sign_in_required");
  assert.equal(typeof body401.request_id, "string");
  assert.ok(body401.request_id.length > 0);

  // 3. Signed-in enforces CSRF origin, content-type, and strict JSON allowlisting
  const signedIn = await bundleBillingRoute(
    "app/api/account/billing/[[...action]]/route.ts",
    { owner: "user_1", authReady: true },
  );

  const okGet = await signedIn.GET(
    new Request("https://multiagentreviewer.com/api/account/billing"),
  );
  assert.equal(okGet.status, 200);
  assert.equal(okGet.headers.get("cache-control"), "private, no-store");

  const crossOrigin = await signedIn.POST(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout", {
      method: "POST",
      headers: {
        origin: "https://evil.example",
        "content-type": "application/json",
      },
      body: JSON.stringify({ revision: 3 }),
    }),
  );
  assert.equal(crossOrigin.status, 403);
  assert.equal((await crossOrigin.json()).error, "origin");

  const badType = await signedIn.POST(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout", {
      method: "POST",
      headers: {
        origin: "https://multiagentreviewer.com",
        "content-type": "text/plain",
      },
      body: "{}",
    }),
  );
  assert.equal(badType.status, 415);

  const unknownField = await signedIn.POST(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout", {
      method: "POST",
      headers: {
        origin: "https://multiagentreviewer.com",
        "content-type": "application/json",
      },
      body: JSON.stringify({ revision: 3, price_override: 0 }),
    }),
  );
  assert.equal(unknownField.status, 400);
  assert.equal((await unknownField.json()).error, "invalid_request");

  const okCheckout = await signedIn.POST(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout", {
      method: "POST",
      headers: {
        origin: "https://multiagentreviewer.com",
        "content-type": "application/json",
      },
      body: JSON.stringify({ revision: 3 }),
    }),
  );
  assert.equal(okCheckout.status, 200);
  assert.equal(
    (await okCheckout.json()).url,
    "https://checkout.stripe.test/session_1",
  );

  const unconfirmed = await signedIn.POST(
    new Request(
      "https://multiagentreviewer.com/api/account/billing/seats/add",
      {
        method: "POST",
        headers: {
          origin: "https://multiagentreviewer.com",
          "content-type": "application/json",
        },
        body: JSON.stringify({
          revision: 0,
          login: "alice",
          id: 101,
          confirmed: false,
        }),
      },
    ),
  );
  assert.equal(unconfirmed.status, 400);
  assert.equal((await unconfirmed.json()).error, "confirmation_required");
});

test("Webhook route verifies raw-body Stripe signature without Clerk, rejects forged/oversized/non-POST requests", async (t) => {
  const secret = "whsec_route_secret_123";
  const webhook = await bundleBillingRoute("app/api/billing/webhook/route.ts", {
    owner: undefined,
    authReady: false,
    webhookSecret: secret,
  });

  for (const method of ["GET", "PUT", "PATCH", "DELETE"] as const) {
    const res405 = await webhook[method](
      new Request("https://multiagentreviewer.com/api/billing/webhook", {
        method,
      }),
    );
    assert.equal(res405.status, 405);
    const body405 = await res405.json();
    assert.equal(body405.error, "method_not_allowed");
    assert.equal(typeof body405.request_id, "string");
    assert.ok(body405.request_id.length > 0);
  }

  const missingSig = await webhook.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      body: "{}",
    }),
  );
  assert.equal(missingSig.status, 400);
  assert.equal((await missingSig.json()).error, "invalid_signature");

  const forged = await webhook.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      headers: { "stripe-signature": "t=123,v1=deadbeef" },
      body: JSON.stringify({ id: "evt_forged" }),
    }),
  );
  assert.equal(forged.status, 400);
  assert.equal((await forged.json()).error, "invalid_signature");

  const oversized = await webhook.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      headers: { "stripe-signature": "t=123,v1=abc" },
      body: "x".repeat(262_145),
    }),
  );
  assert.equal(oversized.status, 413);
  assert.equal((await oversized.json()).error, "request_too_large");

  const stripe = new Stripe("sk_test_route", {
    apiVersion: STRIPE_API_VERSION,
  });
  const payload = JSON.stringify({
    id: "evt_valid_1",
    object: "event",
    type: "invoice.paid",
    data: { object: {} },
  });
  const sig = stripe.webhooks.generateTestHeaderString({
    payload,
    secret,
  });
  const ok = await webhook.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      headers: { "stripe-signature": sig },
      body: payload,
    }),
  );
  assert.equal(ok.status, 200);
  assert.equal(ok.headers.get("cache-control"), "private, no-store");
  assert.deepEqual(await ok.json(), {
    received: true,
    event_id: "evt_valid_1",
  });
});

test("BillingSection SSR renders cleanly across trial, paid, scheduled reduction, 3DS pending, recovery, paused, expired, and stale states", async () => {
  const BillingSectionMod = await bundleModule("components/BillingSection.tsx");
  const BillingSection = BillingSectionMod.default;
  const { reconcilePendingActionUrl } = BillingSectionMod;

  const base = billingSummary();

  const trialHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: base.accountRevision,
      selectedAccounts: base.selectedAccounts,
      trial: base.trial,
      initialBilling: base,
    }),
  );
  assert.match(trialHtml, /Subscribe · \$5\.00 \/ month/);
  assert.match(trialHtml, /Trial active/);
  assert.match(trialHtml, /Trials never charge automatically\./);
  assert.doesNotMatch(trialHtml, /Trial ends/);

  for (const selectedAccounts of [[], base.selectedAccounts]) {
    const html = renderToStaticMarkup(
      createElement(BillingSection, {
        initialBilling: {
          ...base,
          licenseStatus: "trial_expired",
          selectedAccounts,
        },
      }),
    );
    assert.match(html, /notice danger" role="alert"/);
    assert.match(html, /pill danger">Trial expired/);
    assert.equal(
      html.match(/Subscribe ·/g)?.length ?? 0,
      selectedAccounts.length ? 1 : 0,
    );
    assert.match(
      html,
      selectedAccounts.length
        ? /Subscribe · \$5/
        : /href="#accounts">Select accounts to subscribe/,
    );
  }

  const unparseableTrialHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: base.accountRevision,
      selectedAccounts: base.selectedAccounts,
      trial: {
        status: "trial_active",
        trial_started_at: "2026-10-01T00:00:00.000Z",
        trial_ends_at: "garbage",
      },
      initialBilling: {
        ...base,
        trial: {
          status: "trial_active",
          trial_started_at: "2026-10-01T00:00:00.000Z",
          trial_ends_at: "garbage",
        },
      },
    }),
  );
  assert.doesNotMatch(unparseableTrialHtml, /Trial ends —/);

  const paidReducedPendingHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: 4,
      selectedAccounts: base.selectedAccounts,
      trial: base.trial,
      initialBilling: {
        ...base,
        licenseStatus: "paid",
        paidCapacity: 2,
        reusableSeats: 1,
        scheduledQuantity: 1,
        currentPeriodEnd: "2026-11-01T00:00:00.000Z",
        billingLicense: {
          status: "paid",
          paid_through: "2026-11-01T00:00:00.000Z",
          licensed_github_ids: [101],
        },
        pendingSeats: [
          {
            githubAccount: { id: 202, login: "bob", name: "Bob", email: null },
            status: "requires_action",
            hostedInvoiceUrl: "https://invoice.stripe.test/inv_3ds",
            stripeInvoiceId: "in_3ds",
          },
        ],
        staleReason: "stripe_reconciliation_failed",
      },
    }),
  );
  assert.match(paidReducedPendingHtml, /Next renewal reduced to 1 seat</);
  assert.match(paidReducedPendingHtml, /Reusable paid seats \(\$0\)/);
  assert.match(paidReducedPendingHtml, /Complete payment authentication/);
  assert.match(
    paidReducedPendingHtml,
    /Billing synchronization needs attention/,
  );

  const recoveryHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: 4,
      selectedAccounts: base.selectedAccounts,
      trial: base.trial,
      initialBilling: {
        ...base,
        licenseStatus: "payment_recovery",
        paidCapacity: 1,
        recoveryEndsAt: "2026-11-15T00:00:00.000Z",
      },
    }),
  );
  assert.match(recoveryHtml, /Payment recovery active/);
  assert.match(recoveryHtml, /Update payment method/);

  const pausedHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: 4,
      selectedAccounts: base.selectedAccounts,
      trial: base.trial,
      initialBilling: {
        ...base,
        licenseStatus: "payment_paused",
        recoveryEndsAt: "2026-11-15T00:00:00.000Z",
      },
    }),
  );
  assert.match(
    pausedHtml,
    /Commercial reviews paused after 14-day recovery window/,
  );
  assert.match(pausedHtml, /Resume/);

  const expiredHtml = renderToStaticMarkup(
    createElement(BillingSection, {
      accountId: base.accountId,
      accountRevision: 4,
      selectedAccounts: base.selectedAccounts,
      trial: base.trial,
      initialBilling: {
        ...base,
        licenseStatus: "subscription_expired",
        currentPeriodEnd: "2026-11-01T00:00:00.000Z",
      },
    }),
  );
  assert.match(expiredHtml, /Subscription expired/);
  assert.match(expiredHtml, /Resubscribe/);

  // Pending action URL is retained while pendingSeats contains pending/requires_action,
  // and cleared as soon as a refreshed summary has no pending seats.
  assert.equal(
    reconcilePendingActionUrl("https://invoice.stripe.test/inv_3ds", {
      ...base,
      pendingSeats: [
        {
          githubAccount: { id: 202, login: "bob", name: "Bob", email: null },
          status: "requires_action",
          hostedInvoiceUrl: "https://invoice.stripe.test/inv_3ds",
          stripeInvoiceId: "in_3ds",
        },
      ],
    }),
    "https://invoice.stripe.test/inv_3ds",
  );
  assert.equal(
    reconcilePendingActionUrl("https://invoice.stripe.test/inv_3ds", {
      ...base,
      pendingSeats: [],
    }),
    null,
  );
});

async function componentHarness(
  component: "BillingSection" | "AccountWorkspace" | "AccountDialog",
) {
  return bundleModule(
    {
      contents: `export { default } from "./components/${component}.tsx";
                 export { beginRender, runEffects } from "react";`,
    },
    [
      [
        /^@clerk\/nextjs$/,
        `export function SignOutButton({ children }) { return children; }`,
      ],
      [
        /^react$/,
        `
          const states = [];
          let cursor, effectQueue, ref;
          export function beginRender(override) {
            cursor = 0;
            effectQueue = [];
            ref = override;
          }
          export function runEffects() { for (const fn of effectQueue) fn(); }
          export function useState(init) {
            const idx = cursor++;
            if (!(idx in states)) {
              states[idx] = typeof init === "function" ? init() : init;
            }
            const setState = (val) => {
              states[idx] = typeof val === "function" ? val(states[idx]) : val;
            };
            return [states[idx], setState];
          }
          export function useCallback(fn) { return fn; }
          export function useEffect(fn) { effectQueue.push(fn); }
          export const useLayoutEffect = useEffect;
          export function useRef(init) { return ref ?? { current: init }; }
        `,
      ],
    ],
  );
}

type TestElement = ReactElement<Record<string, unknown>>;

function collectElements(
  node: unknown,
  predicate: (el: TestElement) => boolean,
  out: TestElement[] = [],
) {
  if (Array.isArray(node)) {
    for (const child of node) collectElements(child, predicate, out);
  } else if (isValidElement<Record<string, unknown>>(node)) {
    if (predicate(node)) out.push(node);
    collectElements(node.props.children, predicate, out);
  }
  return out;
}

test("BillingSection clears pendingActionUrl banner after 3DS invoice is paid and user clicks Refresh billing status", async (t) => {
  const { default: BillingSection, beginRender } =
    await componentHarness("BillingSection");
  const baseSummary = billingSummary({
    licenseStatus: "paid",
    billingLicense: {
      status: "paid",
      paid_through: "2026-11-01T00:00:00.000Z",
      licensed_github_ids: [101],
    },
    trial: { status: "trial_not_started" },
    paidCapacity: 1,
    currentPeriodStart: "2026-10-01T00:00:00.000Z",
    currentPeriodEnd: "2026-11-01T00:00:00.000Z",
  });

  function hasText(node: unknown, text: string): boolean {
    if (typeof node === "string") return node.includes(text);
    if (!node || typeof node !== "object") return false;
    if (Array.isArray(node)) return node.some((n) => hasText(n, text));
    const el = node as { props?: { children?: unknown } };
    return el.props?.children ? hasText(el.props.children, text) : false;
  }

  const originalFetch = globalThis.fetch;
  let fetchStep = 0;
  globalThis.fetch = (async (url: string | URL | Request) => {
    const path = String(url);
    if (path.endsWith("/quote")) {
      return Response.json({
        mode: "proration_quote",
        quote: {
          quoteId: "q_3ds",
          accountId: baseSummary.accountId,
          accountRevision: 2,
          githubId: 202,
          githubLogin: "bob",
          githubName: "Bob",
          githubEmail: null,
          subscriptionId: "sub_1",
          subscriptionItemId: "si_1",
          priceId: "price_1",
          quantity: 2,
          periodStart: 1_760_000_000,
          periodEnd: 1_762_592_000,
          currency: "usd",
          prorationDate: 1_760_100_000,
          amountDueCents: 350,
          subtotalCents: 350,
          taxCents: 0,
          status: "open",
          createdAtMs: 1_760_100_000_000,
          expiresAtMs: 1_760_100_300_000,
        },
      });
    }
    if (path.endsWith("/seats/add")) {
      fetchStep = 1;
      return Response.json(
        {
          status: "requires_action",
          invoice_id: "in_3ds",
          hosted_invoice_url: "https://invoice.stripe.test/inv_3ds",
          client_secret: null,
          summary: {
            ...baseSummary,
            // Even if summary.pendingSeats omits the pending item or includes it,
            // pendingActionUrl is set by confirmSeatAdd and must clear on next sync.
            pendingSeats: [],
          },
        },
        { status: 202 },
      );
    }
    if (path.endsWith("/sync")) {
      fetchStep = 2;
      return Response.json({
        ...baseSummary,
        accountRevision: 3,
        paidCapacity: 2,
        selectedAccounts: [
          ...baseSummary.selectedAccounts,
          { id: 202, login: "bob", name: "Bob", email: null },
        ],
        pendingSeats: [],
      });
    }
    throw new Error(`Unexpected fetch ${path}`);
  }) as typeof fetch;
  t.after(() => {
    globalThis.fetch = originalFetch;
  });

  const renderTree = () => {
    beginRender();
    return BillingSection({
      accountId: baseSummary.accountId,
      accountRevision: baseSummary.accountRevision,
      selectedAccounts: baseSummary.selectedAccounts,
      trial: baseSummary.trial,
      initialBilling: baseSummary,
    });
  };

  // 1. Open "+ Add licensed seat" dialog -> request quote -> confirmSeatAdd (requires_action)
  let tree = renderTree();
  const addSeatBtn = collectElements(
    tree,
    (el) =>
      el.type === "button" && hasText(el.props.children, "+ Add licensed seat"),
  )[0];
  assert.ok(addSeatBtn);
  (addSeatBtn.props.onClick as () => void)();

  tree = renderTree();
  const lookup = collectElements(
    tree,
    (el) => el.props.id === "billing-github-login",
  )[0];
  assert.ok(lookup);
  await (lookup.props.onLookup as (login: string) => Promise<void>)("bob");

  tree = renderTree();
  const confirmBtn = collectElements(
    tree,
    (el) => el.type === "button" && hasText(el.props.children, "Confirm & pay"),
  )[0];
  assert.ok(confirmBtn);
  (confirmBtn.props.onClick as () => void)();
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.equal(fetchStep, 1);

  // Banner must appear with pendingActionUrl
  tree = renderTree();
  assert.equal(
    hasText(tree, "Additional payment authentication required"),
    true,
  );
  const refreshBtn = collectElements(
    tree,
    (el) =>
      el.type === "button" &&
      hasText(el.props.children, "Refresh billing status"),
  )[0];
  assert.ok(refreshBtn);

  // 2. Click "Refresh billing status" -> sync returns pendingSeats: [] -> banner must clear!
  (refreshBtn.props.onClick as () => void)();
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.equal(fetchStep, 2);
  tree = renderTree();
  assert.equal(
    hasText(tree, "Additional payment authentication required"),
    false,
  );
});

test("AccountDialog synchronizes the native dialog only when needed", async () => {
  const {
    default: AccountDialog,
    beginRender,
    runEffects,
  } = await componentHarness("AccountDialog");
  for (const [open, nativeOpen, isConnected, expected] of [
    [true, true, true, []],
    [false, false, true, []],
    [true, false, true, ["show"]],
    [false, true, true, ["close"]],
    [true, false, false, []],
  ] as const) {
    const calls: string[] = [];
    const current = {
      open: nativeOpen,
      isConnected,
      showModal: () => calls.push("show"),
      close: () => calls.push("close"),
    };
    beginRender({ current });
    AccountDialog({ open, onDismiss: () => calls.push("dismiss") });
    runEffects();
    assert.deepEqual(calls, expected);
  }
});

function stubWindow(t: TestContext, hash: string) {
  const originalWindow = (globalThis as { window?: unknown }).window;
  (globalThis as { window: unknown }).window = {
    location: { hash, search: "" },
    addEventListener() {},
    removeEventListener() {},
  };
  t.after(() => {
    if (originalWindow === undefined) {
      delete (globalThis as { window?: unknown }).window;
    } else {
      (globalThis as { window: unknown }).window = originalWindow;
    }
  });
}

test("AccountWorkspace mounts BillingSection in the billing view", async (t) => {
  const {
    default: AccountWorkspace,
    beginRender,
    runEffects,
  } = await componentHarness("AccountWorkspace");
  stubWindow(t, "#billing");

  const initial = {
    workspace: {
      account: {
        id: "11111111-1111-4111-8111-111111111111",
        owner: "user_1",
        revision: 1,
        createdAt: "2026-10-01T00:00:00Z",
      },
      github: [{ id: 101, login: "alice", name: "Alice", email: null }],
    },
    trial: { status: "trial_expired" as const },
    installations: [],
  };

  beginRender();
  // First pass sets view="billing" via navigate() effect; second render mounts BillingSection.
  const props = { name: "Tester", email: "tester@example.com", initial };
  AccountWorkspace(props);
  runEffects();

  beginRender();
  const rendered = AccountWorkspace(props);

  const billingEl = collectElements(
    rendered,
    (el) => typeof el.type === "function" && el.type.name === "BillingSection",
  )[0];
  assert.ok(billingEl, "BillingSection must be mounted in #billing view");
  assert.equal(billingEl.props.accountId, initial.workspace.account.id);
  assert.equal(billingEl.props.accountRevision, 1);
  assert.equal(billingEl.props.initialBilling, undefined);
  assert.equal(typeof billingEl.props.onWorkspaceChanged, "function");
  assert.equal(typeof billingEl.props.onBillingChanged, "function");

  const billingHtml = renderToStaticMarkup(billingEl);
  assert.match(billingHtml, /Subscription details/);
  assert.match(billingHtml, /notice danger" role="alert"/);
  assert.match(billingHtml, /Subscribe · \$5\.00/);
  assert.doesNotMatch(billingHtml, /Subscription estimate/);
});

for (const [count, seats, accounts] of [
  [0, "0 paid seats", "0 selected GitHub accounts"],
  [1, "1 paid seat", "1 selected GitHub account"],
  [2, "2 paid seats", "2 selected GitHub accounts"],
] as const) {
  test(`Account and Billing pages word a count of ${count} correctly`, async (t) => {
    const github = [101, 102].slice(0, count).map((id) => ({
      id,
      login: `user${id}`,
      name: null,
      email: null,
    }));
    stubWindow(t, "#accounts");
    for (const licenseStatus of ["paid", "trial_active"] as const) {
      const summary = billingSummary({
        licenseStatus,
        paidCapacity: count,
        selectedAccounts: github,
      });
      const copy = licenseStatus === "paid" ? seats : accounts;

      const { default: BillingSection } = await bundleModule(
        "components/BillingSection.tsx",
      );
      const billingHtml = renderToStaticMarkup(
        createElement(BillingSection, { initialBilling: summary }),
      );
      assert.ok(billingHtml.includes(`>${copy} × $5.00.`), billingHtml);

      t.mock.method(globalThis, "fetch", async () => Response.json(summary));
      const {
        default: AccountWorkspace,
        beginRender,
        runEffects,
      } = await componentHarness("AccountWorkspace");
      const render = () => {
        beginRender();
        return AccountWorkspace({
          name: "Tester",
          email: null,
          initial: {
            workspace: {
              account: { id: summary.accountId, revision: 2 },
              github,
            },
            trial: { status: "trial_active" },
            installations: [],
          },
        });
      };
      // The first pass selects the view; the second loads its billing summary.
      for (let pass = 0; pass < 2; pass++) {
        render();
        runEffects();
        await new Promise((resolve) => setTimeout(resolve));
      }
      const [panel] = collectElements(
        render(),
        (el) => el.props.className === "panel-description",
      );
      assert.ok(
        String(panel.props.children).startsWith(
          `${copy.replace("selected ", "")} × $5.`,
        ),
      );
    }
  });
}
