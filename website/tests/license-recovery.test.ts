import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DynamoDBClient,
  GetItemCommand,
  CreateTableCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  type AttributeValue,
} from "@aws-sdk/client-dynamodb";
import { LicenseStore, change } from "../lib/license-store.ts";
import {
  Licensing,
  hash,
  scopes,
  type BillingLicense,
  type Keys,
  type Delivery,
} from "../lib/licensing.ts";
import { handleLicense } from "../lib/license-http.ts";
import { captureServerConversion } from "../lib/server-analytics.ts";
import { AccountError } from "../lib/account.ts";

// SDK boundary fixture: persistent items and optimistic conditions, with an
// independent fault only when a lease release reaches the database.
function database() {
  const items = new Map<string, Record<string, AttributeValue>>();
  let releaseFailure: Error | undefined;
  const identity = (key: Record<string, AttributeValue>) =>
    `${key.pk.S}/${key.sk.S}`;
  const client = {
    async send(
      command: GetItemCommand | QueryCommand | TransactWriteItemsCommand,
    ) {
      if (command instanceof GetItemCommand)
        return { Item: items.get(identity(command.input.Key!)) };
      if (command instanceof QueryCommand) {
        const pk = command.input.ExpressionAttributeValues![":pk"].S;
        const prefix =
          command.input.ExpressionAttributeValues![":prefix"]?.S ?? "";
        return {
          Items: [...items.values()]
            .filter((v) => v.pk.S === pk && v.sk.S!.startsWith(prefix))
            .sort((a, b) => a.sk.S!.localeCompare(b.sk.S!))
            .slice(0, command.input.Limit),
        };
      }
      const conditional = () =>
        Object.assign(new Error("Conditional conflict"), {
          name: "TransactionCanceledException",
          CancellationReasons: [{ Code: "ConditionalCheckFailed" }],
        });
      for (const item of command.input.TransactItems!) {
        if (item.ConditionCheck) {
          const check = item.ConditionCheck,
            current = items.get(identity(check.Key!));
          if (
            current?.data.S !== check.ExpressionAttributeValues![":data"].S ||
            Number(current?.leaseUntil?.N) <=
              Number(check.ExpressionAttributeValues![":now"].N)
          )
            throw conditional();
          continue;
        }
        const write = item.Put ?? item.Delete!;
        const key = item.Put?.Item ?? item.Delete!.Key!;
        const current = items.get(identity(key!));
        if (
          write.ConditionExpression === "attribute_not_exists(pk)"
            ? current
            : current?.version.N !==
              write.ExpressionAttributeValues?.[":version"].N
        )
          throw conditional();
        if (item.Put?.Item?.leaseUntil?.N === "0" && releaseFailure)
          throw releaseFailure;
      }
      for (const item of command.input.TransactItems!) {
        if (item.Put)
          items.set(identity(item.Put.Item!), structuredClone(item.Put.Item!));
        if (item.Delete) items.delete(identity(item.Delete.Key!));
      }
      return {};
    },
  } as unknown as DynamoDBClient;
  return {
    client,
    items,
    failRelease: (failure?: Error) => {
      releaseFailure = failure;
    },
  };
}

test("lease cleanup failure retains committed result or primary error, logs safe ERROR and remains busy until expiry", async (t) => {
  for (const primaryFails of [false, true]) {
    const db = database();
    let now = Date.parse("2026-10-11T04:00:00Z");
    const store = new LicenseStore(db.client, "fixture", () => now);
    const logs: string[] = [];
    const logger = t.mock.method(console, "error", (value: unknown) =>
      logs.push(String(value)),
    );
    const releaseFailure = Object.assign(
      new Error("private-token-should-not-leak"),
      {
        name: "ProvisionedThroughputExceededException",
        $metadata: { requestId: "fixture-request", httpStatusCode: 400 },
      },
    );
    db.failRelease(releaseFailure);
    const primary = new Error("original operation failed");
    const operation = store.lock(
      "private-installation",
      () => now,
      async () => {
        if (primaryFails) throw primary;
        await store.save([change("committed-license", { connected: true })]);
        return { connected: true };
      },
    );
    if (primaryFails)
      await assert.rejects(
        operation,
        (failure: unknown) => failure === primary,
      );
    else {
      assert.deepEqual(await operation, { connected: true });
      assert.deepEqual((await store.get("committed-license"))?.data, {
        connected: true,
      });
    }
    assert.equal(logs.length, 1);
    const diagnostic = JSON.parse(logs[0]);
    assert.equal(diagnostic.level, "error");
    assert.equal(diagnostic.event, "license_lock_release_failed");
    assert.equal(diagnostic.dependency_request_id, "fixture-request");
    assert.equal(
      diagnostic.lease_expires_at,
      new Date(now + 120_000).toISOString(),
    );
    assert.doesNotMatch(
      logs.join("\n"),
      /private-token|private-installation|original operation failed/,
    );
    let acquired = false;
    await assert.rejects(
      store.lock(
        "private-installation",
        () => now,
        async () => {
          acquired = true;
        },
      ),
      (failure: unknown) =>
        failure instanceof AccountError && failure.code === "connection_busy",
    );
    assert.equal(acquired, false);
    now += 120_001;
    db.failRelease();
    assert.equal(
      await store.lock(
        "private-installation",
        () => now,
        async () => "recovered",
      ),
      "recovered",
    );
    logger.mock.restore();
  }
});

