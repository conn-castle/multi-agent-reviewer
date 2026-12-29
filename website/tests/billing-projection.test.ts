import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  cpSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { test } from "node:test";
import type { AccountRecord } from "../lib/account.ts";
import {
  Licensing,
  type BillingLicense,
  type License,
} from "../lib/licensing.ts";
import { LicenseStore, change } from "../lib/license-store.ts";
import { projectBillingLicense } from "../lib/stripe-projection.ts";
import {
  BILLING_CURRENCY,
  BILLING_UNIT_AMOUNT_CENTS,
  type AccountBillingRecord,
} from "../lib/stripe-types.ts";

function makeBilling(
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

test("projectBillingLicense covers all billing states, capacity invariants, and fail-closed boundaries", () => {
  const nowMs = 1_760_100_000_000;

  assert.equal(projectBillingLicense(null, [101], nowMs), null);
  assert.equal(
    projectBillingLicense(
      makeBilling({
        stripeSubscriptionId: null,
        subscriptionStatus: "none",
        hasEverPaid: false,
      }),
      [101],
      nowMs,
    ),
    null,
  );
  assert.equal(
    projectBillingLicense(
      makeBilling({
        subscriptionStatus: "incomplete",
        hasEverPaid: false,
        paidCapacity: 0,
      }),
      [101],
      nowMs,
    ),
    null,
  );
  assert.equal(
    projectBillingLicense(
      makeBilling({
        subscriptionStatus: "incomplete_expired",
        hasEverPaid: false,
        paidCapacity: 0,
      }),
      [101],
      nowMs,
    ),
    null,
  );

  // Paid state enforces capacity invariant and deterministic sorted IDs
  const paid = projectBillingLicense(
    makeBilling({ paidCapacity: 2 }),
    [303, 101, 202, 101],
    nowMs,
  );
  assert.deepEqual(paid, {
    status: "paid",
    paid_through: new Date(1_762_678_400 * 1000).toISOString(),
    licensed_github_ids: [101, 202],
  });

  // Zero selected seats is valid while retaining paid period
  const paidZeroSeats = projectBillingLicense(
    makeBilling({ paidCapacity: 2 }),
    [],
    nowMs,
  );
  assert.deepEqual(paidZeroSeats, {
    status: "paid",
    paid_through: new Date(1_762_678_400 * 1000).toISOString(),
    licensed_github_ids: [],
  });

  // Canceled renewal stays paid before currentPeriodEnd, then transitions to subscription_expired
  const canceling = makeBilling({ cancelAtPeriodEnd: true, paidCapacity: 1 });
  assert.equal(
    projectBillingLicense(canceling, [101], 1_762_678_400_000 - 1)?.status,
    "paid",
  );
  assert.deepEqual(projectBillingLicense(canceling, [101], 1_762_678_400_000), {
    status: "subscription_expired",
    paid_through: new Date(1_762_678_400 * 1000).toISOString(),
  });

  // Payment recovery before 14d deadline -> payment_recovery (NO paid_through)
  const anchorSec = 1_762_678_400;
  const recoveryEndsSec = anchorSec + 14 * 86_400;
  const pastDue = makeBilling({
    subscriptionStatus: "past_due",
    paidCapacity: 2,
    recoveryStartedAt: anchorSec,
    recoveryAnchorInvoiceId: "in_anchor_1",
    recoveryEndsAt: recoveryEndsSec,
  });
  const inRecovery = projectBillingLicense(
    pastDue,
    [202, 101, 303],
    recoveryEndsSec * 1000 - 1,
  );
  assert.deepEqual(inRecovery, {
    status: "payment_recovery",
    recovery_ends_at: new Date(recoveryEndsSec * 1000).toISOString(),
    licensed_github_ids: [101, 202],
  });
  assert.equal(
    "paid_through" in (inRecovery as Record<string, unknown>),
    false,
  );

  // Exact 14d deadline -> payment_paused (NO paid_through, NO licensed_github_ids)
  const pausedAtDeadline = projectBillingLicense(
    pastDue,
    [101, 202],
    recoveryEndsSec * 1000,
  );
  assert.deepEqual(pausedAtDeadline, {
    status: "payment_paused",
    recovery_ends_at: new Date(recoveryEndsSec * 1000).toISOString(),
  });
  assert.equal(
    "paid_through" in (pausedAtDeadline as Record<string, unknown>),
    false,
  );
  assert.equal(
    "licensed_github_ids" in (pausedAtDeadline as Record<string, unknown>),
    false,
  );

  // Explicit Stripe paused status
  assert.deepEqual(
    projectBillingLicense(
      makeBilling({
        subscriptionStatus: "paused",
        recoveryEndsAt: recoveryEndsSec,
      }),
      [101],
      nowMs,
    ),
    {
      status: "payment_paused",
      recovery_ends_at: new Date(recoveryEndsSec * 1000).toISOString(),
    },
  );

  // Canceled previously-paid subscription -> subscription_expired (NO recovery_ends_at, NO licensed_github_ids)
  const expired = projectBillingLicense(
    makeBilling({
      subscriptionStatus: "canceled",
      endedAt: 1_762_678_400,
    }),
    [101],
    1_762_678_500_000,
  );
  assert.deepEqual(expired, {
    status: "subscription_expired",
    paid_through: new Date(1_762_678_400 * 1000).toISOString(),
  });

  // Stale or corrupt billing fails closed (throws so GET /api/license returns 503)
  assert.throws(() =>
    projectBillingLicense(
      makeBilling({ staleReason: "stripe_reconciliation_failed" }),
      [101],
      nowMs,
    ),
  );
  assert.throws(() =>
    projectBillingLicense(
      makeBilling({ subscriptionStatus: "past_due", recoveryEndsAt: null }),
      [101],
      nowMs,
    ),
  );

  // Year 9999 boundary succeeds; >year 9999 fails closed instead of emitting +010000-...
  const maxYear9999 = projectBillingLicense(
    makeBilling({ currentPeriodEnd: 253_402_300_799 }),
    [101],
    nowMs,
  );
  assert.deepEqual(maxYear9999, {
    status: "paid",
    paid_through: "9999-12-31T23:59:59.000Z",
    licensed_github_ids: [101],
  });
  assert.throws(
    () =>
      projectBillingLicense(
        makeBilling({ currentPeriodEnd: 253_402_300_800 }),
        [101],
        nowMs,
      ),
    /Invalid billing period timestamp/,
  );
  assert.throws(
    () =>
      projectBillingLicense(
        makeBilling({ currentPeriodEnd: 8_640_000_000_000 }),
        [101],
        nowMs,
      ),
    /Invalid billing period timestamp/,
  );
  assert.throws(
    () =>
      projectBillingLicense(
        makeBilling({
          subscriptionStatus: "past_due",
          recoveryStartedAt: 253_402_300_800,
          recoveryEndsAt: 253_402_300_800,
        }),
        [101],
        nowMs,
      ),
    /Invalid billing period timestamp/,
  );
});

test("projected BillingLicense payloads pass Licensing formatting and Go DisallowUnknownFields() + Valid() parity", async (t) => {
  const accountId = "11111111-1111-4111-8111-111111111111";
  const nowMs = 1_760_100_000_000;
  const account: AccountRecord = {
    id: accountId,
    owner: "user_test_1",
    revision: 1,
    createdAt: "2025-09-01T00:00:00.000Z",
  };

  let billingCalls = 0;
  let currentBilling: AccountBillingRecord | null = null;
  let currentAssigned: number[] = [583231, 100001];

  const fakeStore = {
    async get<T>(pk: string) {
      if (pk === "installation/inst-commercial") {
        return {
          pk,
          sk: "value",
          version: 1,
          data: {
            id: "inst-commercial",
            label: "Commercial",
            account: accountId,
            owner: account.owner,
            status: "connected",
            use: "commercial",
            createdAt: "2026-10-01T00:00:00.000Z",
          },
        } as unknown as Awaited<ReturnType<LicenseStore["get"]>> & { data: T };
      }
      if (pk === "installation/inst-noncommercial") {
        return {
          pk,
          sk: "value",
          version: 1,
          data: {
            id: "inst-noncommercial",
            label: "OSS",
            account: accountId,
            owner: account.owner,
            status: "connected",
            use: "noncommercial",
            createdAt: "2026-10-01T00:00:00.000Z",
          },
        } as unknown as Awaited<ReturnType<LicenseStore["get"]>> & { data: T };
      }
      if (pk === `trial/${accountId}`) {
        return {
          pk,
          sk: "value",
          version: 1,
          data: { started: "2025-09-01T00:00:00.000Z" },
        } as unknown as Awaited<ReturnType<LicenseStore["get"]>> & { data: T };
      }
      return null;
    },
  } as unknown as LicenseStore;

  const licensing = new Licensing({
    store: fakeStore,
    keys: {} as never,
    delivery: {} as never,
    account: async () => account,
    billing: async () => {
      billingCalls++;
      return projectBillingLicense(currentBilling, currentAssigned, nowMs);
    },
    now: () => nowMs,
    origin: "https://multiagentreviewer.com",
  });

  // Non-commercial never invokes billing hook
  const nonCommercial = await licensing.license({
    account: accountId,
    installation: "inst-noncommercial",
  });
  assert.deepEqual(nonCommercial, {
    account_id: accountId,
    use: "noncommercial",
    status: "noncommercial",
  });
  assert.equal(billingCalls, 0);

  // Incomplete checkout falls through to trial
  currentBilling = makeBilling({
    subscriptionStatus: "incomplete",
    hasEverPaid: false,
    paidCapacity: 0,
  });
  const trialFallback = await licensing.license({
    account: accountId,
    installation: "inst-commercial",
  });
  assert.equal(trialFallback.status, "trial_expired");
  assert.equal(billingCalls, 1);

  // Collect all 4 BillingLicense states + 0-seat paid edge case
  const payloads: License[] = [];
  const scenarios: Array<{
    billing: AccountBillingRecord;
    assigned: number[];
    expectedStatus: BillingLicense["status"];
  }> = [
    {
      billing: makeBilling({ paidCapacity: 2 }),
      assigned: [583231, 100001],
      expectedStatus: "paid",
    },
    {
      billing: makeBilling({ paidCapacity: 2 }),
      assigned: [],
      expectedStatus: "paid",
    },
    {
      billing: makeBilling({
        subscriptionStatus: "past_due",
        paidCapacity: 2,
        recoveryStartedAt: 1_760_050_000,
        recoveryEndsAt: 1_760_050_000 + 14 * 86_400,
      }),
      assigned: [583231],
      expectedStatus: "payment_recovery",
    },
    {
      billing: makeBilling({
        subscriptionStatus: "paused",
        paidCapacity: 2,
        recoveryStartedAt: 1_758_000_000,
        recoveryEndsAt: 1_758_000_000 + 14 * 86_400,
      }),
      assigned: [583231],
      expectedStatus: "payment_paused",
    },
    {
      billing: makeBilling({
        subscriptionStatus: "canceled",
        endedAt: 1_760_000_000,
      }),
      assigned: [583231],
      expectedStatus: "subscription_expired",
    },
  ];

  for (const scenario of scenarios) {
    currentBilling = scenario.billing;
    currentAssigned = scenario.assigned;
    const license = await licensing.license({
      account: accountId,
      installation: "inst-commercial",
    });
    assert.equal(license.status, scenario.expectedStatus);
    payloads.push(license);
  }

  // Cross-check generated JSON payloads against the actual Go internal/licensing/client.go License struct & Valid()
  const root = resolve(import.meta.dirname, "../..");
  const goClientSource = readFileSync(
    join(root, "internal/licensing/client.go"),
    "utf8",
  );
  const scratchDir = mkdtempSync(join(tmpdir(), "mar-billing-go-parity-"));
  t.after(() => rmSync(scratchDir, { recursive: true, force: true }));

  writeFileSync(
    join(scratchDir, "go.mod"),
    "module github.com/conn-castle/multi-agent-reviewer\ngo 1.22\n",
  );
  // client.go imports this package by its repository path.
  cpSync(
    join(root, "internal/identifier"),
    join(scratchDir, "internal/identifier"),
    { recursive: true },
  );
  writeFileSync(
    join(scratchDir, "client.go"),
    goClientSource.replace(/^package licensing\b/m, "package main"),
  );
  writeFileSync(
    join(scratchDir, "main.go"),
    `package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

func decodeStrict(raw []byte) (License, error) {
	var lic License
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&lic); err != nil {
		return lic, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return lic, fmt.Errorf("trailing JSON tokens")
	}
	return lic, nil
}

func main() {
	var validInputs []json.RawMessage
	if err := json.Unmarshal([]byte(os.Args[1]), &validInputs); err != nil {
		panic(err)
	}
	for i, raw := range validInputs {
		lic, err := decodeStrict(raw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "payload %d decode error: %v\\n", i, err)
			os.Exit(1)
		}
		if !lic.Valid() {
			fmt.Fprintf(os.Stderr, "payload %d failed Valid(): %s\\n", i, string(raw))
			os.Exit(1)
		}
	}
	var invalidInputs []json.RawMessage
	if err := json.Unmarshal([]byte(os.Args[2]), &invalidInputs); err != nil {
		panic(err)
	}
	for i, raw := range invalidInputs {
		lic, err := decodeStrict(raw)
		if err == nil && lic.Valid() {
			fmt.Fprintf(os.Stderr, "invalid payload %d unexpectedly passed: %s\\n", i, string(raw))
			os.Exit(1)
		}
	}
}
`,
  );

  const invalidPayloads = [
    {
      account_id: accountId,
      use: "commercial",
      status: "payment_recovery",
      paid_through: "2026-11-01T00:00:00.000Z",
      recovery_ends_at: "2026-10-15T00:00:00.000Z",
      licensed_github_ids: [101],
    },
    {
      account_id: accountId,
      use: "commercial",
      status: "payment_paused",
      recovery_ends_at: "2026-10-15T00:00:00.000Z",
      licensed_github_ids: [101],
    },
    {
      account_id: accountId,
      use: "commercial",
      status: "subscription_expired",
      paid_through: "2026-10-01T00:00:00.000Z",
      recovery_ends_at: "2026-10-15T00:00:00.000Z",
    },
    {
      account_id: accountId,
      use: "commercial",
      status: "paid",
      paid_through: "2026-11-01T00:00:00.000Z",
      extra_unknown_field: true,
    },
  ];

  try {
    mkdirSync(scratchDir, { recursive: true });
    execFileSync(
      "go",
      ["run", ".", JSON.stringify(payloads), JSON.stringify(invalidPayloads)],
      {
        cwd: scratchDir,
        timeout: 60_000,
        stdio: ["ignore", "inherit", "inherit"],
      },
    );
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") {
      t.skip(
        "Requires Go toolchain (go on PATH) for License parity verification.",
      );
      return;
    }
    throw error;
  }

  void change;
});
