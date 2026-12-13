import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import {
  CreateTableCommand,
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
} from "@aws-sdk/client-dynamodb";
import { SSMClient } from "@aws-sdk/client-ssm";
import { LicenseStore, change, type Saved } from "../lib/license-store.ts";
import { StripeBillingService } from "../lib/stripe-billing.ts";
import {
  INCIDENT_PK,
  INCIDENT_SK,
  handler,
  loadSyntheticLicenseKey,
  probeSyntheticLicense,
  resetSyntheticKeyCache,
  runLicenseMaintenance,
  type LicenseMonitorIncident,
} from "../scripts/license-maintenance.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;

const legacyRecoveringIncident = {
  status: "recovering" as const,
  startedAt: 1_760_000_000_000,
  lastRecoveredAt: 1_759_999_000_000,
  lastCheckedAt: 1_760_000_900_000,
  consecutiveFailures: 3,
  activeSignals: [],
  firstEmailSentAt: 1_760_000_000_000,
  lastReminderSentAt: 1_760_000_000_000,
  reminderCount: 1,
  lastAlertError: "ServiceUnavailableException",
};

type ReadableIncident =
  LicenseMonitorIncident | typeof legacyRecoveringIncident;

function memoryIncidentStore(initial?: ReadableIncident) {
  let saved: Saved<ReadableIncident> | null = initial
    ? { pk: INCIDENT_PK, sk: INCIDENT_SK, version: 0, data: initial }
    : null;
  return {
    async getIncident() {
      return saved ? structuredClone(saved) : null;
    },
    async saveIncident(
      next: LicenseMonitorIncident,
      previous: Pick<Saved<unknown>, "version"> | null,
    ) {
      assert.equal(saved?.version ?? null, previous?.version ?? null);
      saved = {
        pk: INCIDENT_PK,
        sk: INCIDENT_SK,
        version: (previous?.version ?? -1) + 1,
        data: structuredClone(next),
      };
    },
    current() {
      return saved;
    },
  };
}

test("runLicenseMaintenance runs all three phases independently when cleanup throws AggregateError", async (t) => {
  t.mock.method(console, "error", () => {});
  const store = memoryIncidentStore();
  let reconcileCalled = 0;
  let probeCalled = 0;

  const result = await runLicenseMaintenance({
    cleanup: async () => {
      throw new AggregateError([new Error("key revoke failed")], "cleanup err");
    },
    reconcile: async () => {
      reconcileCalled++;
      return {
        checked: 3,
        updated: 1,
        oldestReconciledAgeMs: 60_000,
        failures: [],
      };
    },
    probeSyntheticLicense: async () => {
      probeCalled++;
      return { ok: true };
    },
    getIncident: store.getIncident,
    saveIncident: store.saveIncident,
    now: () => 1_760_000_000_000,
  });

  assert.equal(reconcileCalled, 1);
  assert.equal(probeCalled, 1);
  assert.equal(result.cleanupResult, null);
  assert.deepEqual(result.incident.activeSignals, ["pairing_cleanup_failed"]);
  assert.equal(store.current()?.data.status, "outage");
});

test("runLicenseMaintenance records sustained outages and recovery", async () => {
  const store = memoryIncidentStore();
  const startedAt = 1_760_000_000_000;
  const recoveredAt = startedAt + 10 * 60_000;
  const signal = "synthetic_license_failed";
  const checks = [
    { now: startedAt, ok: false, failures: 1, lastRecoveredAt: null },
    {
      now: startedAt + 5 * 60_000,
      ok: false,
      failures: 2,
      lastRecoveredAt: null,
    },
    { now: recoveredAt, ok: true, failures: 0, lastRecoveredAt: recoveredAt },
    {
      now: recoveredAt + 5 * 60_000,
      ok: true,
      failures: 0,
      lastRecoveredAt: recoveredAt,
    },
  ];

  for (const { now, ok, failures, lastRecoveredAt } of checks) {
    await runLicenseMaintenance({
      cleanup: async () => ({ processed: 0, deferred: 0 }),
      reconcile: async () => ({
        checked: 2,
        updated: 0,
        oldestReconciledAgeMs: 120_000,
        failures: [],
      }),
      probeSyntheticLicense: async () =>
        ok ? { ok: true } : { ok: false, reason: "unexpected_status_503" },
      getIncident: store.getIncident,
      saveIncident: store.saveIncident,
      now: () => now,
    });

    assert.deepEqual(store.current()?.data, {
      status: ok ? "healthy" : "outage",
      startedAt,
      lastRecoveredAt,
      lastCheckedAt: now,
      consecutiveFailures: failures,
      activeSignals: ok ? [] : [signal],
    });
  }
});