test("trial HTTP boundary accepts bounded skew without extending first or existing trial and retains raw idempotency identity", async (t) => {
  const db = database();
  let now = Date.parse("2026-10-11T04:00:00Z");
  const store = new LicenseStore(db.client, "fixture", () => now);
  let use: "commercial" | "noncommercial" = "commercial";
  const onTrialStarted = t.mock.fn(async () => {});
  const service = new Licensing({
    store,
    onTrialStarted,
    keys: {} as Keys,
    delivery: {} as Delivery,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async (id) => ({
      id,
      owner: "fixture-owner",
      use,
      revision: 0,
      createdAt: new Date(now).toISOString(),
    }),
  });
  const registration = {
    installation: "fixture",
    account: "fixture-account",
    owner: "fixture-owner",
    link: "fixture-link",
    keyId: "fixture-key",
    status: "active" as const,
    license: {
      account_id: "fixture-account",
      use: "commercial",
      status: "trial_not_started",
    },
  };
  const setUse = async (value: "commercial" | "noncommercial") => {
    use = value;
    const before = await store.get("installation/fixture");
    await store.save([
      change(
        "installation/fixture",
        {
          id: "fixture",
          account: "fixture-account",
          owner: "fixture-owner",
          label: "fixture",
          status: "connected",
          use,
        },
        before,
      ),
    ]);
  };
  t.mock.method(service, "authenticate", async () => registration);
  const call = (started: string, operation = crypto.randomUUID()) =>
    handleLicense(
      new Request("https://multiagentreviewer.com/api/license/trial-start", {
        method: "POST",
        headers: {
          "content-type": "application/json",
          authorization: "Bearer synthetic-installation-credential",
          "idempotency-key": operation,
        },
        body: JSON.stringify({ started_at: started }),
      }),
      async () => service,
    );
  await setUse("noncommercial");
  assert.equal((await call(new Date(now).toISOString())).status, 409);
  assert.equal(
    db.items.size,
    1,
    "noncommercial calls must not write trial or operation rows",
  );
  await setUse("commercial");
  for (const invalid of [
    new Date(now + 300_001).toISOString(),
    "2026-02-31T01:00:00Z",
    "not-a-date",
  ])
    assert.equal((await call(invalid)).status, 400);
  assert.equal(
    (await service.license(registration)).status,
    "trial_not_started",
  );
  const original = new Date(now).toISOString(),
    fast = new Date(now + 300_000).toISOString(),
    operation = crypto.randomUUID();
  const started = await call(fast, operation);
  assert.equal(started.status, 200);
  assert.equal(onTrialStarted.mock.callCount(), 1);
  const first = await started.json();
  assert.equal(first.trial_started_at, original);
  assert.equal(Date.parse(first.trial_ends_at), now + 14 * 24 * 60 * 60 * 1000);
  await setUse("noncommercial");
  const rowCount = db.items.size;
  assert.equal((await call(original)).status, 409);
  assert.equal(db.items.size, rowCount);
  await setUse("commercial");
  assert.deepEqual(
    await service.license(registration),
    first,
    "switching use must retain original commercial dates",
  );
  now += 1000;
  assert.deepEqual(
    await (await call(fast, operation)).json(),
    first,
    "replaying the same raw future timestamp must be idempotent after the server clock advances",
  );
  assert.equal((await call(original, operation)).status, 409);
  assert.deepEqual(
    await (await call(new Date(now + 1).toISOString())).json(),
    first,
    "later reports cannot move original trial dates",
  );
  const earlier = new Date(now - 60_000).toISOString();
  const corrected = await (await call(earlier)).json();
  assert.equal(corrected.trial_started_at, earlier);
  assert.equal(
    Date.parse(corrected.trial_ends_at),
    Date.parse(earlier) + 14 * 24 * 60 * 60 * 1000,
  );
  assert.equal(onTrialStarted.mock.callCount(), 1);
});

