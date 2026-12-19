import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DynamoDBClient,
  CreateTableCommand,
  GetItemCommand,
  PutItemCommand,
  QueryCommand,
} from "@aws-sdk/client-dynamodb";
import { AccountError } from "../lib/account.ts";
import {
  DynamoAccountStore,
  isSubscriptionSeatGated,
} from "../lib/account-store.ts";
import { handleAccount } from "../lib/account-http.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
test(
  "DynamoDB qualification: concurrent creation, atomic edits, stable identities, and shared lookup limits",
  {
    skip: endpoint
      ? false
      : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable local DynamoDB endpoint.",
  },
  async (context) => {
    const url = new URL(endpoint!);
    assert.ok(
      ["127.0.0.1", "localhost", "[::1]"].includes(url.hostname),
      "Qualification must never use a real customer or production table.",
    );
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = "mar-account-test-" + crypto.randomUUID();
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
      const store = new DynamoAccountStore(client, table);
      let owner = "owner-a";
      const call = (path = "", value?: unknown) =>
        handleAccount(
          new Request(`https://multiagentreviewer.com/api/account${path}`, {
            ...(value === undefined
              ? {}
              : { method: "POST", body: JSON.stringify(value) }),
            headers: {
              origin: "https://multiagentreviewer.com",
              "content-type": "application/json",
            },
          }),
          {
            owner: async () => owner,
            store: () => store,
            lookup: async () => ({
              id: 101,
              login: "alice",
              name: "Alice",
              email: null,
            }),
          },
        );
      const first = await Promise.all(Array.from({ length: 8 }, () => call()));
      assert.ok(first.every((response) => response.status === 200));
      const states = await Promise.all(
        first.map((response) => response.json()),
      );
      assert.equal(new Set(states.map((state) => state.account.id)).size, 1);
      assert.ok(
        states.every(
          (state) =>
            state.account.use === undefined && !state.account.trialStartedAt,
        ),
      );
      let state = await (await call()).json();
      const additions = await Promise.all([
        call("/github/add", {
          revision: state.account.revision,
          login: "alice",
          id: 101,
        }),
        call("/github/add", {
          revision: state.account.revision,
          login: "alice",
          id: 101,
        }),
      ]);
      assert.deepEqual(
        additions.map((response) => response.status).sort(),
        [200, 409],
      );
      state = await (await call()).json();
      assert.equal(state.github.length, 1);
      assert.equal(state.github[0].email, null);
      const revision = state.account.revision;
      assert.equal(
        (await call("/github/add", { revision, login: "alice", id: 101 }))
          .status,
        200,
      );
      assert.equal((await (await call()).json()).account.revision, revision);
      owner = "owner-b";
      assert.deepEqual((await (await call()).json()).github, []);
      owner = "owner-a";
      assert.equal(
        (await call("/github/remove", { revision, id: 101 })).status,
        200,
      );
      assert.deepEqual((await (await call()).json()).github, []);
      // Keep this concurrent batch in one window, then check the next window.
      let lookupNow = Date.now();
      context.mock.method(Date, "now", () => lookupNow);
      const limits = await Promise.all(
        Array.from({ length: 22 }, () =>
          store.limitLookup("rate-owner").then(
            () => 200,
            (error) => error.status,
          ),
        ),
      );
      assert.equal(limits.filter((status) => status === 200).length, 20);
      assert.equal(limits.filter((status) => status === 429).length, 2);
      lookupNow += 60_000;
      await store.limitLookup("rate-owner");
    } finally {
      client.destroy();
    }
  },
);

