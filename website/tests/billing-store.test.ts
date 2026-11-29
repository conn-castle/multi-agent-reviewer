import assert from "node:assert/strict";
import { test } from "node:test";
import {
  CreateTableCommand,
  DeleteTableCommand,
  DynamoDBClient,
} from "@aws-sdk/client-dynamodb";
import { AccountError } from "../lib/account.ts";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { projectBillingLicense } from "../lib/stripe-projection.ts";
import { StripeBillingStore } from "../lib/stripe-store.ts";
import {
  BILLING_CURRENCY,
  BILLING_UNIT_AMOUNT_CENTS,
  type AccountBillingRecord,
  type BillingOperation,
  type PendingSeatRecord,
  type ProrationQuote,
} from "../lib/stripe-types.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;

test(
  "LocalStack DynamoDB billing store: leases, atomic revision coupling, quote consumption, webhook dedupe, and active query index",
  {
    skip: endpoint
      ? false
      : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable local DynamoDB endpoint.",
  },
  async () => {
    const url = new URL(endpoint!);
    assert.ok(
      ["127.0.0.1", "localhost", "[::1]"].includes(url.hostname),
      "Billing store tests must never target a non-local DynamoDB endpoint.",
    );

    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = "mar-billing-test-" + crypto.randomUUID();
    let nowMs = 1_760_100_000_000;

    try {
      await client.send(
        new CreateTableCommand({
          TableName: table,
          BillingMode: "PAY_PER_REQUEST",
          AttributeDefinitions: [
            { AttributeName: "pk", AttributeType: "S" },
            { AttributeName: "sk", AttributeType: "S" },
          ],
          KeySchema: [
            { AttributeName: "pk", KeyType: "HASH" },
            { AttributeName: "sk", KeyType: "RANGE" },
          ],
        }),
      );

      const accountStore = new DynamoAccountStore(client, table);
      const billingStore = new StripeBillingStore(client, table, () => nowMs);
      const account = await accountStore.ownerAccount("owner_billing_1");

      // 1. Lease mutual exclusion
      await billingStore.withBillingLock(account.id, async () => {
        await assert.rejects(
          billingStore.withBillingLock(account.id, async () => {}),
          (err: unknown) =>
            err instanceof AccountError &&
            err.status === 429 &&
            err.code === "billing_busy",
        );
      });

      // Stale lease recovery after 120s
      const initialRecord: AccountBillingRecord = {
        accountId: account.id,
        stripeCustomerId: "cus_local_1",
        stripeSubscriptionId: "sub_local_1",
        stripeSubscriptionItemId: "si_local_1",
        stripeScheduleId: null,
        priceId: "price_local_500",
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
        lastReconciledAt: nowMs,
        staleReason: null,
        updatedAt: nowMs,
      };

      const savedBilling = await billingStore.withBillingLock(
        account.id,
        async (lease) =>
          billingStore.saveBilling(initialRecord, null, {
            lease,
            ensureCustomerIndex: true,
            ensureSubscriptionIndex: true,
          }),
      );

      assert.equal(
        await billingStore.findAccountIdByCustomer("cus_local_1"),
        account.id,
      );
      assert.equal(
        await billingStore.findAccountIdBySubscription("sub_local_1"),
        account.id,
      );

      const activeEntries = await billingStore.listActiveBilling(50);
      assert.equal(activeEntries.length, 1);
      assert.equal(activeEntries[0].data.accountId, account.id);

      // 2. Atomic quote consumption + pending seat + operation pre-commit
      const quote: ProrationQuote = {
        quoteId: "quote_1",
        accountId: account.id,
        accountRevision: account.revision,
        githubId: 101,
        githubLogin: "alice",
        githubName: "Alice",
        githubEmail: null,
        subscriptionId: "sub_local_1",
        subscriptionItemId: "si_local_1",
        priceId: "price_local_500",
        quantity: 3,
        periodStart: 1_760_000_000,
        periodEnd: 1_762_678_400,
        currency: "usd",
        prorationDate: 1_760_100_000,
        amountDueCents: 450,
        subtotalCents: 450,
        taxCents: 0,
        status: "open",
        createdAtMs: nowMs,
        expiresAtMs: nowMs + 300_000,
      };
      const storedQuote = await billingStore.saveQuote(quote);

      const op: BillingOperation = {
        operationId: "op_1",
        accountId: account.id,
        kind: "seat_add",
        accountRevision: account.revision,
        targetGitHubAccount: {
          id: 101,
          login: "alice",
          name: "Alice",
          email: null,
        },
        targetQuantity: 3,
        quoteId: quote.quoteId,
        stripeIdempotencyKey: "idem_1",
        status: "pending",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };
      const pendingSeat: PendingSeatRecord = {
        accountId: account.id,
        githubAccount: { id: 101, login: "alice", name: "Alice", email: null },
        operationId: op.operationId,
        quoteId: quote.quoteId,
        targetQuantity: 3,
        stripeSubscriptionId: "sub_local_1",
        stripeInvoiceId: null,
        hostedInvoiceUrl: null,
        status: "pending",
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
      };

      const pre = await billingStore.withBillingLock(
        account.id,
        async (lease) =>
          billingStore.commitPreStripeSeatMutation({
            lease,
            quote,
            beforeQuote: storedQuote,
            operation: op,
            pendingSeat,
          }),
      );
      assert.equal(
        (await billingStore.getQuote(account.id, quote.quoteId))?.data.status,
        "consumed",
      );

      // Seat is NOT yet in workspace github list before authoritative payment promotion
      assert.equal(
        (await billingStore.getWorkspaceByAccountId(account.id)).github.length,
        0,
      );

      // 3. Stale revision conflict rejects atomic seat commit
      const staleAccount = { ...account, revision: account.revision + 99 };
      await assert.rejects(
        billingStore.withBillingLock(account.id, async (lease) =>
          billingStore.commitSeatAssignmentTx({
            lease,
            account: staleAccount,
            githubAccount: {
              id: 101,
              login: "alice",
              name: "Alice",
              email: null,
            },
            mode: "add",
            billing: { ...savedBilling.data, paidCapacity: 3 },
            beforeBilling: savedBilling,
            operation: { ...pre.operation.data, status: "succeeded" },
            beforeOperation: pre.operation,
            deletePendingSeat: pre.pendingSeat,
          }),
        ),
        (err: unknown) =>
          err instanceof AccountError &&
          err.status === 409 &&
          err.code === "account_changed",
      );

      // 4. Valid atomic commit updates account revision, github/<id>, billing, op, and deletes pending seat
      const updatedBilling = await billingStore.withBillingLock(
        account.id,
        async (lease) =>
          billingStore.commitSeatAssignmentTx({
            lease,
            account,
            githubAccount: {
              id: 101,
              login: "alice",
              name: "Alice",
              email: null,
            },
            mode: "add",
            billing: { ...savedBilling.data, paidCapacity: 3 },
            beforeBilling: savedBilling,
            operation: { ...pre.operation.data, status: "succeeded" },
            beforeOperation: pre.operation,
            deletePendingSeat: pre.pendingSeat,
          }),
      );

      const wsAfterAdd = await billingStore.getWorkspaceByAccountId(account.id);
      assert.equal(wsAfterAdd.account.revision, account.revision + 1);
      assert.deepEqual(
        wsAfterAdd.github.map((g) => g.id),
        [101],
      );
      assert.equal((await billingStore.listPendingSeats(account.id)).length, 0);
      assert.deepEqual(
        projectBillingLicense(
          updatedBilling.data,
          wsAfterAdd.github.map((g) => g.id),
          nowMs,
        ),
        {
          status: "paid",
          paid_through: new Date(1_762_678_400 * 1000).toISOString(),
          licensed_github_ids: [101],
        },
      );

      // 5. Webhook event deduplication & failed-event retry recovery
      const ev1 = await billingStore.beginWebhookEvent(
        "evt_test_1",
        "invoice.paid",
        1_760_100_000,
      );
      assert.equal(ev1.outcome, "acquired");
      assert.equal(
        (
          await billingStore.beginWebhookEvent(
            "evt_test_1",
            "invoice.paid",
            1_760_100_000,
          )
        ).outcome,
        "in_progress",
      );
      await billingStore.finishWebhookEvent(ev1.record!, "failed");
      const evRetry = await billingStore.beginWebhookEvent(
        "evt_test_1",
        "invoice.paid",
        1_760_100_000,
      );
      assert.equal(evRetry.outcome, "acquired");
      await billingStore.finishWebhookEvent(evRetry.record!, "processed");
      assert.equal(
        (
          await billingStore.beginWebhookEvent(
            "evt_test_1",
            "invoice.paid",
            1_760_100_000,
          )
        ).outcome,
        "duplicate",
      );
    } finally {
      await client
        .send(new DeleteTableCommand({ TableName: table }))
        .catch(() => {});
      client.destroy();
    }
  },
);
