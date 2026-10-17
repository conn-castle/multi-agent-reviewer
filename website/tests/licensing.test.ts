import assert from "node:assert/strict";
import { test } from "node:test";
import { DynamoDBClient, CreateTableCommand } from "@aws-sdk/client-dynamodb";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { LicenseStore } from "../lib/license-store.ts";
import {
  Licensing,
  scopes,
  hash,
  type ProviderKey,
  type Keys,
  type Link,
} from "../lib/licensing.ts";
import { handleLicense, handleConnect, safely } from "../lib/license-http.ts";
import { AccountError } from "../lib/account.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
test(
  "linking and licensing public boundaries: explicit approval, private delivery, retries, reconnect, account isolation, trials and cleanup",
  {
    skip: endpoint
      ? false
      : "Requires a disposable loopback DynamoDB endpoint.",
  },
  async (t) => {
    assert.ok(
      ["localhost", "127.0.0.1", "[::1]"].includes(new URL(endpoint!).hostname),
    );
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = `mar-licensing-test-${crypto.randomUUID()}`;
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
    const accounts = new DynamoAccountStore(client, table);
    let now = Date.now(),
      brokenVerify = false,
      brokenAccount = false,
      droppedCreate = false;
    let creates = 0;
    const issued = new Map<string, ProviderKey & { expires: number | null }>();
    const keys: Keys = {
      async create(link: Link) {
        creates++;
        const key = {
          id: crypto.randomUUID(),
          subject: link.owner!,
          scopes: [...scopes],
          claims: {
            mar_account_id: link.account,
            mar_installation_id: link.installation,
            mar_link_id: link.id,
          },
          revoked: false,
          expired: false,
          secret: "ak_test_" + crypto.randomUUID().replaceAll("-", ""),
          expires: null,
        };
        issued.set(key.id, key);
        if (droppedCreate) throw new Error("The creation response was lost.");
        return key;
      },
      async verify(secret) {
        if (brokenVerify)
          throw new Error(
            "Feature is disabled or verification is unavailable.",
          );
        const key = [...issued.values()].find((key) => key.secret === secret);
        if (!key || key.revoked || (key.expires && key.expires <= now))
          throw new Error("Invalid key.");
        return key;
      },
      async get(id) {
        const key = issued.get(id);
        return key
          ? { ...key, expired: Boolean(key.expires && key.expires <= now) }
          : null;
      },
      async list(owner) {
        return [...issued.values()].filter((key) => key.subject === owner);
      },
      async revoke(id) {
        const key = issued.get(id);
        if (key) key.revoked = true;
      },
    };
    const store = new LicenseStore(client, table, () => now);
    const service = new Licensing({
      store,
      keys,
      delivery: {
        async encrypt(secret) {
          return `encrypted:${secret}`;
        },
        async decrypt(value) {
          return value.slice("encrypted:".length);
        },
      },
      account: async (id) => {
        if (brokenAccount) throw new Error("Account storage unavailable.");
        return accounts.account(id);
      },
      now: () => now,
      origin: "https://multiagentreviewer.com",
    });
    const origin = "https://multiagentreviewer.com";
    const request = (
      path: string,
      method = "GET",
      value?: unknown,
      credential?: string,
      headers: Record<string, string> = {},
    ) =>
      new Request(origin + path, {
        method,
        ...(value === undefined ? {} : { body: JSON.stringify(value) }),
        headers: {
          origin,
          "content-type": "application/json",
          "x-forwarded-for": "forged, 203.0.113.12",
          ...(credential ? { authorization: `Bearer ${credential}` } : {}),
          ...headers,
        },
      });
    const call = (
      path: string,
      method = "GET",
      value?: unknown,
      credential?: string,
      headers?: Record<string, string>,
    ) =>
      handleLicense(
        request(path, method, value, credential, headers),
        async () => service,
      );
    const ownerA = (await accounts.workspace("owner-a")).account;
    let accountA = (await accounts.workspace("owner-a")).account;
    const ownerB = (await accounts.workspace("owner-b")).account;
    const accountB = (await accounts.workspace("owner-b")).account;
    const installation = crypto.randomUUID();
    type Attempt = {
      link_id: string;
      claim_secret: string;
      approval_url: string;
    };
    const create = async (id = installation) => {
      const response = await call("/api/installation-links", "POST", {
        installation_id: id,
        label: "QA installation",
      });
      assert.equal(response.status, 201);
      return (await response.json()) as Attempt;
    };
    const approve = async (attempt: Attempt, account = accountA) => {
      const code = new URL(attempt.approval_url).searchParams.get("code");
      const binding = await safely("browser_connection", () =>
        handleConnect(
          request("/api/connect", "POST", { code }),
          service,
          account,
        ),
      );
      assert.equal(binding.status, 200);
      assert.ok(
        !JSON.stringify(await binding.clone().json()).includes(
          attempt.claim_secret,
        ),
      );
      const preview = await binding.clone().json();
      const cookie = binding.headers.get("set-cookie")!.split(";")[0];
      return {
        cookie,
        response: await safely("browser_connection", () =>
          handleConnect(
            request(
              "/api/connect/approve",
              "POST",
              {
                link_id: attempt.link_id,
                ...(preview.use ? {} : { use: "commercial", confirmed: true }),
              },
              undefined,
              { cookie },
            ),
            service,
            account,
          ),
        ),
      };
    };
    const claim = async (attempt: Attempt) => {
      now += 2001;
      return call(
        `/api/installation-links/${attempt.link_id}/claim`,
        "POST",
        undefined,
        attempt.claim_secret,
      );
    };
    let attempt: Attempt, firstKey: string;
    try {
      await t.test(
        "opening and binding the code approve nothing; private claim requires its separate secret",
        async () => {
          attempt = await create();
          assert.equal((await claim(attempt)).status, 202);
          assert.equal(creates, 0);
          const code = new URL(attempt.approval_url).searchParams.get("code");
          const bound = await handleConnect(
            request("/api/connect", "POST", { code }),
            service,
            accountA,
          );
          assert.equal(bound.status, 200);
          assert.equal(creates, 0);
          assert.equal(
            (
              await call(
                `/api/installation-links/${attempt.link_id}/claim`,
                "POST",
                undefined,
                "wrong-private-secret-is-long-enough",
              )
            ).status,
            401,
          );
          const foreignOrigin = await safely("browser_connection", () =>
            handleConnect(
              request("/api/connect", "POST", { code }, undefined, {
                origin: "https://attacker.example",
              }),
              service,
              accountA,
            ),
          );
          assert.equal(foreignOrigin.status, 403);
          assert.equal(
            (
              await safely("browser_connection", () =>
                handleConnect(
                  request("/api/connect/approve", "POST", {}),
                  service,
                  accountA,
                ),
              )
            ).status,
            403,
          );
        },
      );
      await t.test(
        "approval and decline require the request displayed in that tab",
        async () => {
          const first = await create(crypto.randomUUID());
          const second = await create(crypto.randomUUID());
          const code = new URL(second.approval_url).searchParams.get("code");
          const bound = await handleConnect(
            request("/api/connect", "POST", { code }),
            service,
            accountA,
          );
          const cookie = bound.headers.get("set-cookie")!.split(";")[0];
          for (const action of ["approve", "deny"]) {
            // A tab showing the first request now shares the cookie written
            // by the second tab. Neither action may target that other request.
            const missing = await safely("browser_connection", () =>
              handleConnect(
                request(`/api/connect/${action}`, "POST", {}, undefined, {
                  cookie,
                }),
                service,
                accountA,
              ),
            );
            assert.equal(missing.status, 400);
            const stale = await safely("browser_connection", () =>
              handleConnect(
                request(
                  `/api/connect/${action}`,
                  "POST",
                  { link_id: first.link_id },
                  undefined,
                  { cookie },
                ),
                service,
                accountA,
              ),
            );
            assert.equal(stale.status, 409);
            assert.equal((await stale.json()).error, "approval_changed");
            assert.equal(
              (await service.link(first.link_id)).data.status,
              "pending",
            );
            assert.equal(
              (await service.link(second.link_id)).data.status,
              "pending",
            );
          }
          const current = await safely("browser_connection", () =>
            handleConnect(
              request(
                "/api/connect/approve",
                "POST",
                { link_id: second.link_id, use: "commercial", confirmed: true },
                undefined,
                { cookie },
              ),
              service,
              accountA,
            ),
          );
          assert.equal(current.status, 200);
          assert.equal(
            (await service.link(first.link_id)).data.status,
            "pending",
          );
          assert.equal(
            (await service.link(second.link_id)).data.status,
            "approved",
          );
        },
      );
      await t.test(
        "lost claim response returns the identical key; first license retires encrypted delivery",
        async () => {
          assert.equal((await approve(attempt)).response.status, 200);
          const delivered = await claim(attempt);
          assert.equal(delivered.status, 200);
          firstKey = (await delivered.json()).installation_key;
          const repeated = await claim(attempt);
          assert.equal((await repeated.json()).installation_key, firstKey);
          assert.equal(creates, 1);
          assert.equal(
            (
              await call(
                `/api/installation-links/${attempt.link_id}/claim`,
                "POST",
                undefined,
                attempt.claim_secret,
              )
            ).status,
            429,
          );
          const license = await call(
            "/api/license",
            "GET",
            undefined,
            firstKey,
          );
          assert.equal(license.status, 200);
          assert.equal((await license.json()).status, "trial_not_started");
          const saved = await store.get<Link>(`link/${attempt.link_id}`);
          assert.equal(saved!.data.status, "delivered");
          assert.equal(saved!.data.encryptedKey, undefined);
          assert.equal((await claim(attempt)).status, 410);
          assert.ok(
            !JSON.stringify(await service.installations(accountA)).includes(
              firstKey,
            ),
          );
        },
      );
      await t.test(
        "active license checks succeed concurrently and while a connection update holds the lock",
        async () => {
          const check = () => call("/api/license", "GET", undefined, firstKey);
          const concurrent = await Promise.all([check(), check(), check()]);
          for (const response of concurrent) assert.equal(response.status, 200);
          await store.lock(
            installation,
            () => now,
            async () => {
              assert.equal((await check()).status, 200);
            },
          );
        },
      );
      await t.test(
        "unregistered keys and sessions fail; a registered key verification outage remains 503",
        async () => {
          assert.equal(
            (
              await call(
                "/api/license",
                "GET",
                undefined,
                "unregistered-long-key-material",
              )
            ).status,
            401,
          );
          assert.equal((await call("/api/license")).status, 401);
          brokenVerify = true;
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            503,
          );
          brokenVerify = false;
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            200,
          );
        },
      );
      await t.test(
        "bad trial input and unrelated metadata are rejected before any trial; simultaneous reports preserve the earliest start",
        async () => {
          for (const value of [
            { started_at: "2026-02-31T01:00:00Z" },
            { started_at: new Date(now + 300_001).toISOString() },
            {
              started_at: new Date(now).toISOString(),
              repository: "must-not-be-sent",
            },
          ]) {
            assert.equal(
              (
                await call(
                  "/api/license/trial-start",
                  "POST",
                  value,
                  firstKey,
                  { "idempotency-key": crypto.randomUUID() },
                )
              ).status,
              400,
            );
          }
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            200,
          );
          const first = new Date(now - 30_000).toISOString(),
            earlier = new Date(now - 60_000).toISOString();
          const operation = crypto.randomUUID();
          const reports = await Promise.all([
            call(
              "/api/license/trial-start",
              "POST",
              { started_at: first },
              firstKey,
              { "idempotency-key": operation },
            ),
            call(
              "/api/license/trial-start",
              "POST",
              { started_at: earlier },
              firstKey,
              { "idempotency-key": crypto.randomUUID() },
            ),
          ]);
          for (const response of reports) assert.equal(response.status, 200);
          assert.equal(
            (
              await call(
                "/api/license/trial-start",
                "POST",
                { started_at: earlier },
                firstKey,
                { "idempotency-key": crypto.randomUUID() },
              )
            ).status,
            200,
          );
          const license = await (
            await call("/api/license", "GET", undefined, firstKey)
          ).json();
          assert.equal(license.trial_started_at, earlier);
          assert.equal(
            Date.parse(license.trial_ends_at) - Date.parse(earlier),
            14 * 24 * 60 * 60 * 1000,
          );
          assert.equal(
            (
              await call(
                "/api/license/trial-start",
                "POST",
                { started_at: first },
                firstKey,
                { "idempotency-key": operation },
              )
            ).status,
            200,
          );
          assert.equal(
            (
              await call(
                "/api/license/trial-start",
                "POST",
                { started_at: earlier },
                firstKey,
                { "idempotency-key": operation },
              )
            ).status,
            409,
          );
        },
      );
      await t.test(
        "anonymous start cannot revoke a working key; another account cannot adopt the installation",
        async () => {
          const replacement = await create();
          const foreign = await safely("browser_connection", () =>
            handleConnect(
              request("/api/connect", "POST", {
                code: new URL(replacement.approval_url).searchParams.get(
                  "code",
                ),
              }),
              service,
              accountB,
            ),
          );
          assert.equal(foreign.status, 409);
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            200,
          );
          assert.equal((await approve(replacement)).response.status, 200);
          const key = (await (await claim(replacement)).json())
            .installation_key;
          brokenAccount = true;
          assert.equal(
            (await call("/api/license", "GET", undefined, key)).status,
            503,
          );
          brokenAccount = false;
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            200,
          );
          assert.equal(
            (await call("/api/license", "GET", undefined, key)).status,
            200,
          );
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            401,
          );
          firstKey = key;
          await service.cleanup();
          assert.equal(
            [...issued.values()].filter((key) => !key.revoked).length,
            1,
          );
        },
      );
      await t.test(
        "explicit disconnect remains a denial through Clerk outage; reconnect and purpose changes retain trial dates",
        async () => {
          const before = await (
            await call("/api/license", "GET", undefined, firstKey)
          ).json();
          await assert.rejects(
            () => service.disconnect(accountB, installation),
            (failure: unknown) =>
              failure instanceof AccountError && failure.status === 404,
          );
          await service.disconnect(accountA, installation);
          brokenVerify = true;
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            403,
          );
          brokenVerify = false;
          const replacement = await create();
          assert.equal((await approve(replacement)).response.status, 200);
          firstKey = (await (await claim(replacement)).json()).installation_key;
          const after = await (
            await call("/api/license", "GET", undefined, firstKey)
          ).json();
          assert.equal(after.trial_started_at, before.trial_started_at);
          await service.changeUse(
            accountA,
            installation,
            "noncommercial",
            (await service.installations(accountA)).find(
              (i) => i.id === installation,
            )!.revision,
          );
          accountA = (await accounts.workspace("owner-a")).account;
          assert.deepEqual(
            await (
              await call("/api/license", "GET", undefined, firstKey)
            ).json(),
            {
              account_id: accountA.id,
              use: "noncommercial",
              status: "noncommercial",
            },
          );
          await service.changeUse(
            accountA,
            installation,
            "commercial",
            (await service.installations(accountA)).find(
              (i) => i.id === installation,
            )!.revision,
          );
          accountA = (await accounts.workspace("owner-a")).account;
          assert.equal(
            (
              await (
                await call("/api/license", "GET", undefined, firstKey)
              ).json()
            ).trial_started_at,
            before.trial_started_at,
          );
        },
      );
      await t.test(
        "a lost creation response is never blindly minted twice; orphan cleanup cannot revoke a delivered key",
        async () => {
          const orphanInstallation = crypto.randomUUID();
          const orphan = await create(orphanInstallation);
          assert.equal((await approve(orphan)).response.status, 200);
          const count = creates;
          droppedCreate = true;
          assert.equal((await claim(orphan)).status, 503);
          droppedCreate = false;
          assert.equal((await claim(orphan)).status, 410);
          assert.equal(creates, count + 1);
          const incomplete = await service.installations(accountA);
          assert.equal(
            incomplete.find((item) => item.id === orphanInstallation)?.status,
            "connection_incomplete",
          );
          const retry = await create(
            (await service.link(orphan.link_id)).data.installation,
          );
          assert.equal((await approve(retry)).response.status, 200);
          now += 901_000;
          await service.cleanup();
          const unused = [...issued.values()].find(
            (key) => key.claims.mar_link_id === orphan.link_id,
          )!;
          assert.equal(unused.revoked, true);
          assert.equal(
            (await call("/api/license", "GET", undefined, firstKey)).status,
            200,
          );
        },
      );
      await t.test(
        "maintenance skips a busy installation and still revokes another expired candidate",
        async () => {
          now += 60_001;
          const busy = await create(crypto.randomUUID());
          const available = await create(crypto.randomUUID());
          for (const candidate of [busy, available]) {
            assert.equal((await approve(candidate)).response.status, 200);
            assert.equal((await claim(candidate)).status, 200);
          }
          now += 901_000;
          const unused = (id: string) =>
            [...issued.values()].find((key) => key.claims.mar_link_id === id)!;
          const busyInstallation = (await service.link(busy.link_id)).data
            .installation;
          await store.lock(
            busyInstallation,
            () => now,
            async () => {
              assert.ok((await service.cleanup()).deferred > 0);
              assert.equal(unused(busy.link_id).revoked, false);
              assert.equal(unused(available.link_id).revoked, true);
            },
          );
          await service.cleanup();
          assert.equal(
            unused(busy.link_id).revoked,
            false,
            "busy work keeps its bounded retry due time",
          );
          now += 60_001;
          await service.cleanup();
          assert.equal(unused(busy.link_id).revoked, true);
        },
      );
      await t.test(
        "trial expiry is a 200 access state, not an invalid credential; reconnect starts no new trial",
        async () => {
          now += 14 * 24 * 60 * 60 * 1000;
          const response = await call(
            "/api/license",
            "GET",
            undefined,
            firstKey,
          );
          assert.equal(response.status, 200);
          assert.equal((await response.json()).status, "trial_expired");
        },
      );
      await t.test(
        "a concurrent disconnect returns its explicit denial even between consistent reads",
        async () => {
          const target = `license-key/${hash(firstKey)}`;
          let reads = 0;
          // Real DynamoDB still executes every read and transaction. This
          // scheduler commits Disconnect after the active registration read
          // and before the installation read, exercising the public HTTP race.
          client.middlewareStack.add(
            (next, context) => async (args) => {
              const result = await next(args);
              const input = args.input as { Key?: { pk?: { S?: string } } };
              if (
                context.commandName === "GetItemCommand" &&
                input.Key?.pk?.S === target &&
                ++reads === 2
              )
                await service.disconnect(accountA, installation);
              return result;
            },
            { step: "initialize", name: "disconnectBetweenReads" },
          );
          try {
            const response = await call(
              "/api/license",
              "GET",
              undefined,
              firstKey,
            );
            assert.equal(response.status, 403);
            assert.equal(
              (await response.json()).error,
              "installation_disconnected",
            );
          } finally {
            client.middlewareStack.remove("disconnectBetweenReads");
          }
        },
      );
    } finally {
      client.destroy();
    }
  },
);