test("runLicenseMaintenance preserves recovery history when the legacy worker was retrying mail", async () => {
  const now = legacyRecoveringIncident.lastCheckedAt + 5 * 60_000;
  for (const ok of [true, false]) {
    const store = memoryIncidentStore(legacyRecoveringIncident);
    await runLicenseMaintenance({
      cleanup: async () => ({ processed: 0, deferred: 0 }),
      reconcile: async () => ({
        checked: 0,
        updated: 0,
        oldestReconciledAgeMs: null,
        failures: [],
      }),
      probeSyntheticLicense: async () =>
        ok ? { ok: true } : { ok: false, reason: "unexpected_status_503" },
      getIncident: store.getIncident,
      saveIncident: store.saveIncident,
      now: () => now,
    });
    assert.deepEqual(store.current()?.data, {
      status: ok ? "healthy" : "outage",
      startedAt: ok ? legacyRecoveringIncident.startedAt : now,
      lastRecoveredAt: legacyRecoveringIncident.lastRecoveredAt,
      lastCheckedAt: now,
      consecutiveFailures: ok ? 0 : 1,
      activeSignals: ok ? [] : ["synthetic_license_failed"],
    });
  }
});

test("handler reports worker health and writes rollback-compatible incidents", async (t) => {
  const original = process.env;
  t.after(() => {
    process.env = original;
  });
  process.env = {
    NODE_ENV: "test",
    MAR_AWS_REGION: "us-east-1",
    MAR_ACCOUNT_TABLE: "monitor-fixture",
    MAR_LICENSE_DELIVERY_KEY: "fixture",
    NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
    CLERK_SECRET_KEY: "sk_test_fixture",
    MAR_STRIPE_PRICE_ID: "price_fixture",
    MAR_STRIPE_SECRET_KEY: "sk_test_fixture",
    MAR_LICENSE_MONITOR_URL: "https://monitor.example",
    MAR_SYNTHETIC_LICENSE_KEY: "ak_fixture_synthetic_key",
    AWS_ENDPOINT_URL_DYNAMODB: "http://127.0.0.1:8001",
    MAR_RECONCILE_ALERT_AGE_MS: "1000",
  };
  const clients: DynamoDBClient[] = [];
  const writes: unknown[] = [];
  t.mock.method(
    DynamoDBClient.prototype,
    "send",
    async function (this: DynamoDBClient, command: unknown) {
      if (command instanceof QueryCommand) return { Items: [] };
      if (command instanceof GetItemCommand) {
        clients.push(this);
        return {};
      }
      assert.ok(command instanceof TransactWriteItemsCommand);
      const data = command.input.TransactItems?.[0]?.Put?.Item?.data?.S;
      assert.ok(data);
      writes.push(JSON.parse(data));
      return {};
    },
  );
  t.mock.method(
    StripeBillingService.prototype,
    "reconcileBillingAccounts",
    async () => ({
      checked: 1,
      updated: 0,
      oldestReconciledAgeMs: 2000,
      failures: [],
    }),
  );
  t.mock.method(globalThis, "fetch", async () =>
    Response.json(
      { account_id: "fixture", use: "commercial", status: "trial_not_started" },
      { headers: { "Cache-Control": "no-store" } },
    ),
  );
  const errorLog = t.mock.method(console, "error", (_message: string) => {});
  const infoLog = t.mock.method(console, "info", (_message: string) => {});

  await assert.rejects(handler, /Licensing maintenance failed/);
  assert.partialDeepStrictEqual(
    JSON.parse(errorLog.mock.calls[0].arguments[0]),
    {
      event: "license_maintenance_failed",
      status: "outage",
      active_signals: ["billing_reconciliation_stale"],
    },
  );
  assert.partialDeepStrictEqual(writes[0], {
    status: "outage",
    firstEmailSentAt: null,
    lastReminderSentAt: null,
    reminderCount: 0,
    lastAlertError: null,
  });

  process.env.AWS_ENDPOINT_URL_DYNAMODB = "http://127.0.0.1:8002";
  process.env.MAR_RECONCILE_STALE_AGE_MS = "3000";
  assert.deepEqual(await handler(), { processed: 0, deferred: 0 });
  assert.partialDeepStrictEqual(
    JSON.parse(infoLog.mock.calls[0].arguments[0]),
    {
      event: "license_maintenance_completed",
      status: "healthy",
      active_signals: [],
    },
  );
  assert.equal(clients.length, 2);
  assert.notEqual(clients[0], clients[1]);
});