test(
  "DynamoAccountStore.deleteAccount enforces installation/billing blocks, preserves disconnected keys, and cleans up >25 items",
  {
    skip: endpoint
      ? false
      : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable local DynamoDB endpoint.",
  },
  async () => {
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = "mar-account-delete-test-" + crypto.randomUUID();
    const put = (
      pk: string,
      sk: string,
      data: unknown,
      extra: Record<string, { S?: string; N?: string }> = {},
    ) =>
      client.send(
        new PutItemCommand({
          TableName: table,
          Item: {
            pk: { S: pk },
            sk: { S: sk },
            version: { N: "0" },
            data: { S: JSON.stringify(data) },
            ...extra,
          },
        }),
      );
    const get = (pk: string, sk: string) =>
      client
        .send(
          new GetItemCommand({
            TableName: table,
            Key: { pk: { S: pk }, sk: { S: sk } },
            ConsistentRead: true,
          }),
        )
        .then((r) => r.Item);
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
      const store = new DynamoAccountStore(client, table);
      const workspace = await store.workspace("owner-del");
      const account = workspace.account;
      const now = Date.parse("2026-11-28T00:00:00Z");

      // Add >25 items under account/{id} and billing/trial indices.
      for (let i = 1; i <= 26; i++) {
        await store.add(
          { ...account, revision: i - 1 },
          { id: 1000 + i, login: `user-${i}`, name: null, email: null },
        );
      }
      const latest = (await store.workspace("owner-del")).account;
      assert.equal(latest.revision, 26);

      const instId = crypto.randomUUID();
      await put(`account/${account.id}`, `installation/${instId}`, {
        installation: instId,
      });
      await put(`installation/${instId}`, "value", {
        id: instId,
        account: account.id,
        owner: account.owner,
        status: "connected",
      });
      await put(`account/${account.id}`, `aws-account/123456789012`, {
        installation: instId,
      });
      await put(`account/${account.id}`, "download/2026-11-28/1", {
        installation: instId,
      });
      await put(`trial/${account.id}`, "value", {
        started: "2026-11-01T00:00:00Z",
      });
      await put("billing-active", account.id, { accountId: account.id });
      await put(`billing-pending-seat/${account.id}`, "1001", {
        accountId: account.id,
      });
      await put(`billing-op/${account.id}`, "op-1", { accountId: account.id });
      await put(`billing-quote/${account.id}`, "quote-1", {
        accountId: account.id,
      });
      await put("stripe-customer/cus_123", "value", { accountId: account.id });
      await put("stripe-subscription/sub_123", "value", {
        accountId: account.id,
      });
      await put("license-key/hash-keep", "value", { status: "disconnected" });
      await put("license-maintenance", "000000000000000/revoke/key-1", {
        revoke: "key-1",
      });

      let clerkDeleted = false;
      const markClerkDeleted = async () => {
        clerkDeleted = true;
      };

      // Blocked when installation is connected.
      await assert.rejects(
        () => store.deleteAccount(latest, markClerkDeleted, now),
        (error: unknown) =>
          error instanceof AccountError &&
          error.status === 409 &&
          error.code === "active_installations",
      );
      assert.equal(clerkDeleted, false);

      // Blocked even when installation is disconnected if a pending link remains.
      await put(`installation/${instId}`, "value", {
        id: instId,
        account: account.id,
        owner: account.owner,
        status: "disconnected",
        pending: "pending-link-1",
      });
      await assert.rejects(
        () => store.deleteAccount(latest, markClerkDeleted, now),
        (error: unknown) =>
          error instanceof AccountError &&
          error.status === 409 &&
          error.code === "active_installations",
      );
      assert.equal(clerkDeleted, false);

      // Mark installation disconnected, add active billing -> blocked by billing.
      await put(`installation/${instId}`, "value", {
        id: instId,
        account: account.id,
        owner: account.owner,
        status: "disconnected",
      });
      await put(`account/${account.id}`, "billing", {
        subscriptionStatus: "active",
        stripeCustomerId: "cus_123",
        stripeSubscriptionId: "sub_123",
      });
      await assert.rejects(
        () => store.deleteAccount(latest, markClerkDeleted, now),
        (error: unknown) =>
          error instanceof AccountError &&
          error.status === 409 &&
          error.code === "active_subscription",
      );
      assert.equal(clerkDeleted, false);

      // Canceled with unexpired paid period and endedAt === null -> blocked.
      await put(`account/${account.id}`, "billing", {
        subscriptionStatus: "canceled",
        hasEverPaid: true,
        endedAt: null,
        currentPeriodEnd: Math.floor((now + 86_400_000) / 1000),
        stripeCustomerId: "cus_123",
        stripeSubscriptionId: "sub_123",
      });
      await assert.rejects(
        () => store.deleteAccount(latest, markClerkDeleted, now),
        (error: unknown) =>
          error instanceof AccountError &&
          error.status === 409 &&
          error.code === "active_subscription",
      );
      assert.equal(clerkDeleted, false);

      // If beforeDelete throws, DynamoDB state stays intact.
      await put(`account/${account.id}`, "billing", {
        subscriptionStatus: "canceled",
        hasEverPaid: true,
        endedAt: Math.floor((now - 1000) / 1000),
        currentPeriodEnd: Math.floor((now - 1000) / 1000),
        stripeCustomerId: "cus_123",
        stripeSubscriptionId: "sub_123",
      });
      await assert.rejects(
        () =>
          store.deleteAccount(
            latest,
            async () => {
              throw new Error("Clerk delete failed");
            },
            now,
          ),
        /Clerk delete failed/,
      );
      assert.ok(await get(`owner/${account.owner}`, "account"));

      // Successful delete cleans all owned items and preserves license-key + revoke job.
      await store.deleteAccount(latest, markClerkDeleted, now);
      await store.saveAcquisition(account.id, { utm_source: "late" });
      assert.equal(await store.getAcquisition(account.id), null);
      assert.equal(clerkDeleted, true);
      assert.equal(await get(`owner/${account.owner}`, "account"), undefined);
      assert.equal(await get(`account/${account.id}`, "account"), undefined);
      assert.equal(await get(`trial/${account.id}`, "value"), undefined);
      assert.equal(await get("billing-active", account.id), undefined);
      assert.equal(await get("stripe-customer/cus_123", "value"), undefined);
      assert.equal(
        await get("stripe-subscription/sub_123", "value"),
        undefined,
      );
      for (const pk of [
        `account/${account.id}`,
        `billing-pending-seat/${account.id}`,
        `billing-op/${account.id}`,
        `billing-quote/${account.id}`,
      ]) {
        const remaining = await client.send(
          new QueryCommand({
            TableName: table,
            ConsistentRead: true,
            KeyConditionExpression: "pk = :pk",
            ExpressionAttributeValues: { ":pk": { S: pk } },
          }),
        );
        assert.equal(remaining.Items?.length ?? 0, 0, `${pk} must be empty`);
      }
      assert.ok(await get("license-key/hash-keep", "value"));
      assert.ok(
        await get("license-maintenance", "000000000000000/revoke/key-1"),
      );
    } finally {
      client.destroy();
    }
  },
);

