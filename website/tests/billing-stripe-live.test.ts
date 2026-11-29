import assert from "node:assert/strict";
import { test } from "node:test";
import Stripe from "stripe";
import { STRIPE_API_VERSION } from "../lib/stripe-types.ts";

const testSecretKey = process.env.MAR_TEST_STRIPE_SECRET_KEY;

test(
  "Optional live Stripe Test-Mode + Test Clocks verification (createPreview, pending_if_incomplete, subscriptionSchedules, testClocks)",
  {
    skip: testSecretKey
      ? false
      : "Set MAR_TEST_STRIPE_SECRET_KEY (sk_test_...) to run live Stripe Test-Mode qualification.",
  },
  async (t) => {
    assert.ok(
      testSecretKey!.startsWith("sk_test_"),
      "Live Stripe qualification must only use a sk_test_ key.",
    );
    const stripe = new Stripe(testSecretKey!, {
      apiVersion: STRIPE_API_VERSION,
      typescript: true,
      maxNetworkRetries: 1,
      timeout: 20_000,
    });

    const createdProducts: string[] = [];
    const createdCustomers: string[] = [];
    const createdClocks: string[] = [];
    const createdPortalConfigs: string[] = [];

    t.after(async () => {
      for (const id of createdCustomers) {
        await stripe.customers.del(id).catch(() => {});
      }
      for (const id of createdClocks) {
        await stripe.testHelpers.testClocks.del(id).catch(() => {});
      }
      for (const id of createdPortalConfigs) {
        await stripe.billingPortal.configurations
          .update(id, { active: false })
          .catch(() => {});
      }
      for (const id of createdProducts) {
        await stripe.products.update(id, { active: false }).catch(() => {});
      }
    });

    // 1. Create isolated $5/mo USD price & Portal configuration with subscription_update disabled
    const product = await stripe.products.create({
      name: `MAR Test Seat ${Date.now()}`,
    });
    createdProducts.push(product.id);
    const price = await stripe.prices.create({
      product: product.id,
      unit_amount: 500,
      currency: "usd",
      recurring: { interval: "month" },
    });

    const portalCfg = await stripe.billingPortal.configurations.create({
      features: {
        invoice_history: { enabled: true },
        payment_method_update: { enabled: true },
        subscription_cancel: {
          enabled: true,
          mode: "at_period_end",
          proration_behavior: "none",
        },
        subscription_update: { enabled: false },
      },
    });
    createdPortalConfigs.push(portalCfg.id);
    assert.equal(portalCfg.features.subscription_update.enabled, false);

    // 2. Create Test Clock + Customer + Subscription (2 seats)
    const startSec = Math.floor(Date.now() / 1000);
    const clock = await stripe.testHelpers.testClocks.create({
      frozen_time: startSec,
      name: "MAR 1E Test Clock",
    });
    createdClocks.push(clock.id);

    const customer = await stripe.customers.create({
      test_clock: clock.id,
      payment_method: "pm_card_visa",
      invoice_settings: { default_payment_method: "pm_card_visa" },
    });
    createdCustomers.push(customer.id);

    const sub = await stripe.subscriptions.create({
      customer: customer.id,
      items: [{ price: price.id, quantity: 2 }],
    });
    assert.equal(sub.status, "active");
    const subItem = sub.items.data[0];
    assert.ok(subItem.current_period_start > 0);
    assert.ok(subItem.current_period_end > subItem.current_period_start);

    // 3. Proration preview == charged invoice
    const prorationDate = startSec + 3600;
    const preview = await stripe.invoices.createPreview({
      customer: customer.id,
      subscription: sub.id,
      subscription_details: {
        items: [{ id: subItem.id, quantity: 3 }],
        proration_behavior: "always_invoice",
        proration_date: prorationDate,
      },
    });
    assert.ok(preview.amount_due > 0);

    const updated = await stripe.subscriptions.update(sub.id, {
      items: [{ id: subItem.id, quantity: 3 }],
      payment_behavior: "pending_if_incomplete",
      proration_behavior: "always_invoice",
      proration_date: prorationDate,
      expand: ["latest_invoice", "pending_update"],
    });
    assert.equal(updated.pending_update, null);
    assert.equal(updated.items.data[0].quantity, 3);
    const inv = updated.latest_invoice as Stripe.Invoice;
    assert.equal(inv.status, "paid");
    assert.equal(inv.amount_due, preview.amount_due);

    // 4. Subscription schedule reduction (including 0-seat phase verification)
    const schedule = await stripe.subscriptionSchedules.create({
      from_subscription: sub.id,
    });
    const updatedSched = await stripe.subscriptionSchedules.update(
      schedule.id,
      {
        end_behavior: "release",
        proration_behavior: "none",
        phases: [
          {
            items: [{ price: price.id, quantity: 3 }],
            start_date: updated.items.data[0].current_period_start,
            end_date: updated.items.data[0].current_period_end,
            proration_behavior: "none",
          },
          {
            items: [{ price: price.id, quantity: 0 }],
            start_date: updated.items.data[0].current_period_end,
            duration: { interval: "month", interval_count: 1 },
            proration_behavior: "none",
          },
        ],
      },
    );
    assert.equal(updatedSched.phases.length, 2);
    assert.equal(updatedSched.phases[1].items[0].quantity, 0);
  },
);
