import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import {
  CreateTableCommand,
  DynamoDBClient,
  GetItemCommand,
} from "@aws-sdk/client-dynamodb";
import { SESv2Client } from "@aws-sdk/client-sesv2";
import { SSMClient } from "@aws-sdk/client-ssm";
import { LicenseStore, change, type Saved } from "../lib/license-store.ts";
import {
  INCIDENT_PK,
  INCIDENT_SK,
  formatMonitorAlertEmail,
  handler,
  loadSyntheticLicenseKey,
  probeSyntheticLicense,
  resetSyntheticKeyCache,
  runLicenseMaintenance,
  sendMonitorSesAlert,
  type LicenseMonitorAlert,
  type LicenseMonitorIncident,
} from "../scripts/license-maintenance.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;

function memoryIncidentStore() {
  let saved: Saved<LicenseMonitorIncident> | null = null;
  return {
    async getIncident() {
      return saved ? structuredClone(saved) : null;
    },
    async saveIncident(
      next: LicenseMonitorIncident,
      previous: Saved<LicenseMonitorIncident> | null,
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
  const alerts: LicenseMonitorAlert[] = [];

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
    sendAlert: async (alert) => {
      alerts.push(alert);
    },
    now: () => 1_760_000_000_000,
  });

  assert.equal(reconcileCalled, 1);
  assert.equal(probeCalled, 1);
  assert.equal(result.cleanupResult, null);
  assert.deepEqual(result.incident.activeSignals, ["pairing_cleanup_failed"]);
  assert.equal(result.alertSent, "outage");
  assert.equal(alerts.length, 1);
  assert.equal(store.current()?.data.status, "outage");
});

test("runLicenseMaintenance enforces immediate outage alert, 6-hour reminders, and recovery email", async (t) => {
  t.mock.method(console, "error", () => {});
  const store = memoryIncidentStore();
  const alerts: LicenseMonitorAlert[] = [];
  let now = 1_760_000_000_000;
  let healthy = false;

  const run = () =>
    runLicenseMaintenance({
      cleanup: async () => ({ processed: 0, deferred: 0 }),
      reconcile: async () => ({
        checked: 2,
        updated: 0,
        oldestReconciledAgeMs: 120_000,
        failures: [],
      }),
      probeSyntheticLicense: async () =>
        healthy ? { ok: true } : { ok: false, reason: "unexpected_status_503" },
      getIncident: store.getIncident,
      saveIncident: store.saveIncident,
      sendAlert: async (alert) => {
        alerts.push(alert);
      },
      now: () => now,
    });

  // 1. Outage starts at t=0 -> immediate outage email.
  const r1 = await run();
  assert.equal(r1.alertSent, "outage");
  assert.equal(r1.incident.status, "outage");
  assert.equal(r1.incident.startedAt, now);
  assert.equal(r1.incident.firstEmailSentAt, now);
  assert.equal(r1.incident.lastReminderSentAt, now);
  assert.equal(r1.incident.reminderCount, 1);
  assert.equal(r1.incident.consecutiveFailures, 1);

  // 2. +5 min -> still failing, no duplicate alert.
  now += 5 * 60_000;
  const r2 = await run();
  assert.equal(r2.alertSent, null);
  assert.equal(r2.incident.reminderCount, 1);
  assert.equal(r2.incident.consecutiveFailures, 2);

  // 3. +5h55m -> still within 6h window, no alert.
  now += 5 * 3_600_000 + 50 * 60_000;
  const r3 = await run();
  assert.equal(r3.alertSent, null);
  assert.equal(r3.incident.reminderCount, 1);

  // 4. +6h00m -> reminder email fires.
  now += 5 * 60_000;
  const r4 = await run();
  assert.equal(r4.alertSent, "reminder");
  assert.equal(r4.incident.reminderCount, 2);
  assert.equal(r4.incident.firstEmailSentAt, 1_760_000_000_000);
  assert.equal(r4.incident.lastReminderSentAt, now);

  // 5. +6h05m -> recovered -> recovery email fires.
  now += 5 * 60_000;
  healthy = true;
  const r5 = await run();
  assert.equal(r5.alertSent, "recovery");
  assert.equal(r5.incident.status, "healthy");
  assert.equal(r5.incident.lastRecoveredAt, now);
  assert.equal(r5.incident.consecutiveFailures, 0);
  assert.deepEqual(r5.incident.activeSignals, []);

  // 6. +6h10m -> remains healthy, no alert.
  now += 5 * 60_000;
  const r6 = await run();
  assert.equal(r6.alertSent, null);
  assert.equal(alerts.map((a) => a.kind).join(","), "outage,reminder,recovery");
});

