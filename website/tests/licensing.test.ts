import { setupIdentity, setupSTS } from "./setup-identity-fixture.ts";
import assert from "node:assert/strict";
import { test } from "node:test";
import { DynamoDBClient, CreateTableCommand } from "@aws-sdk/client-dynamodb";
import { DynamoAccountStore } from "../lib/account-store.ts";
import {
  handleSetupConnection,
  registerSetupConnection,
} from "../lib/installation-connection.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import {
  handleInstallationDownload,
  type DownloadAuthorization,
  type InstallationRelease,
} from "../lib/installation-downloads.ts";
import { statusToken } from "../lib/installation-status.ts";
import { renewalProof } from "../lib/download-renewal.ts";
import { LicenseStore, change } from "../lib/license-store.ts";
import {
  Licensing,
  scopes,
  hash,
  type ProviderKey,
  type Keys,
  type Link,
} from "../lib/licensing.ts";
import {
  handleInstallationAccount,
  handleLicense,
  handleConnect,
  safely,
} from "../lib/license-http.ts";
import { AccountError } from "../lib/account.ts";
import { licensing } from "../lib/licensing-aws.ts";
import { billingLicenseForAccount } from "../lib/stripe-aws.ts";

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
        "installation display metadata uses its own scope and authenticated installation",
        async () => {
          const details = {
            github_account: {
              id: 1001,
              login: "conn-castle",
              type: "Organization",
            },
            dashboard_url: "https://example123.lambda-url.us-east-1.on.aws/",
          };
          const post = (value: unknown, credential = firstKey) =>
            call("/api/license/installation", "POST", value, credential);
          assert.equal((await post(details, attempt.claim_secret)).status, 401);
          assert.equal(
            (await post({ ...details, installation_id: crypto.randomUUID() }))
              .status,
            400,
          );
          for (const dashboard_url of [
            "javascript:alert(1)",
            "https://attacker.invalid/",
            details.dashboard_url + "setup?token=secret",
            details.dashboard_url + "#reviews",
            "https://example123.lambda-url.us-east-1.on.aws.attacker.invalid/",
          ]) {
            assert.equal(
              (await post({ ...details, dashboard_url })).status,
              400,
            );
          }
          assert.equal(
            (
              await post({
                ...details,
                github_account: {
                  ...details.github_account,
                  repositories: ["private"],
                },
              })
            ).status,
            400,
          );
          assert.equal(
            (
              await post({
                ...details,
                github_account: { ...details.github_account, type: "Bot" },
              })
            ).status,
            400,
          );
          const key = [...issued.values()].find(
            (key) => key.secret === firstKey,
          )!;
          const currentScopes = key.scopes;
          key.scopes = ["license:read", "license:trial-start"];
          try {
            assert.equal(
              (await call("/api/license", "GET", undefined, firstKey)).status,
              200,
            );
            const denied = await post(details);
            assert.equal(denied.status, 403);
            assert.equal(
              (await denied.json()).error,
              "installation_scope_required",
            );
          } finally {
            key.scopes = currentScopes;
          }
          assert.equal((await post(details)).status, 200);
          await store.lock(
            installation,
            () => now,
            async () => {
              assert.equal(
                (await post(details)).status,
                200,
                "an exact retry contended with a connection operation",
              );
            },
          );
          const first = (await store.get<
            import("../lib/licensing.ts").Installation
          >(`installation/${installation}`))!;
          assert.equal((await post(details)).status, 200);
          assert.equal(
            (await store.get<import("../lib/licensing.ts").Installation>(
              `installation/${installation}`,
            ))!.version,
            first.version,
            "retry rewrote unchanged metadata",
          );
          assert.deepEqual(
            (await service.installations(accountA)).find(
              (item) => item.id === installation,
            )!.details,
            details,
          );
          assert.ok(
            !(await service.installations(accountB)).some(
              (item) => item.id === installation,
            ),
          );
          const renamed = {
            ...details,
            github_account: {
              id: 1001,
              login: "renamed-org",
              type: "Organization",
            },
          };
          assert.equal((await post(renamed)).status, 200);
          assert.deepEqual(
            (await store.get<import("../lib/licensing.ts").Installation>(
              `installation/${installation}`,
            ))!.data.details,
            renamed,
          );
          const verified = {
            ...renamed,
            lifecycle_url: "https://lifecycle123.lambda-url.us-east-1.on.aws/",
            installed_version: "v1.0.0",
            available_version: "v2.0.0",
            version_checked: "2026-10-30T02:00:00Z",
          };
          assert.equal((await post(verified)).status, 200);
          const accountOnly = {
            ...renamed,
            dashboard_url: "https://moved123.lambda-url.us-east-1.on.aws/",
          };
          assert.equal((await post(accountOnly)).status, 200);
          const preserved = (await service.installations(accountA)).find(
            (item) => item.id === installation,
          )!.details;
          assert.deepEqual(
            preserved,
            { ...verified, dashboard_url: accountOnly.dashboard_url },
            "account-only report erased last verified lifecycle metadata",
          );
          await store.lock(
            installation,
            () => now,
            async () => {
              assert.equal(
                (await post(accountOnly)).status,
                200,
                "partial lost-response retry contended despite identical merged state",
              );
            },
          );
          const withdrawn = {
            ...accountOnly,
            lifecycle_url: verified.lifecycle_url,
            installed_version: verified.installed_version,
            version_checked: "2026-10-30T02:05:00Z",
          };
          assert.equal((await post(withdrawn)).status, 200);
          assert.deepEqual(
            (await service.installations(accountA)).find(
              (item) => item.id === installation,
            )!.details,
            withdrawn,
            "a complete verified snapshot retained a withdrawn update offer",
          );
          await store.lock(
            installation,
            () => now,
            async () => {
              assert.equal(
                (await post(withdrawn)).status,
                200,
                "complete lost-response retry contended despite identical state",
              );
            },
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
          const rejectedDetails = {
            github_account: { id: 1, login: "attacker", type: "User" },
            dashboard_url: "https://attacker123.lambda-url.us-east-1.on.aws/",
          };
          assert.equal(
            (
              await call(
                "/api/license/installation",
                "POST",
                rejectedDetails,
                firstKey,
              )
            ).status,
            401,
          );
          const snapshot = (await service.installations(accountA)).find(
            (item) => item.id === installation,
          )!.details;
          assert.equal(
            snapshot!.github_account.login,
            "renamed-org",
            "reconnection discarded the display snapshot",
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
          assert.equal(
            (
              await call(
                "/api/license/installation",
                "POST",
                {
                  github_account: { id: 1, login: "attacker", type: "User" },
                  dashboard_url:
                    "https://attacker123.lambda-url.us-east-1.on.aws/",
                },
                firstKey,
              )
            ).status,
            403,
          );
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
      await t.test(
        "initial setup links its original account automatically, survives lost delivery, and cannot reconnect or change identity",
        async () => {
          const autoAccount = await accounts.ownerAccount(
            "automatic-setup-owner",
          );
          const id = crypto.randomUUID(),
            proof = "p".repeat(43);
          const release = {
            installer_interface: 5 as const,
            release_id: "a".repeat(64),
          };
          const declaration = {
            id,
            account: autoAccount.id,
            owner: autoAccount.owner,
            label: "",
            status: "unlinked" as const,
            use: "commercial" as const,
            release,
            createdAt: new Date(now).toISOString(),
            selection: {
              awsAccountId: "123456789012",
              region: "us-east-1",
              administrator: { id: 77, login: "admin" },
            },
          };
          await store.save([
            change(`installation/${id}`, declaration),
            change(
              `account/${autoAccount.id}`,
              { installation: id },
              null,
              `installation/${id}`,
            ),
          ]);
          const grant = {
            account: autoAccount.id,
            owner: autoAccount.owner,
            installation: id,
            release,
            use: "commercial",
            requestedAt: new Date(now).toISOString(),
            expiresAt: Math.floor(now / 1000) - 1,
          } as DownloadAuthorization;
          await registerSetupConnection(
            service,
            grant,
            hash(proof),
            setupIdentity(
              grant.installation,
              grant.release.release_id,
              hash(proof),
              now,
            ),
            setupSTS(),
          );
          await registerSetupConnection(
            service,
            grant,
            hash(proof),
            setupIdentity(
              grant.installation,
              grant.release.release_id,
              hash(proof),
              now,
            ),
            setupSTS(),
          );
          await assert.rejects(
            registerSetupConnection(
              service,
              grant,
              hash("q".repeat(43)),
              setupIdentity(
                grant.installation,
                grant.release.release_id,
                hash("q".repeat(43)),
                now,
              ),
              setupSTS(),
            ),
            (e: any) => e.code === "connection_proof_conflict",
          );
          let attempt = await create(id);
          const connect = (
            credential = proof,
            binding: Record<string, unknown> = {},
          ) => {
            const link =
              typeof binding.link_id === "string"
                ? binding.link_id
                : attempt.link_id;
            return handleSetupConnection(
              request(
                "/api/installation-downloads/connect",
                "POST",
                {
                  installation_id: id,
                  release_id: release.release_id,
                  link_id: attempt.link_id,
                  aws_identity: setupIdentity(
                    id,
                    release.release_id,
                    `${link}:${hash(credential)}`,
                    now,
                  ),
                  ...binding,
                },
                credential,
              ),
              service,
              setupSTS(),
            );
          };
          assert.equal(
            (await connect(proof, { aws_identity: undefined })).status,
            403,
            "the setup secret alone cannot link an installation",
          );
          assert.equal(
            (
              await connect(proof, {
                aws_identity: setupIdentity(
                  id,
                  release.release_id,
                  `wrong-link:${hash(proof)}`,
                  now,
                ),
              })
            ).status,
            403,
          );
          for (const credential of [
            "d".repeat(43),
            statusToken(hash("d".repeat(43))),
            renewalProof(hash("d".repeat(43))),
          ])
            assert.equal((await connect(credential)).status, 403);
          assert.equal(
            (await connect(proof, { release_id: "b".repeat(64) })).status,
            403,
          );
          const foreign = await create(crypto.randomUUID());
          assert.equal(
            (await connect(proof, { link_id: foreign.link_id })).status,
            403,
          );
          assert.equal((await connect()).status, 200);
          assert.equal(
            (await store.get<any>(`installation/${id}`))!.data.label,
            "AWS account 123456789012",
          );
          assert.equal((await connect()).status, 200);
          now += 900_001;
          attempt = await create(id);
          assert.equal(
            (await connect()).status,
            200,
            "an expired initial delivery must be replaceable without another approval",
          );
          const delivered = await call(
            `/api/installation-links/${attempt.link_id}/claim`,
            "POST",
            undefined,
            attempt.claim_secret,
          );
          assert.equal(delivered.status, 200);
          const key = (await delivered.json()).installation_key;
          now += 2_100;
          const repeated = await call(
            `/api/installation-links/${attempt.link_id}/claim`,
            "POST",
            undefined,
            attempt.claim_secret,
          );
          assert.equal((await repeated.json()).installation_key, key);
          assert.equal(
            (await call("/api/license", "GET", undefined, key)).status,
            200,
          );
          const metadata = {
            github_account: {
              id: 555,
              login: "installed-org",
              type: "Organization",
            },
            dashboard_url: "https://browser123.lambda-url.us-east-1.on.aws/",
          };
          const wrongRegion = await call(
            "/api/license/installation",
            "POST",
            {
              ...metadata,
              dashboard_url: "https://browser123.lambda-url.us-west-2.on.aws/",
            },
            key,
          );
          assert.equal(wrongRegion.status, 400);
          assert.equal(
            (await wrongRegion.json()).error,
            "installation_region_mismatch",
          );
          assert.equal(
            (await call("/api/license/installation", "POST", metadata, key))
              .status,
            200,
          );
          assert.equal(
            (await service.accountTrial(autoAccount.id)).status,
            "trial_not_started",
          );
          assert.equal(
            (await store.get<any>(`installation/${id}`))!.data.account,
            autoAccount.id,
          );
          assert.equal((await connect()).status, 403);
          await service.disconnect(autoAccount, id);
          const reconnect = await create(id);
          await service.approve(reconnect.link_id, autoAccount);
          assert.equal(
            (await store.get<any>(`installation/${id}`))!.data.status,
            "pending",
          );
          assert.equal(
            (await connect(proof, { link_id: reconnect.link_id })).status,
            403,
          );
          await assert.rejects(
            registerSetupConnection(
              service,
              grant,
              hash(proof),
              setupIdentity(
                grant.installation,
                grant.release.release_id,
                hash(proof),
                now,
              ),
              setupSTS(),
            ),
            (e: any) => e.code === "connection_binding",
          );
          const removedID = crypto.randomUUID();
          await store.save([
            change(`installation/${removedID}`, {
              ...declaration,
              id: removedID,
            }),
            change(
              `account/${autoAccount.id}`,
              { installation: removedID },
              null,
              `installation/${removedID}`,
            ),
          ]);
          const removedGrant = { ...grant, installation: removedID };
          await registerSetupConnection(
            service,
            removedGrant,
            hash("r".repeat(43)),
            setupIdentity(
              removedGrant.installation,
              removedGrant.release.release_id,
              hash("r".repeat(43)),
              now,
            ),
            setupSTS(),
          );
          await store.save([
            change(
              `account/${autoAccount.id}`,
              { installation: removedID },
              null,
              `aws-account/${declaration.selection.awsAccountId}`,
            ),
          ]);
          // The installer's own pending link for this setup, created before removal.
          const removedAttempt = await create(removedID);
          const before = (await store.get<any>(`installation/${removedID}`))!;
          await service.removeSetup(autoAccount, removedID, before.version);
          const denied = await handleSetupConnection(
            request(
              "/api/installation-downloads/connect",
              "POST",
              {
                installation_id: removedID,
                release_id: release.release_id,
                link_id: removedAttempt.link_id,
                aws_identity: setupIdentity(
                  removedID,
                  release.release_id,
                  `${removedAttempt.link_id}:${hash("r".repeat(43))}`,
                  now,
                ),
              },
              "r".repeat(43),
            ),
            service,
            setupSTS(),
          );
          assert.equal(denied.status, 410);
          assert.equal((await denied.json()).error, "setup_removed");
        },
      );
      await t.test(
        "unlabeled connections stay listed; an expired reconnect of a connected installation cannot be cleaned up as unfinished",
        async () => {
          const owner = (await accounts.workspace("owner-reconnect")).account;
          const id = crypto.randomUUID();
          const unlabeled = async () => {
            const response = await call("/api/installation-links", "POST", {
              installation_id: id,
            });
            assert.equal(response.status, 201);
            return (await response.json()) as Attempt;
          };
          const first = await unlabeled();
          assert.equal((await approve(first, owner)).response.status, 200);
          const listed = async () =>
            (await service.installations(owner)).find((i) => i.id === id)!;
          // An ordinary unfinished connection can still be cleaned up.
          assert.equal((await listed()).status, "pending");
          assert.equal((await listed()).cleanup_available, true);
          const key = (await (await claim(first)).json()).installation_key;
          assert.equal(
            (await call("/api/license", "GET", undefined, key)).status,
            200,
          );
          assert.equal((await listed()).label, "AWS installation");
          assert.equal((await listed()).status, "connected");
          await service.disconnect(owner, id);
          const reconnect = await unlabeled();
          assert.equal((await approve(reconnect, owner)).response.status, 200);
          now += 900_001;
          const stalled = await listed();
          assert.equal(stalled.status, "connection_incomplete");
          assert.equal(stalled.cleanup_available, false);
          const connected = (failure: unknown) =>
            failure instanceof AccountError &&
            failure.status === 409 &&
            failure.code === "setup_connected";
          await assert.rejects(
            () => service.setupForCleanup(owner, id),
            connected,
          );
          await assert.rejects(
            () => service.removeSetup(owner, id, stalled.revision),
            connected,
          );
          assert.equal((await listed()).status, "connection_incomplete");
        },
      );
      await t.test(
        "unsupported_installer_interface removes legacy interface5 wording and licensing-aws wires billing projection",
        async () => {
          const fakeOwner = {
            id: accountA.id,
            owner: accountA.owner,
            revision: accountA.revision,
            createdAt: accountA.createdAt,
          };
          const legacyId = crypto.randomUUID();
          await store.save([
            change(`installation/${legacyId}`, {
              id: legacyId,
              account: fakeOwner.id,
              owner: fakeOwner.owner,
              label: "Legacy",
              status: "connected",
              use: "commercial",
              release: {
                installer_interface: 4,
                release_id: "b".repeat(64),
              },
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${fakeOwner.id}`,
              { installation: legacyId },
              null,
              `installation/${legacyId}`,
            ),
          ]);
          await assert.rejects(
            () => service.removeSetup(fakeOwner, legacyId, 0),
            (err: unknown) => {
              assert.ok(err instanceof AccountError);
              assert.equal(err.code, "unsupported_installer_interface");
              assert.doesNotMatch(err.message, /interface5/i);
              return true;
            },
          );
          await service.disconnect(fakeOwner, legacyId);
          const legacyAfterDisconnect = (
            await service.installations(fakeOwner)
          ).find((i) => i.id === legacyId)!;
          assert.equal(legacyAfterDisconnect.status, "disconnected");
          await service.removeSetup(
            fakeOwner,
            legacyId,
            legacyAfterDisconnect.revision,
          );
          assert.equal(
            (await service.installations(fakeOwner)).find(
              (i) => i.id === legacyId,
            ),
            undefined,
          );

          const original = { ...process.env };
          try {
            Object.assign(process.env, {
              MAR_AWS_REGION: "us-east-1",
              MAR_ACCOUNT_TABLE: table,
              MAR_LICENSE_DELIVERY_KEY:
                "arn:aws:kms:us-east-1:123456789012:key/test",
              NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
              CLERK_SECRET_KEY: "sk_test_fixture",
            });
            const awsLicensing = await licensing();
            assert.equal(awsLicensing.deps.billing, billingLicenseForAccount);
          } finally {
            for (const key of Object.keys(process.env)) {
              if (!(key in original)) delete process.env[key];
            }
            Object.assign(process.env, original);
          }
        },
      );
      await t.test(
        "disconnect and remove release aws-account destination for fresh reinstall while preserving trial, key revocation, and tombstones",
        async () => {
          const originalEnv = { ...process.env };
          try {
            Object.assign(process.env, {
              MAR_AWS_REGION: "us-east-1",
              MAR_ACCOUNT_TABLE: table,
              AWS_ENDPOINT_URL_DYNAMODB: endpoint,
              AWS_ACCESS_KEY_ID: "synthetic",
              AWS_SECRET_ACCESS_KEY: "synthetic",
              AWS_EC2_METADATA_DISABLED: "true",
            });
            const reinstallAccount = (
              await accounts.workspace("owner-reinstall")
            ).account;
            const release: InstallationRelease = {
              installer_interface: 5,
              version: "v1.2.3",
              release_id: "a".repeat(64),
              template_url: "https://release.s3.amazonaws.com/starter.json",
              qualified: true,
              artifacts: {
                worker: {
                  key: "releases/v1.2.3/worker",
                  version: "worker",
                  sha256: "b".repeat(64),
                  bytes: 100,
                },
                release: {
                  key: "releases/v1.2.3/bundle",
                  version: "bundle",
                  sha256: "c".repeat(64),
                  bytes: 1000,
                },
              },
            };
            const downloadDeps = {
              ...installationDownloads(),
              owner: async () => reinstallAccount.owner,
              account: async () => reinstallAccount,
              now: () => now,
              limit: async () => {},
              release: async () => release,
              profileReady: async () => {},
              profile: async () => ({
                id: 77,
                login: "setup-admin",
                type: "User",
              }),
              registerSetupConnection: async (
                grant: DownloadAuthorization,
                proofHash: string,
                identity: any,
              ) =>
                registerSetupConnection(
                  service,
                  grant,
                  proofHash,
                  identity,
                  setupSTS(awsAccountId),
                ),
            };
            const awsAccountId = "999888777666";
            const startInstall = () =>
              handleInstallationDownload(
                request("/api/account/install", "POST", {
                  use: "commercial",
                  confirmed: true,
                  admin_id: 77,
                  region: "us-east-1",
                  aws_account_id: awsAccountId,
                }),
                downloadDeps,
              );
            const firstStart = await startInstall();
            assert.equal(firstStart.status, 200);
            const firstBody = await firstStart.json();
            const firstId = firstBody.installation_id as string;

            const proof = "u".repeat(43);
            const firstGrant: DownloadAuthorization = {
              account: reinstallAccount.id,
              owner: reinstallAccount.owner,
              installation: firstId,
              release,
              use: "commercial",
              requestedAt: new Date(now).toISOString(),
              expiresAt: Math.floor(now / 1000) + 3600,
            };
            await registerSetupConnection(
              service,
              firstGrant,
              hash(proof),
              setupIdentity(firstId, release.release_id, hash(proof), now),
              setupSTS(awsAccountId),
            );
            const attempt = await create(firstId);
            const connectRes = await handleSetupConnection(
              request(
                "/api/installation-downloads/connect",
                "POST",
                {
                  installation_id: firstId,
                  release_id: release.release_id,
                  link_id: attempt.link_id,
                  aws_identity: setupIdentity(
                    firstId,
                    release.release_id,
                    `${attempt.link_id}:${hash(proof)}`,
                    now,
                  ),
                },
                proof,
              ),
              service,
              setupSTS(awsAccountId),
            );
            assert.equal(connectRes.status, 200);
            const keyRes = await claim(attempt);
            assert.equal(keyRes.status, 200);
            const firstKey = (await keyRes.json()).installation_key as string;

            const trialRes = await call(
              "/api/license/trial-start",
              "POST",
              { started_at: new Date(now).toISOString() },
              firstKey,
              { "idempotency-key": crypto.randomUUID() },
            );
            assert.equal(trialRes.status, 200);
            const trialBefore = await service.accountTrial(reinstallAccount.id);
            assert.equal(trialBefore.status, "trial_active");

            const manageAccount = (path: string, body?: unknown) =>
              safely("manage_installation", () =>
                handleInstallationAccount(
                  request(path, body === undefined ? "GET" : "POST", body),
                  service,
                  reinstallAccount,
                ),
              );

            const listedConnected = (
              await (await manageAccount("/api/account/installations")).json()
            ).installations;
            assert.equal(listedConnected.length, 1);
            assert.equal(listedConnected[0].status, "connected");
            assert.equal(listedConnected[0].cleanup_available, false);

            // Connected installation cannot be removed directly.
            const removeWhileConnected = await manageAccount(
              "/api/account/installations/remove",
              {
                installation_id: firstId,
                revision: listedConnected[0].revision,
                confirmed: true,
              },
            );
            assert.equal(removeWhileConnected.status, 409);
            assert.equal(
              (await removeWhileConnected.json()).error,
              "setup_connected",
            );

            // Disconnect revokes key but keeps aws-account lock.
            const disconnectRes = await manageAccount(
              "/api/account/installations/disconnect",
              { installation_id: firstId, confirmed: true },
            );
            assert.equal(disconnectRes.status, 200);
            const listedDisconnected = (await disconnectRes.json())
              .installations;
            assert.equal(listedDisconnected[0].status, "disconnected");
            assert.equal(listedDisconnected[0].cleanup_available, false);

            const blockedInstall = await startInstall();
            assert.equal(blockedInstall.status, 409);
            const blockedBody = await blockedInstall.json();
            assert.equal(blockedBody.error, "installation_exists");
            assert.equal(blockedBody.installation_id, firstId);

            // Stale revision on remove returns 409 connection_changed.
            const staleRemove = await manageAccount(
              "/api/account/installations/remove",
              {
                installation_id: firstId,
                revision: listedDisconnected[0].revision + 99,
                confirmed: true,
              },
            );
            assert.equal(staleRemove.status, 409);
            assert.equal(
              (await staleRemove.json()).error,
              "connection_changed",
            );

            // Valid removal tombstones installation, deletes aws-account lock, preserves trial & key denial.
            const removeRes = await manageAccount(
              "/api/account/installations/remove",
              {
                installation_id: firstId,
                revision: listedDisconnected[0].revision,
                confirmed: true,
              },
            );
            assert.equal(removeRes.status, 200);
            assert.deepEqual((await removeRes.json()).installations, []);

            // Idempotent retry succeeds.
            const retryRemove = await manageAccount(
              "/api/account/installations/remove",
              {
                installation_id: firstId,
                revision: listedDisconnected[0].revision,
                confirmed: true,
              },
            );
            assert.equal(retryRemove.status, 200);

            // Old key stays disconnected (403) and old installation stays tombstoned (410 setup_removed).
            assert.equal(
              (await call("/api/license", "GET", undefined, firstKey)).status,
              403,
            );
            const oldRecord = await store.get<any>(`installation/${firstId}`);
            assert.equal(oldRecord!.data.status, "removed");
            assert.equal(
              await store.get(
                `account/${reinstallAccount.id}`,
                `aws-account/${awsAccountId}`,
              ),
              null,
            );
            const keyReg = await store.get<any>(
              `license-key/${hash(firstKey)}`,
            );
            assert.equal(keyReg!.data.status, "disconnected");
            const revokedLinkAttempt = await call(
              "/api/installation-links",
              "POST",
              {
                installation_id: firstId,
                label: "Old install",
              },
            );
            assert.equal(revokedLinkAttempt.status, 410);
            assert.equal(
              (await revokedLinkAttempt.json()).error,
              "setup_removed",
            );

            // Trial dates are preserved verbatim.
            assert.deepEqual(
              await service.accountTrial(reinstallAccount.id),
              trialBefore,
            );

            // Fresh installation in the same AWS account succeeds with a brand-new installation_id.
            const freshStart = await startInstall();
            assert.equal(freshStart.status, 200);
            const freshBody = await freshStart.json();
            assert.notEqual(freshBody.installation_id, firstId);
          } finally {
            for (const key of Object.keys(process.env)) {
              if (!(key in originalEnv)) delete process.env[key];
            }
            Object.assign(process.env, originalEnv);
          }
        },
      );
      await t.test(
        "disconnected installation with active vs expired or TTL-deleted pending link enforces reconnect lock until expiry then cleans up cleanly",
        async () => {
          const owner = (await accounts.workspace("owner-stale-pending"))
            .account;
          const activeId = crypto.randomUUID();
          const activeLinkId = crypto.randomUUID();
          const staleLinkId = crypto.randomUUID();
          const ttlDeletedId = crypto.randomUUID();
          const candidateSecret = "ak_test_candidate_" + crypto.randomUUID();
          const candidateKeyId = crypto.randomUUID();
          const candidateHash = hash(candidateSecret);

          // 1. Disconnected record with an active reconnect link stays blocked (status: "pending").
          await store.save([
            change(`installation/${activeId}`, {
              id: activeId,
              account: owner.id,
              owner: owner.owner,
              label: "Reconnect active",
              status: "disconnected",
              use: "commercial",
              pending: activeLinkId,
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: activeId },
              null,
              `installation/${activeId}`,
            ),
            change(`link/${activeLinkId}`, {
              id: activeLinkId,
              installation: activeId,
              label: "Reconnect active",
              claimHash: hash("secret-1"),
              expires: now + 60_000,
              status: "approved",
              account: owner.id,
              owner: owner.owner,
            }),
          ]);
          const activeItem = (await service.installations(owner)).find(
            (i) => i.id === activeId,
          )!;
          assert.equal(activeItem.status, "pending");
          assert.equal(activeItem.cleanup_available, false);
          await assert.rejects(
            () => service.removeSetup(owner, activeId, activeItem.revision),
            (err: unknown) =>
              err instanceof AccountError &&
              err.status === 409 &&
              err.code === "setup_connected",
          );

          // 2. Once expired (before cleanup() strips pending), installations() reports "disconnected",
          //    removeSetup succeeds, clears pending, and queues revocation for a non-disconnected candidate key.
          await store.save([
            change(
              `link/${staleLinkId}`,
              {
                id: staleLinkId,
                installation: activeId,
                label: "Reconnect expired",
                claimHash: hash("secret-2"),
                expires: now - 1,
                status: "issuing",
                account: owner.id,
                owner: owner.owner,
                keyHash: candidateHash,
              },
              null,
            ),
            change(`license-key/${candidateHash}`, {
              account: owner.id,
              owner: owner.owner,
              installation: activeId,
              keyId: candidateKeyId,
              status: "pending",
              use: "commercial",
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `installation/${activeId}`,
              {
                id: activeId,
                account: owner.id,
                owner: owner.owner,
                label: "Reconnect expired",
                status: "disconnected",
                use: "commercial",
                pending: staleLinkId,
                createdAt: new Date(now).toISOString(),
              },
              await store.get(`installation/${activeId}`),
            ),
          ]);
          const staleItem = (await service.installations(owner)).find(
            (i) => i.id === activeId,
          )!;
          assert.equal(staleItem.status, "disconnected");
          assert.equal(staleItem.cleanup_available, false);
          await service.removeSetup(owner, activeId, staleItem.revision);
          const removedActive = await store.get<any>(
            `installation/${activeId}`,
          );
          assert.equal(removedActive!.data.status, "removed");
          assert.equal(removedActive!.data.pending, undefined);
          assert.equal(
            (await store.get<Link>(`link/${staleLinkId}`))!.data.status,
            "denied",
          );
          assert.equal(
            (await store.get<any>(`license-key/${candidateHash}`))!.data.status,
            "disconnected",
          );
          assert.ok(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${candidateKeyId}`,
            ),
          );

          // 3. Disconnected record whose pending link already expired from DynamoDB TTL also removes cleanly.
          await store.save([
            change(`installation/${ttlDeletedId}`, {
              id: ttlDeletedId,
              account: owner.id,
              owner: owner.owner,
              label: "TTL deleted pending",
              status: "disconnected",
              use: "commercial",
              pending: crypto.randomUUID(),
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: ttlDeletedId },
              null,
              `installation/${ttlDeletedId}`,
            ),
          ]);
          const ttlItem = (await service.installations(owner)).find(
            (i) => i.id === ttlDeletedId,
          )!;
          assert.equal(ttlItem.status, "disconnected");
          await service.removeSetup(owner, ttlDeletedId, ttlItem.revision);
          const removedTtl = await store.get<any>(
            `installation/${ttlDeletedId}`,
          );
          assert.equal(removedTtl!.data.status, "removed");
          assert.equal(removedTtl!.data.pending, undefined);
        },
      );
      await t.test(
        "removeSetup retries idempotently on removed legacy installations and preserves newer v5 aws-account locks",
        async () => {
          const owner = (await accounts.workspace("owner-legacy-remove"))
            .account;
          const legacyV4Id = crypto.randomUUID();
          const legacyNoReleaseId = crypto.randomUUID();
          const legacySharedAwsId = crypto.randomUUID();
          const newerV5Id = crypto.randomUUID();
          const sharedAwsAccount = "555444333222";

          // 1. Legacy v4 tombstone retry succeeds idempotently; disconnect returns 404.
          await store.save([
            change(`installation/${legacyV4Id}`, {
              id: legacyV4Id,
              account: owner.id,
              owner: owner.owner,
              label: "Legacy v4",
              status: "disconnected",
              use: "commercial",
              release: {
                installer_interface: 4,
                release_id: "b".repeat(64),
              },
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: legacyV4Id },
              null,
              `installation/${legacyV4Id}`,
            ),
          ]);
          const v4Item = (await service.installations(owner)).find(
            (i) => i.id === legacyV4Id,
          )!;
          await service.removeSetup(owner, legacyV4Id, v4Item.revision);
          await service.removeSetup(owner, legacyV4Id, v4Item.revision);
          await assert.rejects(
            () => service.disconnect(owner, legacyV4Id),
            (err: unknown) =>
              err instanceof AccountError &&
              err.status === 404 &&
              err.code === "installation_not_found",
          );

          // 2. Legacy disconnected record with selection & no release removes cleanly without aws-account/<id>,
          //    and retries idempotently once removed.
          await store.save([
            change(`installation/${legacyNoReleaseId}`, {
              id: legacyNoReleaseId,
              account: owner.id,
              owner: owner.owner,
              label: "Legacy no release",
              status: "disconnected",
              use: "commercial",
              selection: {
                administrator: { id: 88, login: "legacy-admin" },
                awsAccountId: "111222333444",
                region: "us-east-1",
              },
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: legacyNoReleaseId },
              null,
              `installation/${legacyNoReleaseId}`,
            ),
          ]);
          const noReleaseItem = (await service.installations(owner)).find(
            (i) => i.id === legacyNoReleaseId,
          )!;
          await service.removeSetup(
            owner,
            legacyNoReleaseId,
            noReleaseItem.revision,
          );
          await service.removeSetup(
            owner,
            legacyNoReleaseId,
            noReleaseItem.revision,
          );
          assert.equal(
            (await store.get<any>(`installation/${legacyNoReleaseId}`))!.data
              .status,
            "removed",
          );

          // 3. Legacy disconnected record sharing awsAccountId with a newer v5 installation removes cleanly
          //    without clobbering the newer v5 installation's aws-account/<id> lock.
          await store.save([
            change(`installation/${legacySharedAwsId}`, {
              id: legacySharedAwsId,
              account: owner.id,
              owner: owner.owner,
              label: "Legacy shared AWS",
              status: "disconnected",
              use: "commercial",
              selection: {
                administrator: { id: 89, login: "legacy-admin" },
                awsAccountId: sharedAwsAccount,
                region: "us-east-1",
              },
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: legacySharedAwsId },
              null,
              `installation/${legacySharedAwsId}`,
            ),
            change(`installation/${newerV5Id}`, {
              id: newerV5Id,
              account: owner.id,
              owner: owner.owner,
              label: `AWS account ${sharedAwsAccount}`,
              status: "connected",
              use: "commercial",
              release: {
                installer_interface: 5,
                release_id: "c".repeat(64),
              },
              selection: {
                administrator: { id: 89, login: "legacy-admin" },
                awsAccountId: sharedAwsAccount,
                region: "us-east-1",
              },
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: newerV5Id },
              null,
              `installation/${newerV5Id}`,
            ),
            change(
              `account/${owner.id}`,
              { installation: newerV5Id },
              null,
              `aws-account/${sharedAwsAccount}`,
            ),
          ]);
          const sharedLegacyItem = (await service.installations(owner)).find(
            (i) => i.id === legacySharedAwsId,
          )!;
          await service.removeSetup(
            owner,
            legacySharedAwsId,
            sharedLegacyItem.revision,
          );
          assert.equal(
            (await store.get<any>(`installation/${legacySharedAwsId}`))!.data
              .status,
            "removed",
          );
          const preservedIndex = await store.get<{ installation: string }>(
            `account/${owner.id}`,
            `aws-account/${sharedAwsAccount}`,
          );
          assert.equal(preservedIndex?.data.installation, newerV5Id);
        },
      );
      await t.test(
        "removeSetup after disconnect and cleanup does not rewrite disconnected license-key or re-queue revoke job",
        async () => {
          const owner = (await accounts.workspace("owner-no-double-revoke"))
            .account;
          const id = crypto.randomUUID();
          const attempt = await call("/api/installation-links", "POST", {
            installation_id: id,
            label: "Double revoke check",
          });
          assert.equal(attempt.status, 201);
          const parsedAttempt = (await attempt.json()) as Attempt;
          assert.equal(
            (await approve(parsedAttempt, owner)).response.status,
            200,
          );
          const key = (await (await claim(parsedAttempt)).json())
            .installation_key as string;
          const keyHash = hash(key);
          assert.equal(
            (await call("/api/license", "GET", undefined, key)).status,
            200,
          );
          const connectedItem = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          assert.equal(connectedItem.status, "connected");
          assert.equal(
            (await store.get<any>(`installation/${id}`))!.data.keyHash,
            keyHash,
          );
          const keyRecordBefore = (await store.get<any>(
            `license-key/${keyHash}`,
          ))!;
          const keyId = keyRecordBefore.data.keyId as string;

          await service.disconnect(owner, id);
          const keyRecordAfterDisconnect = (await store.get<any>(
            `license-key/${keyHash}`,
          ))!;
          assert.equal(keyRecordAfterDisconnect.data.status, "disconnected");
          assert.ok(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${keyId}`,
            ),
          );

          await service.cleanup();
          assert.equal(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${keyId}`,
            ),
            null,
          );
          assert.equal(issued.get(keyId)!.revoked, true);

          const disconnectedItem = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          assert.equal(disconnectedItem.status, "disconnected");
          await service.removeSetup(owner, id, disconnectedItem.revision);

          const keyRecordAfterRemove = (await store.get<any>(
            `license-key/${keyHash}`,
          ))!;
          assert.equal(
            keyRecordAfterRemove.version,
            keyRecordAfterDisconnect.version,
          );
          assert.equal(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${keyId}`,
            ),
            null,
          );
        },
      );
      await t.test(
        "removeSetup skips retired key registrations on both installation.keyHash and pendingLink.keyHash",
        async () => {
          const owner = (await accounts.workspace("owner-retired-keys"))
            .account;
          const id = crypto.randomUUID();
          const linkId = crypto.randomUUID();
          const activeRetiredKeyId = crypto.randomUUID();
          const pendingRetiredKeyId = crypto.randomUUID();
          const activeRetiredHash = hash(
            "ak_test_retired_active_" + crypto.randomUUID(),
          );
          const pendingRetiredHash = hash(
            "ak_test_retired_pending_" + crypto.randomUUID(),
          );

          await store.save([
            change(`installation/${id}`, {
              id,
              account: owner.id,
              owner: owner.owner,
              label: "Retired key setup",
              status: "disconnected",
              use: "commercial",
              keyId: activeRetiredKeyId,
              keyHash: activeRetiredHash,
              pending: linkId,
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: id },
              null,
              `installation/${id}`,
            ),
            change(`license-key/${activeRetiredHash}`, {
              installation: id,
              account: owner.id,
              owner: owner.owner,
              link: crypto.randomUUID(),
              keyId: activeRetiredKeyId,
              status: "retired",
            }),
            change(`link/${linkId}`, {
              id: linkId,
              installation: id,
              label: "Retired pending link",
              claimHash: hash("secret-retired"),
              expires: now - 1000,
              status: "issuing",
              account: owner.id,
              owner: owner.owner,
              keyId: pendingRetiredKeyId,
              keyHash: pendingRetiredHash,
            }),
            change(`license-key/${pendingRetiredHash}`, {
              installation: id,
              account: owner.id,
              owner: owner.owner,
              link: linkId,
              keyId: pendingRetiredKeyId,
              status: "retired",
            }),
          ]);

          const beforeActive = (await store.get<any>(
            `license-key/${activeRetiredHash}`,
          ))!;
          const beforePending = (await store.get<any>(
            `license-key/${pendingRetiredHash}`,
          ))!;

          const item = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          assert.equal(item.status, "disconnected");
          await service.removeSetup(owner, id, item.revision);

          const afterActive = (await store.get<any>(
            `license-key/${activeRetiredHash}`,
          ))!;
          const afterPending = (await store.get<any>(
            `license-key/${pendingRetiredHash}`,
          ))!;
          assert.equal(afterActive.data.status, "retired");
          assert.equal(afterActive.version, beforeActive.version);
          assert.equal(afterPending.data.status, "retired");
          assert.equal(afterPending.version, beforePending.version);
          assert.equal(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${activeRetiredKeyId}`,
            ),
            null,
          );
          assert.equal(
            await store.get(
              "license-maintenance",
              `000000000000000/revoke/${pendingRetiredKeyId}`,
            ),
            null,
          );
        },
      );
      await t.test(
        "removeSetup delays revokeLink sweep past lock lease, settles expiry job, and sweeps orphan keys even if link record is deleted",
        async () => {
          const owner = (
            await accounts.workspace("owner-unrecorded-issuing-key")
          ).account;
          const id = crypto.randomUUID();

          await store.save([
            change(`installation/${id}`, {
              id,
              account: owner.id,
              owner: owner.owner,
              label: "Issuing orphan key",
              status: "disconnected",
              use: "commercial",
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: id },
              null,
              `installation/${id}`,
            ),
          ]);

          const attempt = await create(id);
          assert.equal((await approve(attempt, owner)).response.status, 200);

          const linkRecord = (await store.get<Link>(
            `link/${attempt.link_id}`,
          ))!;
          const expiryJobKey = `${String(linkRecord.data.expires).padStart(15, "0")}/${attempt.link_id}`;
          assert.ok(await store.get("license-maintenance", expiryJobKey));

          await store.save([
            change(
              linkRecord.pk,
              { ...linkRecord.data, status: "issuing" },
              linkRecord,
            ),
          ]);

          now += 901_000;
          const item = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          await service.removeSetup(owner, id, item.revision);

          assert.equal(
            await store.get("license-maintenance", expiryJobKey),
            null,
          );
          const expectedDueAt = now + 120_000;
          const revokeLinkKey = `${String(expectedDueAt).padStart(15, "0")}/revoke-link/${attempt.link_id}`;
          assert.ok(await store.get("license-maintenance", revokeLinkKey));

          const updatedLink = (await store.get(`link/${attempt.link_id}`))!;
          await store.save([change(updatedLink.pk, null, updatedLink)]);
          assert.equal(await store.get(`link/${attempt.link_id}`), null);

          await service.cleanup();
          assert.ok(await store.get("license-maintenance", revokeLinkKey));

          const orphanKeyId = crypto.randomUUID();
          issued.set(orphanKeyId, {
            id: orphanKeyId,
            subject: owner.owner,
            scopes: [...scopes],
            claims: {
              mar_account_id: owner.id,
              mar_installation_id: id,
              mar_link_id: attempt.link_id,
            },
            revoked: false,
            expired: false,
            secret: "ak_test_orphan_" + crypto.randomUUID().replaceAll("-", ""),
            expires: null,
          });
          assert.equal(issued.get(orphanKeyId)!.revoked, false);

          now += 120_000;
          await service.cleanup();
          assert.equal(issued.get(orphanKeyId)!.revoked, true);
          assert.equal(
            await store.get("license-maintenance", revokeLinkKey),
            null,
          );
          assert.deepEqual(
            (
              await store.list<{
                link?: string;
                revokeLink?: { link: string };
              }>("license-maintenance")
            ).filter(
              (job) =>
                job.data.revokeLink?.link === attempt.link_id ||
                job.data.link === attempt.link_id ||
                job.sk.includes(attempt.link_id),
            ),
            [],
          );
        },
      );
      await t.test(
        "removeSetup queues revokeLink when pendingLink has keyHash whose license-key registration is missing",
        async () => {
          const owner = (await accounts.workspace("owner-missing-candidate"))
            .account;
          const id = crypto.randomUUID();

          const attempt = await create(id);
          assert.equal((await approve(attempt, owner)).response.status, 200);
          assert.equal((await claim(attempt)).status, 200);

          const linkRecord = (await store.get<Link>(
            `link/${attempt.link_id}`,
          ))!;
          assert.equal(linkRecord.data.status, "ready");
          assert.ok(linkRecord.data.keyHash);
          assert.ok(linkRecord.data.keyId);
          const expiryJobKey = `${String(linkRecord.data.expires).padStart(15, "0")}/${attempt.link_id}`;
          assert.ok(await store.get("license-maintenance", expiryJobKey));

          const registration = (await store.get(
            `license-key/${linkRecord.data.keyHash}`,
          ))!;
          await store.save([change(registration.pk, null, registration)]);
          assert.equal(
            await store.get(`license-key/${linkRecord.data.keyHash}`),
            null,
          );

          now += 901_000;
          const item = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          await service.removeSetup(owner, id, item.revision);

          assert.equal(
            await store.get("license-maintenance", expiryJobKey),
            null,
          );
          const revokeLinkKey = `${String(now + 120_000).padStart(15, "0")}/revoke-link/${attempt.link_id}`;
          assert.ok(await store.get("license-maintenance", revokeLinkKey));

          now += 120_000;
          await service.cleanup();
          assert.equal(issued.get(linkRecord.data.keyId!)!.revoked, true);
          assert.deepEqual(
            (
              await store.list<{
                link?: string;
                revokeLink?: { link: string };
              }>("license-maintenance")
            ).filter(
              (job) =>
                job.data.revokeLink?.link === attempt.link_id ||
                job.data.link === attempt.link_id ||
                job.sk.includes(attempt.link_id),
            ),
            [],
          );
        },
      );
      await t.test(
        "installations reports connection_incomplete for pending installation whose unexpired link has status delivered and allows immediate replacement approval",
        async () => {
          const owner = (await accounts.workspace("owner-delivered-pending"))
            .account;
          const id = crypto.randomUUID();
          const linkId = crypto.randomUUID();

          await store.save([
            change(`installation/${id}`, {
              id,
              account: owner.id,
              owner: owner.owner,
              label: "Delivered pending",
              status: "pending",
              use: "commercial",
              pending: linkId,
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: id },
              null,
              `installation/${id}`,
            ),
            change(`link/${linkId}`, {
              id: linkId,
              installation: id,
              label: "Delivered pending",
              claimHash: hash("secret-delivered"),
              expires: now + 60_000,
              status: "delivered",
              account: owner.id,
              owner: owner.owner,
            }),
          ]);

          const item = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          assert.equal(item.status, "connection_incomplete");

          const replacement = await create(id);
          assert.equal(
            (await approve(replacement, owner)).response.status,
            200,
          );
          assert.equal((await claim(replacement)).status, 200);
        },
      );
      await t.test(
        "removeSetup on already-removed installation accepts both revision R and setupForCleanup revision R + 1, and rejects stale revision R - 1",
        async () => {
          const owner = (await accounts.workspace("owner-removed-revision"))
            .account;
          const id = crypto.randomUUID();

          await store.save([
            change(`installation/${id}`, {
              id,
              account: owner.id,
              owner: owner.owner,
              label: "Revision check",
              status: "connected",
              use: "commercial",
              createdAt: new Date(now).toISOString(),
            }),
            change(
              `account/${owner.id}`,
              { installation: id },
              null,
              `installation/${id}`,
            ),
          ]);
          const initial = (await store.get<any>(`installation/${id}`))!;
          await store.save([
            change(
              `installation/${id}`,
              { ...initial.data, status: "disconnected" },
              initial,
            ),
          ]);

          const item = (await service.installations(owner)).find(
            (i) => i.id === id,
          )!;
          const revision = item.revision;
          assert.equal(revision, 1);

          await service.removeSetup(owner, id, revision);
          await service.removeSetup(owner, id, revision);
          const cleanupState = await service.setupForCleanup(owner, id);
          assert.equal(cleanupState.status, "removed");
          assert.equal(cleanupState.revision, revision + 1);
          await service.removeSetup(owner, id, cleanupState.revision);
          await assert.rejects(
            () => service.removeSetup(owner, id, revision - 1),
            (err: unknown) =>
              err instanceof AccountError &&
              err.status === 409 &&
              err.code === "connection_changed",
          );
        },
      );
    } finally {
      client.destroy();
    }
  },
);
