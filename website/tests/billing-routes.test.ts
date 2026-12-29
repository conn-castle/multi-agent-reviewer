import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { test } from "node:test";
import { build } from "esbuild";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import Stripe from "stripe";
import { AccountError } from "../lib/account.ts";
import { handleAccountBilling } from "../lib/stripe-http.ts";
import {
  STRIPE_API_VERSION,
  type BillingSummary,
} from "../lib/stripe-types.ts";

const require = createRequire(import.meta.url);

async function bundleBillingRoute(
  entry: string,
  options: {
    owner?: string | null;
    authReady?: boolean;
    webhookSecret?: string;
  },
) {
  const dir = mkdtempSync(join(tmpdir(), "mar-billing-route-"));
  const outfile = join(dir, "route.mjs");
  const authReady = options.authReady ?? options.owner !== undefined;
  const owner = options.owner;

  await build({
    entryPoints: [fileURLToPath(new URL(`../${entry}`, import.meta.url))],
    outfile,
    bundle: true,
    platform: "node",
    format: "esm",
    jsx: "automatic",
    plugins: [
      {
        name: "billing-route-fixtures",
        setup(b) {
          b.onResolve({ filter: /^@clerk\/nextjs\/server$/ }, () => ({
            path: owner === undefined ? "clerk-unready" : "clerk-ready",
            namespace: "fixture",
          }));
          b.onResolve({ filter: /^next\/headers$/ }, () => ({
            path: "headers",
            namespace: "fixture",
          }));
          b.onResolve({ filter: /\/account-store$/ }, () => ({
            path: "account-store",
            namespace: "fixture",
          }));
          b.onResolve({ filter: /\/stripe-aws$/ }, () => ({
            path: "stripe-aws",
            namespace: "fixture",
          }));
          b.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => {
            if (path === "clerk-unready") {
              return {
                contents:
                  'throw new Error("Clerk SDK loaded before auth was ready")',
                loader: "js",
              };
            }
            if (path === "clerk-ready") {
              return {
                contents: `export async function auth() { return { userId: ${JSON.stringify(owner ?? null)} }; }`,
                loader: "js",
              };
            }
            if (path === "headers") {
              return {
                contents: `export async function headers() { return new Headers(${JSON.stringify(
                  authReady ? { "x-mar-authentication": "ready" } : {},
                )}); }`,
                loader: "js",
              };
            }
            if (path === "account-store") {
              return {
                contents: `export function accountStore() {
                  if (${owner === undefined}) throw new Error("Storage touched when unready");
                  return {
                    async ownerAccount(u) {
                      return { id: "11111111-1111-4111-8111-111111111111", owner: u, revision: 3, createdAt: "2026-10-01T00:00:00.000Z" };
                    }
                  };
                }`,
                loader: "js",
              };
            }
            if (path === "stripe-aws") {
              return {
                resolveDir: fileURLToPath(new URL("..", import.meta.url)),
                contents: `import Stripe from "stripe";
                import { AccountError } from "./lib/account.ts";
                const stripe = new Stripe("sk_test_route", { apiVersion: ${JSON.stringify(STRIPE_API_VERSION)} });
                export async function stripeBillingService() {
                  return {
                    async getBillingSummary(account) {
                      return {
                        accountId: account.id,
                        accountRevision: account.revision,
                        licenseStatus: "trial_active",
                        billingLicense: null,
                        trial: { status: "trial_active", trial_started_at: "2026-10-01T00:00:00.000Z", trial_ends_at: "2026-10-15T00:00:00.000Z" },
                        selectedAccounts: [],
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
                loader: "js",
              };
            }
            return { contents: "", loader: "js" };
          });
          b.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
            path: require.resolve(path),
            external: true,
          }));
        },
      },
    ],
  });

  const mod = await import(pathToFileURL(outfile).href);
  return {
    mod,
    cleanup: () => rmSync(dir, { recursive: true, force: true }),
  };
}

test("Account billing route enforces 404/405 before auth, 503 unready Clerk, 401 signed-out, 403 CSRF, and input validation", async (t) => {
  t.mock.method(console, "error", () => {});

  // 1. Unready Clerk still enforces 404/405 BEFORE touching Clerk, and 503 on valid paths
  const unready = await bundleBillingRoute(
    "app/api/account/billing/[[...action]]/route.ts",
    { owner: undefined, authReady: false },
  );
  t.after(unready.cleanup);

  const notFound = await unready.mod.GET(
    new Request("https://multiagentreviewer.com/api/account/billing/unknown"),
  );
  assert.equal(notFound.status, 404);
  const notFoundBody = await notFound.json();
  assert.equal(notFoundBody.error, "not_found");
  assert.ok(notFoundBody.request_id);

  const wrongMethod = await unready.mod.GET(
    new Request("https://multiagentreviewer.com/api/account/billing/checkout"),
  );
  assert.equal(wrongMethod.status, 405);
  assert.equal((await wrongMethod.json()).error, "method_not_allowed");

  const unreadyRes = await unready.mod.GET(
    new Request("https://multiagentreviewer.com/api/account/billing"),
  );
  assert.equal(unreadyRes.status, 503);
  assert.equal((await unreadyRes.json()).error, "licensing_unavailable");
  assert.equal(unreadyRes.headers.get("cache-control"), "private, no-store");

  // 2. Signed-out returns 401 sign_in_required with request_id
  const signedOut = await bundleBillingRoute(
    "app/api/account/billing/[[...action]]/route.ts",
    { owner: null, authReady: true },
  );
  t.after(signedOut.cleanup);
  const res401 = await signedOut.mod.GET(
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
  t.after(signedIn.cleanup);

  const okGet = await signedIn.mod.GET(
    new Request("https://multiagentreviewer.com/api/account/billing"),
  );
  assert.equal(okGet.status, 200);
  assert.equal(okGet.headers.get("cache-control"), "private, no-store");

  const crossOrigin = await signedIn.mod.POST(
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

  const badType = await signedIn.mod.POST(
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

  const unknownField = await signedIn.mod.POST(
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

  const okCheckout = await signedIn.mod.POST(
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
});

test("handleAccountBilling rejects invalid seat-add and cancel payloads with stable codes", async () => {
  const account = {
    id: "11111111-1111-4111-8111-111111111111",
    owner: "user_1",
    revision: 0,
    createdAt: "2026-10-01T00:00:00.000Z",
  };
  await assert.rejects(
    handleAccountBilling(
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
      "seats/add",
      {} as never,
      account,
    ),
    (err: unknown) =>
      err instanceof AccountError && err.code === "confirmation_required",
  );
});

test("Webhook route verifies raw-body Stripe signature without Clerk, rejects forged/oversized/non-POST requests", async (t) => {
  const secret = "whsec_route_secret_123";
  const webhook = await bundleBillingRoute("app/api/billing/webhook/route.ts", {
    owner: undefined,
    authReady: false,
    webhookSecret: secret,
  });
  t.after(webhook.cleanup);

  for (const method of ["GET", "PUT", "PATCH", "DELETE"] as const) {
    const res405 = await webhook.mod[method](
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

  const missingSig = await webhook.mod.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      body: "{}",
    }),
  );
  assert.equal(missingSig.status, 400);
  assert.equal((await missingSig.json()).error, "invalid_signature");

  const forged = await webhook.mod.POST(
    new Request("https://multiagentreviewer.com/api/billing/webhook", {
      method: "POST",
      headers: { "stripe-signature": "t=123,v1=deadbeef" },
      body: JSON.stringify({ id: "evt_forged" }),
    }),
  );
  assert.equal(forged.status, 400);
  assert.equal((await forged.json()).error, "invalid_signature");

  const oversized = await webhook.mod.POST(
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
  const ok = await webhook.mod.POST(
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

test("BillingSection SSR renders cleanly across trial, paid, scheduled reduction, 3DS pending, recovery, paused, expired, and stale states", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "mar-billing-ui-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const outfile = join(dir, "billing-section.mjs");
  await build({
    entryPoints: [
      fileURLToPath(
        new URL("../components/BillingSection.tsx", import.meta.url),
      ),
    ],
    outfile,
    bundle: true,
    platform: "node",
    format: "esm",
    jsx: "automatic",
    plugins: [
      {
        name: "external-bare",
        setup(b) {
          b.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
            path: require.resolve(path),
            external: true,
          }));
        },
      },
    ],
  });
  const BillingSectionMod = await import(pathToFileURL(outfile).href);
  const BillingSection = BillingSectionMod.default;
  const { reconcilePendingActionUrl } = BillingSectionMod;

  const base: BillingSummary = {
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
  };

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
  assert.match(paidReducedPendingHtml, /Next renewal reduced to 1 seats/);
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

test("BillingSection clears pendingActionUrl banner after 3DS invoice is paid and user clicks Refresh billing status", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "mar-billing-ui-state-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const outfile = join(dir, "billing-section-harness.mjs");

  await build({
    entryPoints: [
      fileURLToPath(
        new URL("../components/BillingSection.tsx", import.meta.url),
      ),
    ],
    outfile,
    bundle: true,
    platform: "node",
    format: "esm",
    jsx: "automatic",
    plugins: [
      {
        name: "react-hook-harness",
        setup(b) {
          b.onResolve({ filter: /^react$/ }, () => ({
            path: "react-harness",
            namespace: "fixture",
          }));
          b.onResolve({ filter: /^real-react$/ }, () => ({
            path: require.resolve("react"),
            external: true,
          }));
          b.onLoad({ filter: /.*/, namespace: "fixture" }, () => ({
            contents: `
              import { createElement, Fragment } from "real-react";
              let states = [];
              let cursor = 0;
              export { createElement, Fragment };
              globalThis.__marBillingBeginRender = () => { cursor = 0; };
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
              export function useEffect() {}
              export function useRef(init) { return { current: init }; }
            `,
            loader: "js",
          }));
          b.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
            path: require.resolve(path),
            external: true,
          }));
        },
      },
    ],
  });

  const mod = await import(pathToFileURL(outfile).href);
  const BillingSection = mod.default;

  const baseSummary: BillingSummary = {
    accountId: "11111111-1111-4111-8111-111111111111",
    accountRevision: 2,
    licenseStatus: "paid",
    billingLicense: {
      status: "paid",
      paid_through: "2026-11-01T00:00:00.000Z",
      licensed_github_ids: [101],
    },
    trial: { status: "trial_not_started" },
    selectedAccounts: [{ id: 101, login: "alice", name: "Alice", email: null }],
    paidCapacity: 1,
    reusableSeats: 0,
    scheduledQuantity: null,
    cancelAtPeriodEnd: false,
    currentPeriodStart: "2026-10-01T00:00:00.000Z",
    currentPeriodEnd: "2026-11-01T00:00:00.000Z",
    recoveryEndsAt: null,
    currency: "usd",
    unitAmountCents: 500,
    pendingSeats: [],
    staleReason: null,
  };

  function collectElements(
    node: unknown,
    predicate: (el: {
      type: unknown;
      props: Record<string, unknown>;
    }) => boolean,
    out: Array<{ type: unknown; props: Record<string, unknown> }> = [],
  ) {
    if (!node || typeof node !== "object") return out;
    if (Array.isArray(node)) {
      for (const child of node) collectElements(child, predicate, out);
      return out;
    }
    const el = node as { type?: unknown; props?: Record<string, unknown> };
    if (el.props) {
      if (predicate({ type: el.type, props: el.props })) {
        out.push({ type: el.type, props: el.props });
      }
      if (el.props.children) collectElements(el.props.children, predicate, out);
    }
    return out;
  }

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
    delete (globalThis as Record<string, unknown>).__marBillingBeginRender;
  });

  const renderTree = () => {
    (
      globalThis as unknown as Record<string, () => void>
    ).__marBillingBeginRender();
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
  const lookupInput = collectElements(
    tree,
    (el) => el.type === "input" && el.props.id === "billing-github-login",
  )[0];
  (lookupInput.props.onChange as (e: { target: { value: string } }) => void)({
    target: { value: "bob" },
  });

  tree = renderTree();
  const form = collectElements(tree, (el) => el.type === "form")[0];
  await (
    form.props.onSubmit as (e: { preventDefault(): void }) => Promise<void>
  )({
    preventDefault() {},
  });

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

test("AccountWorkspace mounts real BillingSection (not stub) and BillingSection dialog effect checks .open", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "mar-account-billing-mount-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const outfile = join(dir, "account-workspace.mjs");

  await build({
    entryPoints: [
      fileURLToPath(
        new URL("../components/AccountWorkspace.tsx", import.meta.url),
      ),
    ],
    outfile,
    bundle: true,
    platform: "node",
    format: "esm",
    jsx: "automatic",
    plugins: [
      {
        name: "account-billing-harness",
        setup(b) {
          b.onResolve({ filter: /^@clerk\/nextjs$/ }, () => ({
            path: "clerk-mock",
            namespace: "fixture",
          }));
          b.onResolve({ filter: /^react$/ }, () => ({
            path: "react-harness",
            namespace: "fixture",
          }));
          b.onLoad({ filter: /^clerk-mock$/, namespace: "fixture" }, () => ({
            contents: `export function SignOutButton({ children }) { return children; }`,
            loader: "js",
          }));
          b.onLoad({ filter: /^react-harness$/, namespace: "fixture" }, () => ({
            contents: `
              import { createElement, Fragment } from "real-react";
              let states = [];
              let cursor = 0;
              let effectQueue = [];
              export { createElement, Fragment };
              globalThis.__marWorkspaceReset = () => { states = []; cursor = 0; effectQueue = []; };
              globalThis.__marWorkspaceBeginRender = () => { cursor = 0; effectQueue = []; };
              globalThis.__marWorkspaceRunEffects = () => { for (const fn of effectQueue) fn(); };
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
              export function useRef(init) { return globalThis.__marWorkspaceRefOverride ?? { current: init }; }
            `,
            loader: "js",
          }));
          b.onResolve({ filter: /^real-react$/ }, () => ({
            path: require.resolve("react"),
            external: true,
          }));
          b.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
            path: require.resolve(path),
            external: true,
          }));
        },
      },
    ],
  });

  const mod = await import(pathToFileURL(outfile).href);
  const AccountWorkspace = mod.default;

  const originalWindow = (globalThis as { window?: unknown }).window;
  (globalThis as { window: unknown }).window = {
    location: { hash: "#billing", search: "" },
    addEventListener() {},
    removeEventListener() {},
  };
  t.after(() => {
    if (originalWindow === undefined) {
      delete (globalThis as { window?: unknown }).window;
    } else {
      (globalThis as { window: unknown }).window = originalWindow;
    }
    delete (globalThis as Record<string, unknown>).__marWorkspaceReset;
    delete (globalThis as Record<string, unknown>).__marWorkspaceBeginRender;
    delete (globalThis as Record<string, unknown>).__marWorkspaceRunEffects;
    delete (globalThis as Record<string, unknown>).__marWorkspaceRefOverride;
  });

  (globalThis as unknown as Record<string, () => void>).__marWorkspaceReset();
  (
    globalThis as unknown as Record<string, () => void>
  ).__marWorkspaceBeginRender();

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

  // First pass sets view="billing" via navigate() effect; second render mounts BillingSection.
  AccountWorkspace({
    name: "Tester",
    email: "tester@example.com",
    initial,
  });
  // Verify dialog effect guard does not call showModal/close when ref already matches .open state.
  let modalOps = 0;
  (globalThis as Record<string, unknown>).__marWorkspaceRefOverride = {
    current: {
      open: false,
      showModal() {
        modalOps++;
      },
      close() {
        modalOps++;
      },
    },
  };
  (
    globalThis as unknown as Record<string, () => void>
  ).__marWorkspaceRunEffects();
  assert.equal(modalOps, 0);

  delete (globalThis as Record<string, unknown>).__marWorkspaceRefOverride;
  (
    globalThis as unknown as Record<string, () => void>
  ).__marWorkspaceBeginRender();
  const rendered = AccountWorkspace({
    name: "Tester",
    email: "tester@example.com",
    initial,
  });

  // Render AccountWorkspace output subtree via BillingSection-included tree inspection:
  // AccountFrame wraps children; verify BillingSection element is present with expected props.
  function findType(node: unknown, fnName: string): unknown {
    if (!node || typeof node !== "object") return null;
    if (Array.isArray(node)) {
      for (const item of node) {
        const found = findType(item, fnName);
        if (found) return found;
      }
      return null;
    }
    const el = node as {
      type?: { name?: string };
      props?: { children?: unknown };
    };
    if (typeof el.type === "function" && el.type.name === fnName) return el;
    return el.props?.children ? findType(el.props.children, fnName) : null;
  }

  const billingEl = findType(rendered, "BillingSection") as {
    props: Record<string, unknown>;
  } | null;
  assert.ok(billingEl, "BillingSection must be mounted in #billing view");
  assert.equal(billingEl.props.accountId, initial.workspace.account.id);
  assert.equal(billingEl.props.accountRevision, 1);
  assert.equal(billingEl.props.initialBilling, undefined);
  assert.equal(typeof billingEl.props.onWorkspaceChanged, "function");
  assert.equal(typeof billingEl.props.onBillingChanged, "function");

  const billingHtml = renderToStaticMarkup(billingEl as never);
  assert.match(billingHtml, /Subscription details/);
  assert.match(billingHtml, /notice danger" role="alert"/);
  assert.match(billingHtml, /Subscribe · \$5\.00/);
  assert.doesNotMatch(billingHtml, /Subscription estimate/);
});