test("runLicenseMaintenance retries on SES outage/reminder/recovery failures without losing incident state or leaking secrets", async (t) => {
  const errors: string[] = [];
  t.mock.method(console, "error", (val: unknown) => errors.push(String(val)));
  const store = memoryIncidentStore();
  let now = 1_760_000_000_000;
  let healthy = false;
  let rejectSes = true;
  const sentKinds: string[] = [];

  const run = () =>
    runLicenseMaintenance({
      cleanup: async () => ({ processed: 0, deferred: 0 }),
      reconcile: async () => ({
        checked: 0,
        updated: 0,
        oldestReconciledAgeMs: null,
        failures: [],
      }),
      probeSyntheticLicense: async () =>
        healthy ? { ok: true } : { ok: false, reason: "unexpected_status_503" },
      getIncident: store.getIncident,
      saveIncident: store.saveIncident,
      sendAlert: async (alert) => {
        if (rejectSes) {
          throw new Error("SES secret token sk_live_should_never_log");
        }
        sentKinds.push(alert.kind);
      },
      now: () => now,
    });

  // 1. Outage starts, SES fails -> firstEmailSentAt remains null so next 5m run retries immediately.
  const r1 = await run();
  assert.equal(r1.sesFailed, true);
  assert.equal(r1.alertSent, null);
  assert.equal(r1.incident.firstEmailSentAt, null);
  assert.equal(r1.incident.lastReminderSentAt, null);
  assert.equal(r1.incident.lastAlertError, "Error");
  assert.match(errors.at(-1)!, /license_monitor_ses_alert_failed/);
  assert.doesNotMatch(errors.join("\n"), /sk_live_should_never_log/);

  // 2. +5 min, SES recovers -> outage email retries immediately and succeeds.
  now += 5 * 60_000;
  rejectSes = false;
  const r2 = await run();
  assert.equal(r2.sesFailed, false);
  assert.equal(r2.alertSent, "outage");
  assert.equal(r2.incident.firstEmailSentAt, now);
  assert.equal(r2.incident.lastReminderSentAt, now);
  assert.equal(r2.incident.reminderCount, 1);

  // 3. +6h, reminder SES fails -> lastReminderSentAt stays at r2 timestamp; +5m retries and succeeds.
  now += 6 * 3_600_000;
  rejectSes = true;
  const r3 = await run();
  assert.equal(r3.sesFailed, true);
  assert.equal(r3.incident.lastReminderSentAt, r2.incident.lastReminderSentAt);
  now += 5 * 60_000;
  rejectSes = false;
  const r4 = await run();
  assert.equal(r4.alertSent, "reminder");
  assert.equal(r4.incident.reminderCount, 2);

  // 4. Outage recovers, recovery SES fails -> status="recovering", activeSignals=[]
  now += 5 * 60_000;
  healthy = true;
  rejectSes = true;
  const r5 = await run();
  assert.equal(r5.sesFailed, true);
  assert.equal(r5.incident.status, "recovering");
  assert.deepEqual(r5.incident.activeSignals, []);

  // 5. Outage returns while recovering -> flips back to "outage", preserves original startedAt & firstEmailSentAt.
  now += 5 * 60_000;
  healthy = false;
  rejectSes = false;
  const r6 = await run();
  assert.equal(r6.incident.status, "outage");
  assert.equal(r6.incident.startedAt, 1_760_000_000_000);
  assert.equal(r6.incident.firstEmailSentAt, r2.incident.firstEmailSentAt);

  // 6. Outage recovers and recovery SES fails, then succeeds on next 5m run.
  now += 5 * 60_000;
  healthy = true;
  rejectSes = true;
  const r7 = await run();
  assert.equal(r7.incident.status, "recovering");
  now += 5 * 60_000;
  rejectSes = false;
  const r8 = await run();
  assert.equal(r8.alertSent, "recovery");
  assert.equal(r8.incident.status, "healthy");
  assert.deepEqual(sentKinds, ["outage", "reminder", "recovery"]);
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
    sendAlert: async (alert) => {
      const { subject, text } = formatMonitorAlertEmail(alert);
      assert.match(subject, /outage detected/);
      assert.doesNotMatch(text, /acct-secret/);
    },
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
    sendAlert: async () => {},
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

test("loadSyntheticLicenseKey uses SSM WithDecryption and sendMonitorSesAlert uses maxAttempts=1 without leaking secrets", async () => {
  resetSyntheticKeyCache();
  const ssmCalls: Array<{ Name?: string; WithDecryption?: boolean }> = [];
  const sesMessages: Array<Record<string, unknown>> = [];
  let rejectSes = false;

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
    if (req.url === "/v2/email/outbound-emails") {
      sesMessages.push(body);
      if (rejectSes) {
        res.writeHead(503);
        res.end(JSON.stringify({ message: "SES down" }));
      } else {
        res.end(JSON.stringify({ MessageId: "msg-1" }));
      }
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
  const ses = new SESv2Client({
    endpoint: awsEndpoint,
    region: "us-east-1",
    credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
    maxAttempts: 1,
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

    const alert: LicenseMonitorAlert = {
      kind: "outage",
      incident: {
        status: "outage",
        startedAt: 1_760_000_000_000,
        firstEmailSentAt: null,
        lastReminderSentAt: null,
        lastRecoveredAt: null,
        lastCheckedAt: 1_760_000_000_000,
        reminderCount: 0,
        consecutiveFailures: 1,
        activeSignals: ["synthetic_license_failed"],
        lastAlertError: null,
      },
      cleanupOk: true,
      reconcileSummary: {
        checked: 1,
        updated: 0,
        oldestReconciledAgeMs: 1000,
        failures: [],
      },
      syntheticOk: false,
      syntheticReason: "unexpected_status_503",
      checkedAt: 1_760_000_000_000,
    };
    await sendMonitorSesAlert({
      region: "us-east-1",
      from: "no-reply@multiagentreviewer.com",
      to: "contact@conncastle.com",
      alert,
      sesClient: ses,
    });
    assert.equal(sesMessages.length, 1);
    assert.doesNotMatch(
      JSON.stringify(sesMessages[0]),
      /ak_live_synthetic_probe_key/,
    );

    rejectSes = true;
    await assert.rejects(() =>
      sendMonitorSesAlert({
        region: "us-east-1",
        from: "no-reply@multiagentreviewer.com",
        to: "contact@conncastle.com",
        alert,
        sesClient: ses,
      }),
    );
    assert.equal(
      sesMessages.length,
      2,
      "SES must not retry non-idempotent send",
    );
  } finally {
    ssm.destroy();
    ses.destroy();
    await new Promise<void>((resolve) => awsServer.close(() => resolve()));
  }
});

test(
  "central incident record persists in DynamoDB without expiresAt TTL",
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
      await runLicenseMaintenance({
        cleanup: async () => ({ processed: 0, deferred: 0 }),
        reconcile: async () => ({
          checked: 0,
          updated: 0,
          oldestReconciledAgeMs: null,
          failures: [],
        }),
        probeSyntheticLicense: async () => ({
          ok: false,
          reason: "unexpected_status_503",
        }),
        getIncident: () =>
          store.get<LicenseMonitorIncident>(INCIDENT_PK, INCIDENT_SK),
        saveIncident: (next, previous) =>
          store.save([change(INCIDENT_PK, next, previous, INCIDENT_SK)]),
        sendAlert: async () => {},
        now: () => 1_760_000_000_000,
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
      assert.equal(decoded?.data.status, "outage");
      assert.equal(decoded?.data.reminderCount, 1);
    } finally {
      client.destroy();
    }
  },
);

test("handler re-initializes SESv2Client in-process when AWS_ENDPOINT_URL_SESV2 changes", async (t) => {
  t.mock.method(console, "error", () => {});
  t.mock.method(console, "info", () => {});

  const dynamoServer = createServer(async (req, res) => {
    for await (const _chunk of req) {
      // Drain request body
    }
    res.setHeader("content-type", "application/x-amz-json-1.0");
    res.end("{}");
  });

  let ses1Hits = 0;
  const ses1 = createServer(async (req, res) => {
    for await (const _chunk of req) {
      // Drain request body
    }
    if (req.url === "/v2/email/outbound-emails") {
      ses1Hits++;
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ MessageId: "ses1-msg-1" }));
      return;
    }
    res.writeHead(400);
    res.end("{}");
  });

  let ses2Hits = 0;
  const ses2 = createServer(async (req, res) => {
    for await (const _chunk of req) {
      // Drain request body
    }
    if (req.url === "/v2/email/outbound-emails") {
      ses2Hits++;
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ MessageId: "ses2-msg-1" }));
      return;
    }
    res.writeHead(400);
    res.end("{}");
  });

  dynamoServer.listen(0, "127.0.0.1");
  ses1.listen(0, "127.0.0.1");
  ses2.listen(0, "127.0.0.1");
  await Promise.all([
    once(dynamoServer, "listening"),
    once(ses1, "listening"),
    once(ses2, "listening"),
  ]);

  const dynamoAddr = dynamoServer.address();
  const ses1Addr = ses1.address();
  const ses2Addr = ses2.address();
  assert.ok(dynamoAddr && typeof dynamoAddr !== "string");
  assert.ok(ses1Addr && typeof ses1Addr !== "string");
  assert.ok(ses2Addr && typeof ses2Addr !== "string");

  const envKeys = [
    "MAR_AWS_REGION",
    "MAR_ACCOUNT_TABLE",
    "MAR_ALERT_FROM",
    "MAR_ALERT_TO",
    "MAR_CONTACT_FROM",
    "MAR_CONTACT_TO",
    "MAR_LICENSE_MONITOR_URL",
    "CLERK_SECRET_KEY",
    "MAR_STRIPE_SECRET_KEY",
    "MAR_STRIPE_SECRET_PARAMETER",
    "AWS_ACCESS_KEY_ID",
    "AWS_SECRET_ACCESS_KEY",
    "AWS_SESSION_TOKEN",
    "AWS_EC2_METADATA_DISABLED",
    "AWS_ENDPOINT_URL",
    "AWS_ENDPOINT_URL_DYNAMODB",
    "AWS_ENDPOINT_URL_SESV2",
    "AWS_ENDPOINT_URL_EMAIL",
  ] as const;
  const savedEnv = Object.fromEntries(
    envKeys.map((k) => [k, process.env[k]]),
  ) as Record<(typeof envKeys)[number], string | undefined>;

  try {
    process.env.MAR_AWS_REGION = "us-east-1";
    process.env.MAR_ACCOUNT_TABLE = "mar-test-monitor";
    process.env.MAR_ALERT_FROM = "no-reply@multiagentreviewer.com";
    process.env.MAR_ALERT_TO = "contact@conncastle.com";
    delete process.env.MAR_LICENSE_MONITOR_URL;
    delete process.env.CLERK_SECRET_KEY;
    delete process.env.MAR_STRIPE_SECRET_KEY;
    delete process.env.MAR_STRIPE_SECRET_PARAMETER;
    process.env.AWS_ACCESS_KEY_ID = "synthetic";
    process.env.AWS_SECRET_ACCESS_KEY = "synthetic";
    delete process.env.AWS_SESSION_TOKEN;
    process.env.AWS_EC2_METADATA_DISABLED = "true";
    delete process.env.AWS_ENDPOINT_URL;
    delete process.env.AWS_ENDPOINT_URL_EMAIL;
    process.env.AWS_ENDPOINT_URL_DYNAMODB = `http://127.0.0.1:${dynamoAddr.port}`;
    process.env.AWS_ENDPOINT_URL_SESV2 = `http://127.0.0.1:${ses1Addr.port}`;

    await assert.rejects(
      () => handler(),
      /Licensing maintenance failed; retained jobs will be retried\./,
    );
    assert.equal(ses1Hits, 1);
    assert.equal(ses2Hits, 0);

    process.env.AWS_ENDPOINT_URL_SESV2 = `http://127.0.0.1:${ses2Addr.port}`;
    await assert.rejects(
      () => handler(),
      /Licensing maintenance failed; retained jobs will be retried\./,
    );
    assert.equal(ses1Hits, 1);
    assert.equal(ses2Hits, 1);
  } finally {
    for (const k of envKeys) {
      if (savedEnv[k] === undefined) {
        delete process.env[k];
      } else {
        process.env[k] = savedEnv[k];
      }
    }
    await Promise.all([
      new Promise<void>((resolve) => dynamoServer.close(() => resolve())),
      new Promise<void>((resolve) => ses1.close(() => resolve())),
      new Promise<void>((resolve) => ses2.close(() => resolve())),
    ]);
  }
});