test("a stale lease release cannot clear a newer owner or mask the original outcome", async (t) => {
  const db = database();
  let now = Date.parse("2026-10-11T04:00:00Z");
  const store = new LicenseStore(db.client, "fixture", () => now);
  const logs: string[] = [];
  t.mock.method(console, "error", (value: unknown) => logs.push(String(value)));
  const result = await store.lock(
    "installation",
    () => now,
    async (lease) => {
      // Another invocation legitimately acquires the expired lease.
      now += 120_001;
      const newer = {
        pk: { S: lease.pk },
        sk: { S: lease.sk },
        version: { N: String(lease.version + 1) },
        data: {
          S: JSON.stringify({ token: "new-owner", until: now + 120_000 }),
        },
        leaseUntil: { N: String(now + 120_000) },
      };
      db.items.set(`${lease.pk}/${lease.sk}`, newer);
      return "original result";
    },
  );
  assert.equal(result, "original result");
  assert.equal(
    (await store.get<{ token: string }>("license-lock/installation"))?.data
      .token,
    "new-owner",
  );
  assert.deepEqual(
    logs,
    [],
    "conditional stale-owner release remains an expected conflict",
  );
  await assert.rejects(
    store.lock(
      "installation",
      () => now,
      async () => "must-not-run",
    ),
    (failure: unknown) =>
      failure instanceof AccountError && failure.code === "connection_busy",
  );
});

test("maintenance keeps failed jobs queued, continues independent expired links, logs ERROR and fails the invocation", async (t) => {
  const db = database(),
    now = Date.parse("2026-10-11T04:00:00Z");
  const store = new LicenseStore(db.client, "fixture", () => now);
  const logs: string[] = [];
  t.mock.method(console, "error", (value: unknown) => logs.push(String(value)));
  const service = new Licensing({
    store,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async () => {
      throw Error("not used");
    },
    delivery: {} as Delivery,
    keys: {
      revoke: async () => {
        throw Object.assign(Error("private-key-failure"), {
          operation: "revoke",
          status: 503,
        });
      },
    } as unknown as Keys,
  });
  const link = {
    id: "expired",
    installation: "expired-installation",
    label: "fixture",
    claimHash: "hash",
    expires: now - 1,
    status: "pending",
  };
  await store.save([
    change(
      "license-maintenance",
      { revoke: "failed-private-key" },
      null,
      "000000000000000/revoke/failed",
    ),
    change(
      "license-maintenance",
      { link: "missing-link" },
      null,
      "000000000000001/link/missing",
    ),
    change(
      "license-maintenance",
      { link: link.id },
      null,
      "000000000000002/link/expired",
    ),
    change("link/expired", link),
    change("installation/expired-installation", {
      id: link.installation,
      status: "pending",
      pending: link.id,
    }),
  ]);
  await assert.rejects(
    service.cleanup(),
    (failure: unknown) =>
      failure instanceof AggregateError && failure.errors.length === 2,
  );
  assert.equal(
    (await store.get<{ status: string }>("link/expired"))?.data.status,
    "expired",
  );
  assert.equal(
    (await store.get<{ pending?: string }>("installation/expired-installation"))
      ?.data.pending,
    undefined,
  );
  assert.equal(
    await store.get("license-maintenance", "000000000000002/link/expired"),
    null,
  );
  const retained = await store.list<{ revoke?: string; link?: string }>(
    "license-maintenance",
  );
  assert.equal(retained.length, 2);
  assert.ok(retained.some((job) => job.data.revoke === "failed-private-key"));
  assert.ok(retained.some((job) => job.data.link === "missing-link"));
  assert.ok(
    retained.every((job) => Number(job.sk.split("/")[0]) === now + 60_000),
  );
  assert.equal(logs.length, 2);
  assert.ok(logs.every((v) => JSON.parse(v).level === "error"));
  assert.ok(logs.every((v) => /^[a-f0-9]{64}$/.test(JSON.parse(v).job_id)));
  assert.doesNotMatch(
    logs.join("\n"),
    /private-key|missing-link|expired-installation/,
  );
});