test("isSubscriptionSeatGated matches active, recoverable, paused, and unexpired canceled subscriptions", () => {
  const now = Date.parse("2026-11-28T00:00:00Z");
  const futureSec = Math.floor((now + 86_400_000) / 1000);
  const pastSec = Math.floor((now - 86_400_000) / 1000);

  assert.equal(isSubscriptionSeatGated(null, now), false);
  assert.equal(
    isSubscriptionSeatGated(
      { stripeSubscriptionId: null, subscriptionStatus: "active" },
      now,
    ),
    false,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "none",
        hasEverPaid: false,
      },
      now,
    ),
    false,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "incomplete",
        hasEverPaid: false,
      },
      now,
    ),
    false,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "incomplete_expired",
        hasEverPaid: false,
      },
      now,
    ),
    false,
  );
  for (const status of ["active", "trialing", "past_due", "unpaid", "paused"]) {
    assert.equal(
      isSubscriptionSeatGated(
        {
          stripeSubscriptionId: "sub_1",
          subscriptionStatus: status,
          currentPeriodEnd: futureSec,
        },
        now,
      ),
      true,
      `expected ${status} to be gated`,
    );
  }
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "canceled",
        hasEverPaid: true,
        endedAt: null,
        currentPeriodEnd: futureSec,
      },
      now,
    ),
    true,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "canceled",
        hasEverPaid: true,
        endedAt: pastSec,
        currentPeriodEnd: pastSec,
      },
      now,
    ),
    false,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "active",
        cancelAtPeriodEnd: true,
        currentPeriodEnd: pastSec,
      },
      now,
    ),
    false,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "incomplete",
        hasEverPaid: true,
      },
      now,
    ),
    true,
  );
  assert.equal(
    isSubscriptionSeatGated(
      {
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "active",
        cancelAtPeriodEnd: true,
        currentPeriodEnd: pastSec,
        staleReason: "stripe_reconciliation_failed",
      },
      now,
    ),
    true,
  );
  for (const staleCase of [
    {
      subscriptionStatus: "canceled",
      hasEverPaid: true,
      endedAt: pastSec,
      currentPeriodEnd: pastSec,
    },
    {
      subscriptionStatus: "none",
      hasEverPaid: false,
    },
    {
      subscriptionStatus: "incomplete",
      hasEverPaid: false,
    },
    {
      subscriptionStatus: "incomplete_expired",
      hasEverPaid: false,
    },
  ]) {
    assert.equal(
      isSubscriptionSeatGated(
        {
          stripeSubscriptionId: "sub_1",
          ...staleCase,
          staleReason: "stripe_reconciliation_failed",
        },
        now,
      ),
      true,
      `expected stale ${staleCase.subscriptionStatus} to be gated`,
    );
  }
});