test("runLicenseMaintenance detects reconciliation failures, stale age, and thrown reconcile", async (t) => {
  t.mock.method(console, "error", () => {});
  const store = memoryIncidentStore();
  const r1 = await runLicenseMaintenance({
    cleanup: async () => ({ processed: 0, deferred: 0 }),
    reconcile: async () => ({
      checked: 10,
      updated: 2,
      oldestReconciledAgeMs: 45 * 60_000,
      failures: [{ accountId: "acct-secret", errorName: "StripeError" }],
    }),
    probeSyntheticLicense: async () => ({ ok: true }),
    getIncident: store.getIncident,
    saveIncident: store.saveIncident,
    now: () => 1_760_000_000_000,
  });
  assert.deepEqual(r1.incident.activeSignals, [
    "billing_reconciliation_failures",
    "billing_reconciliation_stale",
  ]);

  const store2 = memoryIncidentStore();
  const r2 = await runLicenseMaintenance({
    cleanup: async () => ({ processed: 0, deferred: 0 }),
    reconcile: async () => {
      throw new Error("Stripe down");
    },
    probeSyntheticLicense: async () => ({ ok: true }),
    getIncident: store2.getIncident,
    saveIncident: store2.saveIncident,
    now: () => 1_760_000_000_000,
  });
  assert.deepEqual(r2.incident.activeSignals, [
    "billing_reconciliation_failed",
  ]);
});