test("reconnect shows pending delivery without reviving disconnected keys or invalidating connected keys", async () => {
  for (const status of ["disconnected", "connected"] as const) {
    const db = database(),
      now = Date.parse("2026-10-11T04:00:00Z");
    const store = new LicenseStore(db.client, "fixture", () => now);
    const account = {
      id: "account",
      owner: "owner",
      use: "commercial" as const,
      revision: 0,
      createdAt: new Date(now).toISOString(),
    };
    const secret = "synthetic-existing-installation-key",
      keyId = "existing-key";
    const link = {
      id: "reconnect",
      installation: "installation",
      label: "fixture",
      claimHash: "claim",
      expires: now + 60_000,
      status: "pending",
    };
    const service = new Licensing({
      store,
      now: () => now,
      origin: "https://multiagentreviewer.com",
      account: async () => account,
      delivery: {} as Delivery,
      keys: {
        verify: async () => ({
          id: keyId,
          subject: account.owner,
          scopes,
          revoked: false,
          expired: false,
          claims: {
            mar_account_id: account.id,
            mar_installation_id: link.installation,
            mar_link_id: "previous",
          },
        }),
      } as unknown as Keys,
    });
    await store.save([
      change("link/reconnect", link),
      change("installation/installation", {
        id: link.installation,
        label: "fixture",
        use: "commercial",
        createdAt: new Date(now).toISOString(),
        account: account.id,
        owner: account.owner,
        status,
        keyId,
        keyHash: hash(secret),
      }),
      change(`license-key/${hash(secret)}`, {
        installation: link.installation,
        account: account.id,
        owner: account.owner,
        link: "previous",
        keyId,
        status: status === "connected" ? "active" : "disconnected",
      }),
      change(
        "account/account",
        { installation: link.installation },
        null,
        "installation/installation",
      ),
    ]);
    await service.approve(link.id, account, false);
    assert.equal(
      (await service.installations(account))[0].status,
      status === "connected" ? "connected" : "pending",
    );
    if (status === "disconnected")
      await assert.rejects(
        service.authenticate(secret),
        (failure: unknown) =>
          failure instanceof AccountError &&
          failure.code === "installation_disconnected",
      );
    else
      assert.equal(
        (await service.authenticate(secret)).license.status,
        "trial_not_started",
      );
  }
});

for (const realDatabase of [false, true]) {
  test(
    `maintenance rotates more than 50 permanent failures so later due work completes (${realDatabase ? "real DynamoDB" : "SDK fixture"})`,
    {
      skip:
        realDatabase && !process.env.MAR_TEST_DYNAMODB_ENDPOINT
          ? "Requires a disposable loopback DynamoDB endpoint."
          : false,
    },
    async (t) => {
      const now = Date.now();
      let store: LicenseStore;
      if (realDatabase) {
        const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT!;
        assert.ok(
          ["localhost", "127.0.0.1", "[::1]"].includes(
            new URL(endpoint).hostname,
          ),
        );
        const client = new DynamoDBClient({
          endpoint,
          region: "us-east-1",
          credentials: {
            accessKeyId: "synthetic",
            secretAccessKey: "synthetic",
          },
          maxAttempts: 2,
        });
        t.after(() => client.destroy());
        const table = `mar-maintenance-fairness-${crypto.randomUUID()}`;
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
        store = new LicenseStore(client, table, () => now);
      } else store = new LicenseStore(database().client, "fixture", () => now);
      const logs: string[] = [];
      t.mock.method(console, "error", (v: unknown) => logs.push(String(v)));
      let attempts = 0;
      const service = new Licensing({
        store,
        now: () => now,
        origin: "https://multiagentreviewer.com",
        account: async () => {
          throw Error("not used");
        },
        delivery: {} as Delivery,
        keys: {
          revoke: async () => {
            attempts++;
            throw Error("synthetic persistent revoke failure");
          },
        } as unknown as Keys,
      });
      const link = {
        id: "independent-expired",
        installation: "independent-installation",
        label: "fixture",
        claimHash: "hash",
        expires: now - 1,
        status: "pending",
      };
      await store.save([
        ...Array.from({ length: 51 }, (_, i) =>
          change(
            "license-maintenance",
            { revoke: `failed-${i}` },
            null,
            `000000000000000/revoke/${String(i).padStart(3, "0")}`,
          ),
        ),
        change("link/independent-expired", link),
        change("installation/independent-installation", {
          id: link.installation,
          status: "pending",
          pending: link.id,
        }),
        change(
          "license-maintenance",
          { link: link.id },
          null,
          `${String(now - 1).padStart(15, "0")}/${link.id}`,
        ),
      ]);
      await assert.rejects(
        service.cleanup(),
        (failure: unknown) =>
          failure instanceof AggregateError && failure.errors.length === 50,
      );
      assert.equal(
        (await store.get<{ status: string }>("link/independent-expired"))?.data
          .status,
        "pending",
      );
      await assert.rejects(
        service.cleanup(),
        (failure: unknown) =>
          failure instanceof AggregateError && failure.errors.length === 1,
      );
      assert.equal(
        (await store.get<{ status: string }>("link/independent-expired"))?.data
          .status,
        "expired",
      );
      const retained = await store.list<{ revoke: string }>(
        "license-maintenance",
      );
      assert.equal(retained.length, 51, "every failed job remains durable");
      assert.equal(new Set(retained.map((job) => job.data.revoke)).size, 51);
      assert.ok(
        retained.every((job) => Number(job.sk.split("/")[0]) === now + 60_000),
      );
      assert.equal(attempts, 51);
      assert.deepEqual(
        await service.cleanup(),
        { processed: 0, deferred: 0 },
        "future retries must not be executed early",
      );
      assert.equal(attempts, 51);
      assert.equal(logs.length, 51);
    },
  );
}