test(
  "DynamoAccountStore gates add/remove atomically on subscription state and detects concurrent billing transitions",
  {
    skip: endpoint
      ? false
      : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable local DynamoDB endpoint.",
  },
  async () => {
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = "mar-account-gating-test-" + crypto.randomUUID();
    const putBilling = (data: unknown, version = 0) =>
      client.send(
        new PutItemCommand({
          TableName: table,
          Item: {
            pk: { S: `account/${account.id}` },
            sk: { S: "billing" },
            version: { N: String(version) },
            data: { S: JSON.stringify(data) },
          },
        }),
      );
    let account!: {
      id: string;
      owner: string;
      revision: number;
      createdAt: string;
    };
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
      const store = new DynamoAccountStore(client, table);
      account = (await store.workspace("owner-gate")).account;
      const alice = { id: 101, login: "alice", name: "Alice", email: null };
      const bob = { id: 202, login: "bob", name: "Bob", email: null };

      assert.equal(await store.hasActiveSubscription(account.id), false);
      await store.add(account, alice);
      account = (await store.workspace("owner-gate")).account;

      // Incomplete checkout without payment allows seat edits.
      await putBilling({
        stripeSubscriptionId: "sub_1",
        subscriptionStatus: "incomplete",
        hasEverPaid: false,
      });
      assert.equal(await store.hasActiveSubscription(account.id), false);
      await store.add(account, bob);
      account = (await store.workspace("owner-gate")).account;

      // Active subscription blocks both add and remove.
      await putBilling(
        {
          stripeSubscriptionId: "sub_1",
          subscriptionStatus: "active",
          hasEverPaid: true,
          currentPeriodEnd: Math.floor((Date.now() + 86_400_000) / 1000),
        },
        1,
      );
      assert.equal(await store.hasActiveSubscription(account.id), true);
      await assert.rejects(
        () =>
          store.add(account, {
            id: 303,
            login: "carol",
            name: "Carol",
            email: null,
          }),
        (err: unknown) =>
          err instanceof AccountError &&
          err.status === 409 &&
          err.code === "subscription_active",
      );
      await assert.rejects(
        () => store.remove(account, bob.id),
        (err: unknown) =>
          err instanceof AccountError &&
          err.status === 409 &&
          err.code === "subscription_active",
      );

      // Expired canceled subscription unlocks seat edits again.
      await putBilling(
        {
          stripeSubscriptionId: "sub_1",
          subscriptionStatus: "canceled",
          hasEverPaid: true,
          endedAt: Math.floor((Date.now() - 1000) / 1000),
          currentPeriodEnd: Math.floor((Date.now() - 1000) / 1000),
        },
        2,
      );
      assert.equal(await store.hasActiveSubscription(account.id), false);

      // Concurrent billing version bump between read and TransactWrite triggers account_changed conflict.
      client.middlewareStack.add(
        (next, context) => async (args) => {
          const result = await next(args);
          if (
            context.commandName === "GetItemCommand" &&
            (args.input as { Key?: { sk?: { S?: string } } }).Key?.sk?.S ===
              "billing"
          ) {
            await putBilling(
              {
                stripeSubscriptionId: "sub_1",
                subscriptionStatus: "active",
                hasEverPaid: true,
                currentPeriodEnd: Math.floor((Date.now() + 86_400_000) / 1000),
              },
              3,
            );
          }
          return result;
        },
        { step: "initialize", name: "bumpBillingBeforeTx" },
      );
      try {
        await assert.rejects(
          () => store.remove(account, bob.id),
          (err: unknown) =>
            err instanceof AccountError &&
            err.status === 409 &&
            err.code === "account_changed",
        );
      } finally {
        client.middlewareStack.remove("bumpBillingBeforeTx");
      }
    } finally {
      client.destroy();
    }
  },
);