test("probeSyntheticLicense validates status, no-store, commercial trial_not_started shape, and expected account_id", async () => {
  let status = 200;
  let cacheControl: string | null = "private, no-store";
  let payload: unknown = {
    account_id: "11111111-1111-4111-8111-111111111111",
    use: "commercial",
    status: "trial_not_started",
  };
  let seenAuth = "";

  const server = createServer((req, res) => {
    seenAuth = req.headers.authorization ?? "";
    assert.equal(req.url, "/api/license");
    const headers: Record<string, string> = {
      "Content-Type": "application/json",
    };
    if (cacheControl !== null) headers["Cache-Control"] = cacheControl;
    res.writeHead(status, headers);
    res.end(typeof payload === "string" ? payload : JSON.stringify(payload));
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const addr = server.address();
  assert.ok(addr && typeof addr !== "string");
  const monitorUrl = `http://127.0.0.1:${addr.port}`;

  try {
    const ok = await probeSyntheticLicense({
      monitorUrl,
      expectedAccountId: "11111111-1111-4111-8111-111111111111",
      getKey: async () => "ak_test_synthetic_monitor_token_12345",
    });
    assert.deepEqual(ok, { ok: true });
    assert.equal(seenAuth, "Bearer ak_test_synthetic_monitor_token_12345");

    // Wrong account_id
    const mismatch = await probeSyntheticLicense({
      monitorUrl,
      expectedAccountId: "22222222-2222-4222-8222-222222222222",
      getKey: async () => "ak_test_synthetic_monitor_token_12345",
    });
    assert.deepEqual(mismatch, { ok: false, reason: "account_mismatch" });

    // Non-trial_not_started or extra fields
    payload = {
      account_id: "11111111-1111-4111-8111-111111111111",
      use: "noncommercial",
      status: "noncommercial",
    };
    assert.deepEqual(
      await probeSyntheticLicense({
        monitorUrl,
        getKey: async () => "ak_test_synthetic_monitor_token_12345",
      }),
      { ok: false, reason: "invalid_license_shape" },
    );

    payload = {
      account_id: "11111111-1111-4111-8111-111111111111",
      use: "commercial",
      status: "trial_not_started",
      extra: true,
    };
    assert.deepEqual(
      await probeSyntheticLicense({
        monitorUrl,
        getKey: async () => "ak_test_synthetic_monitor_token_12345",
      }),
      { ok: false, reason: "invalid_license_shape" },
    );

    // Missing no-store
    payload = {
      account_id: "11111111-1111-4111-8111-111111111111",
      use: "commercial",
      status: "trial_not_started",
    };
    cacheControl = "public, max-age=60";
    assert.deepEqual(
      await probeSyntheticLicense({
        monitorUrl,
        getKey: async () => "ak_test_synthetic_monitor_token_12345",
      }),
      { ok: false, reason: "missing_no_store" },
    );

    // Non-200 status
    cacheControl = "private, no-store";
    status = 503;
    assert.deepEqual(
      await probeSyntheticLicense({
        monitorUrl,
        getKey: async () => "ak_test_synthetic_monitor_token_12345",
      }),
      { ok: false, reason: "unexpected_status_503" },
    );
  } finally {
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test("loadSyntheticLicenseKey uses SSM WithDecryption", async () => {
  resetSyntheticKeyCache();
  const ssmCalls: Array<{ Name?: string; WithDecryption?: boolean }> = [];

  const awsServer = createServer(async (req, res) => {
    const chunks: Buffer[] = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = JSON.parse(Buffer.concat(chunks).toString());
    res.setHeader("content-type", "application/x-amz-json-1.1");
    if (req.headers["x-amz-target"] === "AmazonSSM.GetParameter") {
      ssmCalls.push(body);
      res.end(
        JSON.stringify({
          Parameter: {
            Type: "SecureString",
            Value: "ak_live_synthetic_probe_key_9876543210",
          },
        }),
      );
      return;
    }
    res.writeHead(400);
    res.end("{}");
  });
  awsServer.listen(0, "127.0.0.1");
  await once(awsServer, "listening");
  const addr = awsServer.address();
  assert.ok(addr && typeof addr !== "string");
  const awsEndpoint = `http://127.0.0.1:${addr.port}`;

  const ssm = new SSMClient({
    endpoint: awsEndpoint,
    region: "us-east-1",
    credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
  });
  try {
    const key = await loadSyntheticLicenseKey({
      parameter: "/mar/website/production/synthetic-license-key",
      region: "us-east-1",
      ssmClient: ssm,
    });
    assert.equal(key, "ak_live_synthetic_probe_key_9876543210");
    assert.deepEqual(ssmCalls, [
      {
        Name: "/mar/website/production/synthetic-license-key",
        WithDecryption: true,
      },
    ]);
  } finally {
    ssm.destroy();
    await new Promise<void>((resolve) => awsServer.close(() => resolve()));
  }
});

test(
  "central incident record persists without TTL and recovers from legacy state",
  {
    skip: endpoint
      ? false
      : "Requires a disposable loopback DynamoDB endpoint.",
  },
  async () => {
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = `mar-license-monitor-test-${crypto.randomUUID()}`;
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
      const store = new LicenseStore(client, table);
      const now = legacyRecoveringIncident.lastCheckedAt + 5 * 60_000;
      const legacyIncident = {
        ...legacyRecoveringIncident,
        lastRecoveredAt: null,
      };
      await store.save([
        change(INCIDENT_PK, legacyIncident, null, INCIDENT_SK),
      ]);

      await runLicenseMaintenance({
        cleanup: async () => ({ processed: 0, deferred: 0 }),
        reconcile: async () => ({
          checked: 0,
          updated: 0,
          oldestReconciledAgeMs: null,
          failures: [],
        }),
        probeSyntheticLicense: async () => ({ ok: true }),
        getIncident: () =>
          store.get<LicenseMonitorIncident | typeof legacyIncident>(
            INCIDENT_PK,
            INCIDENT_SK,
          ),
        saveIncident: (next, previous) =>
          store.save([change(INCIDENT_PK, next, previous, INCIDENT_SK)]),
        now: () => now,
      });

      const raw = await client.send(
        new GetItemCommand({
          TableName: table,
          Key: { pk: { S: INCIDENT_PK }, sk: { S: INCIDENT_SK } },
          ConsistentRead: true,
        }),
      );
      assert.ok(raw.Item);
      assert.equal("expiresAt" in raw.Item, false);
      const decoded = await store.get<LicenseMonitorIncident>(
        INCIDENT_PK,
        INCIDENT_SK,
      );
      assert.deepEqual(decoded?.data, {
        status: "healthy",
        startedAt: legacyIncident.startedAt,
        lastRecoveredAt: null,
        lastCheckedAt: now,
        consecutiveFailures: 0,
        activeSignals: [],
      });
    } finally {
      client.destroy();
    }
  },
);