test("slow failed and busy maintenance jobs rotate without starving independent work", async (t) => {
  let now = Date.parse("2026-10-11T04:00:00Z");
  t.mock.method(Date, "now", () => now);
  t.mock.method(console, "error", () => {});
  const store = new LicenseStore(database().client, "fixture", () => now);
  const service = new Licensing({
    store,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async () => {
      throw Error("not used");
    },
    delivery: {} as Delivery,
    keys: {
      revoke: async () => {
        now += 12_000;
        throw Error("synthetic twelve-second revoke failure");
      },
    } as unknown as Keys,
  });
  await store.save([
    change(
      "license-maintenance",
      { revoke: "slow-one" },
      null,
      "000000000000000/revoke/1",
    ),
    change(
      "license-maintenance",
      { revoke: "slow-two" },
      null,
      "000000000000000/revoke/2",
    ),
    ...["busy", "available"].flatMap((id) => [
      change(`link/${id}`, {
        id,
        installation: id,
        label: "fixture",
        claimHash: "hash",
        expires: now - 1,
        status: "pending",
      }),
      change(`installation/${id}`, { id, status: "pending", pending: id }),
      change(
        "license-maintenance",
        { link: id },
        null,
        `${String(now - 1).padStart(15, "0")}/${id === "busy" ? "0" : "1"}`,
      ),
    ]),
  ]);
  await store.lock(
    "busy",
    () => now,
    async () => {
      const start = now;
      await assert.rejects(
        service.cleanup(),
        (failure: unknown) =>
          failure instanceof AggregateError && failure.errors.length === 2,
      );
      assert.equal(
        now - start,
        24_000,
        "the bounded batch must stop before attempting another twelve-second job",
      );
      assert.equal(
        (await store.get<{ status: string }>("link/available"))?.data.status,
        "pending",
      );
      assert.deepEqual(await service.cleanup(), { processed: 1, deferred: 1 });
      assert.equal(
        (await store.get<{ status: string }>("link/available"))?.data.status,
        "expired",
      );
      assert.equal(
        (await store.get<{ status: string }>("link/busy"))?.data.status,
        "pending",
      );
    },
  );
  const retained = await store.list<{ link?: string; revoke?: string }>(
    "license-maintenance",
  );
  assert.equal(retained.length, 3);
  assert.ok(retained.every((job) => Number(job.sk.split("/")[0]) > now));
});

test("failed atomic maintenance rotation retains the original job and launches no external work", async (t) => {
  const db = database(),
    now = Date.now();
  const store = new LicenseStore(db.client, "fixture", () => now);
  await store.save([
    change(
      "license-maintenance",
      { revoke: "queued-key" },
      null,
      "000000000000000/revoke/queued",
    ),
  ]);
  const send = db.client.send.bind(db.client);
  t.mock.method(db.client, "send", async (command: any) => {
    if (command instanceof TransactWriteItemsCommand)
      throw Error("synthetic queue write outage");
    return send(command);
  });
  t.mock.method(console, "error", () => {});
  let attempts = 0;
  const service = new Licensing({
    store,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async () => {
      throw Error("not used");
    },
    delivery: {} as Delivery,
    keys: {
      revoke: async () => {
        attempts++;
      },
    } as unknown as Keys,
  });
  await assert.rejects(service.cleanup(), AggregateError);
  assert.equal(attempts, 0);
  assert.equal((await store.list("license-maintenance")).length, 1);
  assert.ok(
    await store.get("license-maintenance", "000000000000000/revoke/queued"),
  );
});

test("partial slow link cleanup resumes from authoritative revoked-key state without repeating work", async (t) => {
  let now = Date.parse("2026-10-11T04:00:00Z");
  t.mock.method(Date, "now", () => now);
  const store = new LicenseStore(database().client, "fixture", () => now);
  const link = {
    id: "partial",
    installation: "partial-installation",
    label: "fixture",
    claimHash: "hash",
    owner: "fixture-owner",
    account: "fixture-account",
    expires: now - 1,
    status: "ready",
  };
  const keys = Array.from({ length: 5 }, (_, i) => ({
    id: `key-${i}`,
    subject: link.owner,
    scopes,
    claims: {
      mar_link_id: link.id,
      mar_installation_id: link.installation,
      mar_account_id: link.account,
    },
    revoked: false,
    expired: false,
  }));
  const revoked: string[] = [];
  const service = new Licensing({
    store,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async () => {
      throw Error("not used");
    },
    delivery: {} as Delivery,
    keys: {
      list: async () => keys,
      revoke: async (id: string) => {
        now += 12_000;
        revoked.push(id);
        keys.find((key) => key.id === id)!.revoked = true;
      },
    } as unknown as Keys,
  });
  await store.save([
    change("link/partial", link),
    change("installation/partial-installation", {
      id: link.installation,
      status: "pending",
      pending: link.id,
    }),
    change(
      "license-maintenance",
      { link: link.id },
      null,
      "000000000000000/partial",
    ),
  ]);
  for (let attempt = 0; attempt < 3; attempt++) {
    const result = await service.cleanup();
    assert.deepEqual(
      result,
      attempt === 2
        ? { processed: 1, deferred: 0 }
        : { processed: 0, deferred: 1 },
    );
    if (attempt !== 2) {
      const retained = await store.list("license-maintenance");
      assert.equal(retained.length, 1);
      assert.ok(Number(retained[0].sk.split("/")[0]) > now);
      now += 60_001;
    }
  }
  assert.deepEqual(
    revoked,
    keys.map((key) => key.id),
    "previously revoked keys must not consume subsequent batches",
  );
  assert.equal(
    (await store.get<{ status: string }>("link/partial"))?.data.status,
    "expired",
  );
  assert.equal((await store.list("license-maintenance")).length, 0);
});

test("GET /api/license and POST /api/license/trial-start cover all 8 license states and billing validation", async (t) => {
  t.mock.method(console, "error", () => {});
  let now = Date.parse("2026-10-11T04:00:00Z");
  const store = new LicenseStore(database().client, "fixture", () => now);
  const accountId = "11111111-1111-4111-8111-111111111111";
  const ownerId = "owner-1";
  const secret = "mar_key_fixture_secret";
  const installationId = "22222222-2222-4222-8222-222222222222";
  const linkId = "33333333-3333-4333-8333-333333333333";
  const keyId = "key-fixture";
  const key = {
    id: keyId,
    subject: ownerId,
    scopes: [...scopes],
    claims: {
      mar_link_id: linkId,
      mar_installation_id: installationId,
      mar_account_id: accountId,
    },
    revoked: false,
    expired: false,
  };
  let installationUse: "commercial" | "noncommercial" = "commercial";
  const seedInstallation = async (use: "commercial" | "noncommercial") => {
    installationUse = use;
    const existing = await store.get(`installation/${installationId}`);
    await store.save([
      change(
        `installation/${installationId}`,
        {
          id: installationId,
          label: "Fixture",
          account: accountId,
          owner: ownerId,
          status: "connected",
          use,
          createdAt: "2026-10-10T00:00:00Z",
          keyId,
          keyHash: hash(secret),
        },
        existing,
      ),
    ]);
  };
  await seedInstallation("commercial");
  await store.save([
    change(`license-key/${hash(secret)}`, {
      installation: installationId,
      account: accountId,
      owner: ownerId,
      link: linkId,
      keyId,
      status: "active",
    }),
  ]);

  let billingCalls = 0;
  let billingImpl: (id: string) => Promise<BillingLicense | null> = async () =>
    null;

  const original = process.env;
  t.after(() => (process.env = original));
  process.env = { ...original, MAR_ANALYTICS_ENABLED: "true" };
  const post = t.mock.method(globalThis, "fetch", async () => {
    throw new Error("posthog down");
  });

  const service = new Licensing({
    store,
    now: () => now,
    origin: "https://multiagentreviewer.com",
    account: async (id) => ({
      id,
      owner: ownerId,
      email: "owner@example.com",
      revision: 0,
      createdAt: "2026-10-10T00:00:00Z",
    }),
    billing: async (id) => {
      billingCalls++;
      return billingImpl(id);
    },
    onTrialStarted: (id) =>
      captureServerConversion("commercial_trial_started", id, async () => ({
        utm_source: "hn",
        landing_path: "/lp/launch",
      })),
    delivery: {} as Delivery,
    keys: {
      verify: async (token: string) => {
        if (token !== secret) throw Error("bad token");
        return key;
      },
      get: async (id: string) => (id === keyId ? key : null),
    } as unknown as Keys,
  });

  const callLicense = () =>
    handleLicense(
      new Request("https://multiagentreviewer.com/api/license", {
        method: "GET",
        headers: { authorization: `Bearer ${secret}` },
      }),
      async () => service,
    );

  const callTrialStart = (operationId: string, startedAt: string) =>
    handleLicense(
      new Request("https://multiagentreviewer.com/api/license/trial-start", {
        method: "POST",
        headers: {
          authorization: `Bearer ${secret}`,
          "content-type": "application/json",
          "idempotency-key": operationId,
        },
        body: JSON.stringify({ started_at: startedAt }),
      }),
      async () => service,
    );

  // 1. noncommercial skips billing
  await seedInstallation("noncommercial");
  billingImpl = async () => ({
    status: "paid",
    paid_through: "2026-11-09T12:00:00Z",
    licensed_github_ids: [583231],
  });
  let res = await callLicense();
  assert.equal(res.status, 200);
  let body = await res.json();
  assert.equal(billingCalls, 0);
  assert.deepEqual(Object.keys(body).sort(), ["account_id", "status", "use"]);
  assert.deepEqual(body, {
    account_id: accountId,
    use: "noncommercial",
    status: "noncommercial",
  });

  // 2. commercial with billing returning null -> trial_not_started -> trial_active -> trial_expired
  await seedInstallation("commercial");
  billingImpl = async () => null;
  res = await callLicense();
  assert.equal(res.status, 200);
  body = await res.json();
  assert.deepEqual(Object.keys(body).sort(), ["account_id", "status", "use"]);
  assert.deepEqual(body, {
    account_id: accountId,
    use: "commercial",
    status: "trial_not_started",
  });

  res = await callTrialStart(
    "44444444-4444-4444-8444-444444444444",
    "2026-10-11T04:00:00Z",
  );
  assert.equal(res.status, 200);
  body = await res.json();
  assert.deepEqual(Object.keys(body).sort(), [
    "account_id",
    "status",
    "trial_ends_at",
    "trial_started_at",
    "use",
  ]);
  assert.deepEqual(body, {
    account_id: accountId,
    use: "commercial",
    status: "trial_active",
    trial_started_at: "2026-10-11T04:00:00.000Z",
    trial_ends_at: "2026-10-25T04:00:00.000Z",
  });
  const event = JSON.parse(String(post.mock.calls[0].arguments[1]?.body));
  assert.equal(event.event, "commercial_trial_started");
  assert.equal(event.distinct_id, accountId);
  assert.equal(event.properties.$process_person_profile, false);
  assert.equal(event.properties.product, "mar");
  assert.equal(event.properties.utm_source, "hn");

  now = Date.parse("2026-10-25T04:00:01Z");
  res = await callLicense();
  assert.equal(res.status, 200);
  body = await res.json();
  assert.deepEqual(Object.keys(body).sort(), [
    "account_id",
    "status",
    "trial_ends_at",
    "trial_started_at",
    "use",
  ]);
  assert.equal(body.status, "trial_expired");

  // 3. All 4 billing states emit exact minimal keys
  const billingCases: Array<{
    input: BillingLicense;
    expectedKeys: string[];
    expectedBody: Record<string, unknown>;
  }> = [
    {
      input: {
        status: "paid",
        paid_through: "2026-11-09T12:00:00Z",
        licensed_github_ids: [583231, 100001],
      },
      expectedKeys: [
        "account_id",
        "licensed_github_ids",
        "paid_through",
        "status",
        "use",
      ],
      expectedBody: {
        account_id: accountId,
        use: "commercial",
        status: "paid",
        paid_through: "2026-11-09T12:00:00Z",
        licensed_github_ids: [583231, 100001],
      },
    },
    {
      input: {
        status: "payment_recovery",
        recovery_ends_at: "2026-11-23T12:00:00Z",
        licensed_github_ids: [583231],
      },
      expectedKeys: [
        "account_id",
        "licensed_github_ids",
        "recovery_ends_at",
        "status",
        "use",
      ],
      expectedBody: {
        account_id: accountId,
        use: "commercial",
        status: "payment_recovery",
        recovery_ends_at: "2026-11-23T12:00:00Z",
        licensed_github_ids: [583231],
      },
    },
    {
      input: {
        status: "payment_paused",
        recovery_ends_at: "2026-11-23T12:00:00Z",
      },
      expectedKeys: ["account_id", "recovery_ends_at", "status", "use"],
      expectedBody: {
        account_id: accountId,
        use: "commercial",
        status: "payment_paused",
        recovery_ends_at: "2026-11-23T12:00:00Z",
      },
    },
    {
      input: {
        status: "subscription_expired",
        paid_through: "2026-11-09T12:00:00Z",
      },
      expectedKeys: ["account_id", "paid_through", "status", "use"],
      expectedBody: {
        account_id: accountId,
        use: "commercial",
        status: "subscription_expired",
        paid_through: "2026-11-09T12:00:00Z",
      },
    },
  ];
  for (const tc of billingCases) {
    billingImpl = async () => tc.input;
    res = await callLicense();
    assert.equal(res.status, 200);
    body = await res.json();
    assert.deepEqual(Object.keys(body).sort(), tc.expectedKeys);
    assert.deepEqual(body, tc.expectedBody);
  }

  // 4. POST /api/license/trial-start succeeds when billing returns paid
  // A delayed first trial request after payment must not emit a conversion.
  await store.save([
    change(`trial/${accountId}`, null, await store.get(`trial/${accountId}`)),
  ]);
  billingImpl = async () => ({
    status: "paid",
    paid_through: "2026-11-09T12:00:00Z",
    licensed_github_ids: [583231],
  });
  res = await callTrialStart(
    "55555555-5555-4555-8555-555555555555",
    "2026-10-12T04:00:00Z",
  );
  assert.equal(res.status, 200);
  body = await res.json();
  assert.equal(body.status, "paid");
  assert.equal(post.mock.callCount(), 1);

  // 5. billing throwing -> 503 licensing_unavailable
  billingImpl = async () => {
    throw new Error("billing outage");
  };
  res = await callLicense();
  assert.equal(res.status, 503);
  assert.equal((await res.json()).error, "licensing_unavailable");

  // 6. invalid billing fields -> 503 licensing_unavailable
  const invalidPayloads: BillingLicense[] = [
    {
      status: "paid",
      paid_through: "not-a-timestamp",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-02-31T12:00:00Z",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-02-29T12:00:00Z",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-04-31T12:00:00Z",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-02-28T24:00:00Z",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-11-09T12:00:00+25:00",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-11-09T12:00:00Z",
      licensed_github_ids: [0],
    },
    {
      status: "paid",
      paid_through: "2026-11-09T12:00:00Z",
      licensed_github_ids: [-5],
    },
    {
      status: "paid",
      paid_through: "2026-11-09T12:00:00Z",
      licensed_github_ids: [42, 42],
    },
    {
      status: "payment_paused",
      recovery_ends_at: "2026-11-23",
    },
  ];
  for (const invalidPayload of invalidPayloads) {
    billingImpl = async () => invalidPayload;
    res = await callLicense();
    assert.equal(res.status, 503);
    assert.equal((await res.json()).error, "licensing_unavailable");
  }

  // 7. valid leap-day and non-UTC RFC 3339 offset timestamps succeed -> 200
  const validTimestampPayloads: BillingLicense[] = [
    {
      status: "paid",
      paid_through: "2024-02-29T12:00:00Z",
      licensed_github_ids: [1],
    },
    {
      status: "paid",
      paid_through: "2026-11-09T12:00:00+05:30",
      licensed_github_ids: [1],
    },
  ];
  for (const validPayload of validTimestampPayloads) {
    billingImpl = async () => validPayload;
    res = await callLicense();
    assert.equal(res.status, 200);
    body = await res.json();
    assert.deepEqual(body, {
      account_id: accountId,
      use: "commercial",
      ...validPayload,
    });
  }
  assert.ok(installationUse === "commercial");
});
