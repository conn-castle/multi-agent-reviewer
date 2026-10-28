import { setupIdentity, setupSTS } from "./setup-identity-fixture.ts";
import assert from "node:assert/strict";
import { test } from "node:test";
import { createHash } from "node:crypto";
import {
  DynamoDBClient,
  CreateTableCommand,
  GetItemCommand,
} from "@aws-sdk/client-dynamodb";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { LicenseStore, change } from "../lib/license-store.ts";
import {
  Licensing,
  scopes,
  type ProviderKey,
  type Installation,
} from "../lib/licensing.ts";
import {
  handleLicense,
  handleConnect,
  handleInstallationAccount,
  safely,
} from "../lib/license-http.ts";
import {
  handleInstallationDownload,
  type InstallationRelease,
} from "../lib/installation-downloads.ts";
import { registerSetupConnection } from "../lib/installation-connection.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import { handleAccount } from "../lib/account-http.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
test(
  "per-installation declarations persist across launches, reconnects and service restarts without changing shared trials or seats",
  { skip: endpoint ? false : "Requires disposable loopback DynamoDB." },
  async () => {
    assert.ok(
      ["localhost", "127.0.0.1", "[::1]"].includes(new URL(endpoint!).hostname),
    );
    const table = `mar-installation-use-${crypto.randomUUID()}`;
    Object.assign(process.env, {
      MAR_AWS_REGION: "us-east-1",
      MAR_ACCOUNT_TABLE: table,
      AWS_ENDPOINT_URL_DYNAMODB: endpoint,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
    });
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
    // Counts download-ledger reads at the DynamoDB boundary.
    let historyReads = 0;
    const counting = {
      send: (command: any) => {
        if (
          command.input?.ExpressionAttributeValues?.[":prefix"]?.S ===
          "download/"
        )
          historyReads++;
        return client.send(command);
      },
    } as unknown as DynamoDBClient;
    const accounts = new DynamoAccountStore(client, table),
      account = (await accounts.workspace("mixed-use-owner")).account,
      other = (await accounts.workspace("other-owner")).account;
    let now = Date.now();
    const issued = new Map<string, ProviderKey>();
    const dependencies = {
      store: new LicenseStore(client, table, () => now),
      now: () => now,
      origin: "https://multiagentreviewer.com",
      account: (id: string) => accounts.account(id),
      delivery: {
        encrypt: async (s: string) => s,
        decrypt: async (s: string) => s,
      },
      keys: {
        create: async (link: any) => {
          const key = {
            id: crypto.randomUUID(),
            secret: `synthetic_${crypto.randomUUID()}`,
            subject: link.owner,
            claims: {
              mar_account_id: link.account,
              mar_installation_id: link.installation,
              mar_link_id: link.id,
            },
            scopes: [...scopes],
            revoked: false,
            expired: false,
          };
          issued.set(key.secret, key);
          return key;
        },
        verify: async (secret: string) => {
          const key = issued.get(secret);
          if (!key) throw Error("invalid fixture key");
          return key;
        },
        get: async (id: string) =>
          [...issued.values()].find((k) => k.id === id) ?? null,
        list: async () => [...issued.values()],
        revoke: async (id: string) => {
          const k = [...issued.values()].find((k) => k.id === id);
          if (k) k.revoked = true;
        },
      },
    };
    let service = new Licensing(dependencies);
    const origin = "https://multiagentreviewer.com";
    const request = (
      path: string,
      body?: unknown,
      credential?: string,
      extra: Record<string, string> = {},
    ) =>
      new Request(origin + path, {
        method: body === undefined ? "GET" : "POST",
        headers: {
          origin,
          "content-type": "application/json",
          "x-forwarded-for": "203.0.113.25",
          ...(credential ? { authorization: `Bearer ${credential}` } : {}),
          ...extra,
        },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
    const machine = (req: Request) => handleLicense(req, async () => service);
    const manage = (
      body?: unknown,
      who = account,
      extra: Record<string, string> = {},
    ) =>
      safely("manage_installation", () =>
        handleInstallationAccount(
          request(
            body === undefined
              ? "/api/account/installations"
              : "/api/account/installations/use",
            body,
            undefined,
            extra,
          ),
          service,
          who,
        ),
      );
    const release: InstallationRelease = {
      installer_interface: 5,
      version: "v1.2.3",
      release_id: "a".repeat(64),
      template_url:
        "https://downloads.s3.us-east-1.amazonaws.com/bootstrap/v1.2.3/starter.json",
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
          bytes: 100,
        },
      },
    };
    const downloadDeps = installationDownloads();
    downloadDeps.owner = async () => account.owner;
    downloadDeps.release = async () => release;
    downloadDeps.profileReady = async () => {};
    downloadDeps.registerConnection = (grant, digest, identity) =>
      registerSetupConnection(
        service,
        grant,
        digest,
        identity,
        setupSTS("112345678901"),
      );
    downloadDeps.profile = async (id) => ({
      id: Number(id),
      login: "confirmed-admin",
      type: "User",
    });
    const launch = async (
      use: string,
      installation?: string,
      details = false,
    ) => {
      const response = await handleInstallationDownload(
        request("/api/account/install", {
          use,
          confirmed: true,
          ...(installation ? { installation_id: installation } : {}),
          admin_id: 77,
          aws_account_id: installation
            ? (await dependencies.store.get<Installation>(
                `installation/${installation}`,
              ))!.data.selection!.awsAccountId
            : use === "commercial"
              ? details
                ? "012345678901"
                : "212345678901"
              : "112345678901",
          region: "us-east-1",
        }),
        downloadDeps,
      );
      assert.equal(
        response.status,
        200,
        JSON.stringify(await response.clone().json()),
      );
      return response.json();
    };
    const connect = async (id: string, use?: string) => {
      const connectingAccount = (await accounts.workspace(account.owner))
        .account;
      now += 60_001;
      const created = await machine(
        request("/api/installation-links", {
          installation_id: id,
          label: "Fixture installation",
        }),
      );
      assert.equal(created.status, 201);
      const attempt = await created.json(),
        code = new URL(attempt.approval_url).searchParams.get("code");
      const preview = await handleConnect(
        request("/api/connect", { code }),
        service,
        connectingAccount,
      );
      assert.equal(preview.status, 200);
      const shown = await preview.json();
      const cookie = preview.headers.get("set-cookie")!.split(";")[0];
      const approved = await safely("approve", () =>
        handleConnect(
          request(
            "/api/connect/approve",
            {
              link_id: attempt.link_id,
              ...(use ? { use, confirmed: true } : {}),
            },
            undefined,
            { cookie },
          ),
          service,
          connectingAccount,
        ),
      );
      assert.equal(
        approved.status,
        200,
        JSON.stringify(await approved.clone().json()),
      );
      const claim = await handleLicense(
        new Request(
          origin + `/api/installation-links/${attempt.link_id}/claim`,
          {
            method: "POST",
            headers: { authorization: `Bearer ${attempt.claim_secret}` },
          },
        ),
        async () => service,
      );
      assert.equal(claim.status, 200);
      const key = (await claim.json()).installation_key;
      const license = await machine(request("/api/license", undefined, key));
      assert.equal(license.status, 200);
      return { key, license: await license.json(), shown };
    };
    const read = async (key: string) =>
      (await machine(request("/api/license", undefined, key))).json();
    try {
      const free = await launch("noncommercial"),
        commercial = await launch("commercial", undefined, true);
      assert.notEqual(free.installation_id, commercial.installation_id);
      const initialProfile = (digest: string, admin = 77) =>
        handleInstallationDownload(
          request(
            "/api/installation-downloads/profile",
            {
              installation_id: free.installation_id,
              release_id: free.release_id,
              admin_id: admin,
              connection_hash: digest,
              aws_identity: setupIdentity(
                free.installation_id,
                free.release_id,
                digest,
                now,
              ),
            },
            free.token,
          ),
          downloadDeps,
        );
      const privateHash = "e".repeat(64);
      const verified = await initialProfile(privateHash);
      assert.equal(verified.status, 200, await verified.clone().text());
      assert.equal(
        JSON.stringify(await verified.json()).includes(privateHash),
        false,
      );
      assert.equal((await initialProfile(privateHash)).status, 200);
      assert.equal((await initialProfile("f".repeat(64))).status, 409);
      assert.equal((await initialProfile(privateHash, 88)).status, 403);
      const disconnected = await safely("disconnect_unlinked", () =>
        handleInstallationAccount(
          request("/api/account/installations/disconnect", {
            installation_id: free.installation_id,
            confirmed: true,
          }),
          service,
          account,
        ),
      );
      assert.equal(disconnected.status, 200);
      assert.equal(
        (await disconnected.json()).installations.find(
          (item: any) => item.id === free.installation_id,
        ).status,
        "unlinked",
      );
      service = new Licensing({
        ...dependencies,
        store: new LicenseStore(counting, table, () => now),
      });
      assert.equal(
        (await (await manage()).json()).installations.find(
          (item: any) => item.id === free.installation_id,
        ).created_at,
        free.created_at,
      );
      assert.equal(historyReads, 0, "saved dates need no ledger scan");
      service = new Licensing(dependencies);
      const originalRelease = structuredClone(release);
      release.version = "v1.2.4";
      release.release_id = "d".repeat(64);
      for (const artifact of Object.values(release.artifacts))
        artifact.key = artifact.key.replace("v1.2.3", "v1.2.4");
      const newerRelease = structuredClone(release);
      const retry = await launch("noncommercial", free.installation_id);
      assert.equal(retry.installation_id, free.installation_id);
      assert.notEqual(retry.token, free.token);
      assert.equal(retry.release_id, free.release_id);
      assert.equal(retry.version, free.version);
      release.qualified = false;
      const pausedRetry = await handleInstallationDownload(
        request("/api/account/install", {
          use: "noncommercial",
          confirmed: true,
          installation_id: free.installation_id,
        }),
        downloadDeps,
      );
      assert.equal(pausedRetry.status, 503);
      assert.equal((await pausedRetry.json()).error, "installer_not_ready");
      Object.assign(release, originalRelease);
      assert.equal(
        (
          await handleInstallationDownload(
            request("/api/account/install", {
              use: "commercial",
              confirmed: true,
              installation_id: free.installation_id,
            }),
            downloadDeps,
          )
        ).status,
        409,
      );
      downloadDeps.owner = async () => other.owner;
      assert.equal(
        (
          await handleInstallationDownload(
            request("/api/account/install", {
              use: "noncommercial",
              confirmed: true,
              installation_id: free.installation_id,
            }),
            downloadDeps,
          )
        ).status,
        404,
      );
      downloadDeps.owner = async () => account.owner;

      // Read with a new service instance and the real storage adapter, not in-memory form state.
      service = new Licensing({
        ...dependencies,
        store: new LicenseStore(counting, table, () => now),
      });
      const rows = (await (await manage()).json()).installations;
      assert.equal(historyReads, 0, "saved dates need no ledger scan");
      assert.equal(
        rows.length,
        2,
        "retry must not reserve a different logical installation",
      );
      assert.equal(
        rows.find((i: any) => i.id === free.installation_id).use,
        "noncommercial",
      );
      assert.equal(
        rows.find((i: any) => i.id === commercial.installation_id).use,
        "commercial",
      );
      assert.equal(
        rows.find((i: any) => i.id === free.installation_id).created_at,
        free.created_at,
        "retry preserves the original start date",
      );
      assert.deepEqual(
        rows.find((i: any) => i.id === commercial.installation_id).selection,
        {
          administrator: { id: 77, login: "confirmed-admin" },
          awsAccountId: "012345678901",
          region: "us-east-1",
        },
      );
      const grant = await client.send(
        new GetItemCommand({
          TableName: table,
          Key: {
            pk: {
              S:
                "installation-download/" +
                createHash("sha256").update(commercial.token).digest("hex"),
            },
            sk: { S: "grant" },
          },
          ConsistentRead: true,
        }),
      );
      assert.equal(
        "selection" in JSON.parse(grant.Item!.data.S!),
        false,
        "display metadata stays on the canonical installation, not download grants",
      );
      const raw = await client.send(
        new GetItemCommand({
          TableName: table,
          Key: {
            pk: { S: `installation/${free.installation_id}` },
            sk: { S: "value" },
          },
          ConsistentRead: true,
        }),
      );
      assert.equal(JSON.parse(raw.Item!.data.S!).use, "noncommercial");
      assert.equal(
        JSON.parse(raw.Item!.data.S!).release.release_id,
        free.release_id,
      );
      assert.equal("use" in (await accounts.account(account.id)), false);
      const personal = await connect(free.installation_id),
        work = await connect(commercial.installation_id);
      assert.equal(personal.shown.use, "noncommercial");
      assert.equal(personal.license.status, "noncommercial");
      assert.equal(work.license.status, "trial_not_started");
      assert.equal(
        (
          await handleInstallationDownload(
            request("/api/account/install", {
              use: "noncommercial",
              confirmed: true,
              installation_id: free.installation_id,
            }),
            downloadDeps,
          )
        ).status,
        409,
      );
      const start = (key: string) =>
        machine(
          request(
            "/api/license/trial-start",
            { started_at: new Date(now).toISOString() },
            key,
            { "idempotency-key": crypto.randomUUID() },
          ),
        );
      assert.equal((await start(personal.key)).status, 409);
      assert.equal(await dependencies.store.get(`trial/${account.id}`), null);
      const activated = await start(work.key);
      assert.equal(activated.status, 200);
      const trial = await activated.json();
      const moreWork = await connect(
        (await launch("commercial")).installation_id,
      );
      assert.equal(moreWork.license.trial_started_at, trial.trial_started_at);
      assert.equal((await read(personal.key)).status, "noncommercial");
      const current = (await (await manage()).json()).installations.find(
        (i: any) => i.id === free.installation_id,
      );
      const edit = {
        installation_id: current.id,
        revision: current.revision,
        use: "commercial",
        confirmed: true,
      };
      assert.equal((await manage(edit, other)).status, 404);
      assert.equal((await manage({ ...edit, confirmed: false })).status, 400);
      assert.equal(
        (await manage(edit, account, { origin: "https://attacker.example" }))
          .status,
        403,
      );
      assert.equal((await manage(edit)).status, 200);
      assert.equal((await manage(edit)).status, 409);
      assert.equal(
        (await read(personal.key)).trial_started_at,
        trial.trial_started_at,
      );
      assert.equal(
        (await read(work.key)).trial_started_at,
        trial.trial_started_at,
      );
      const revision = (await (await manage()).json()).installations.find(
        (i: any) => i.id === current.id,
      ).revision;
      assert.equal(
        (await manage({ ...edit, revision, use: "noncommercial" })).status,
        200,
      );
      const seat = await handleAccount(
        request("/api/account/github/add", {
          revision: account.revision,
          login: "fixture",
          id: 123,
        }),
        {
          owner: async () => account.owner,
          store: () => accounts,
          lookup: async () => ({
            id: 123,
            login: "fixture",
            name: null,
            email: null,
          }),
        },
      );
      assert.equal(seat.status, 200);
      // Retired installer provenance is opaque to ordinary account/license work.
      // Keep it on a completed record beside current and removed installations.
      const connected = (await dependencies.store.get<Installation>(
        `installation/${free.installation_id}`,
      ))!;
      const retiredRelease = {
        ...connected.data.release!,
        installer_interface: 4,
      } as unknown as InstallationRelease;
      await dependencies.store.save([
        change(
          connected.pk,
          { ...connected.data, release: retiredRelease },
          connected,
        ),
      ]);
      const removedID = crypto.randomUUID();
      const retiredSetupID = crypto.randomUUID();
      const retiredSetup: Installation = {
        ...connected.data,
        id: retiredSetupID,
        status: "unlinked",
        release: retiredRelease,
        selection: {
          ...connected.data.selection!,
          awsAccountId: "512345678901",
        },
      };
      delete retiredSetup.keyId;
      delete retiredSetup.keyHash;
      await dependencies.store.save([
        change(`installation/${removedID}`, {
          ...connected.data,
          id: removedID,
          status: "removed",
          release: retiredRelease,
        }),
        change(
          `account/${account.id}`,
          { installation: removedID },
          undefined,
          `installation/${removedID}`,
        ),
        change(`installation/${retiredSetupID}`, retiredSetup),
        change(
          `account/${account.id}`,
          { installation: retiredSetupID },
          undefined,
          `installation/${retiredSetupID}`,
        ),
      ]);
      // Account display is ordinary connection management even when setup
      // provenance is retired. Reporting must never rewrite that provenance.
      const details = {
        github_account: {
          id: 42,
          login: "installed-org",
          type: "Organization",
        },
        dashboard_url: "https://workspace123.lambda-url.us-east-1.on.aws/",
      };
      const beforeReport = (await dependencies.store.get<Installation>(
        connected.pk,
      ))!;
      const report = () =>
        machine(request("/api/license/installation", details, personal.key));
      assert.equal((await report()).status, 200);
      const afterReport = (await dependencies.store.get<Installation>(
        connected.pk,
      ))!;
      assert.deepEqual(afterReport.data, { ...beforeReport.data, details });
      assert.equal((await report()).status, 200);
      assert.deepEqual(
        await dependencies.store.get(connected.pk),
        afterReport,
        "an acknowledged account-details retry must not repin or write",
      );
      assert.deepEqual(
        (await (await manage()).json()).installations.find(
          (item: any) => item.id === free.installation_id,
        ).details,
        details,
      );
      const beforeActions = (await dependencies.store.get<Installation>(
        connected.pk,
      ))!;
      const beforeCurrent = await dependencies.store.get<Installation>(
        `installation/${commercial.installation_id}`,
      );
      const mixedList = await manage();
      assert.equal(mixedList.status, 200);
      const mixedRows = (await mixedList.json()).installations;
      assert.equal(
        mixedRows.find((i: any) => i.id === free.installation_id).status,
        "connected",
      );
      assert.equal(
        mixedRows.find((i: any) => i.id === commercial.installation_id).status,
        "connected",
      );
      assert.equal(
        mixedRows.find((i: any) => i.id === removedID).status,
        "removed",
      );
      assert.equal(
        mixedRows.find((i: any) => i.id === retiredSetupID).cleanup_available,
        false,
        "retired setups must not offer a cleanup that the server rejects",
      );
      assert.equal((await read(personal.key)).status, "noncommercial");
      assert.equal((await read(work.key)).use, "commercial");
      assert.equal(
        (await service.accountTrial(account.id)).trial_started_at,
        trial.trial_started_at,
      );
      const unsupported = (failure: any) =>
        failure.status === 409 &&
        failure.code === "unsupported_installer_interface" &&
        /Preserve AWS state/.test(failure.message);
      await assert.rejects(
        () => service.setupForCleanup(account, free.installation_id),
        unsupported,
      );
      await assert.rejects(
        () => service.setupForCleanup(account, removedID),
        unsupported,
      );
      await assert.rejects(
        () => service.setupForCleanup(account, retiredSetupID),
        unsupported,
      );
      const setupRetry = await handleInstallationDownload(
        request("/api/account/install", {
          use: "noncommercial",
          confirmed: true,
          installation_id: free.installation_id,
        }),
        downloadDeps,
      );
      assert.equal(setupRetry.status, 409);
      assert.equal(
        (await setupRetry.json()).error,
        "unsupported_installer_interface",
      );
      const removeRetired = await safely("remove_retired", () =>
        handleInstallationAccount(
          request("/api/account/installations/remove", {
            installation_id: free.installation_id,
            revision: beforeActions.version,
            confirmed: true,
          }),
          service,
          account,
        ),
      );
      assert.equal(removeRetired.status, 409);
      assert.equal(
        (await removeRetired.json()).error,
        "unsupported_installer_interface",
      );
      assert.deepEqual(
        await dependencies.store.get(connected.pk),
        beforeActions,
        "setup rejection never repins or mutates the saved record",
      );
      assert.deepEqual(
        await dependencies.store.get(
          `installation/${commercial.installation_id}`,
        ),
        beforeCurrent,
      );
      const changeRetiredUse = await manage({
        installation_id: free.installation_id,
        revision: beforeActions.version,
        use: "commercial",
        confirmed: true,
      });
      assert.equal(changeRetiredUse.status, 200);
      const changedUse = (await dependencies.store.get<Installation>(
        connected.pk,
      ))!;
      assert.deepEqual(changedUse.data.release, retiredRelease);
      assert.equal(
        (
          await manage({
            installation_id: free.installation_id,
            revision: changedUse.version,
            use: "noncommercial",
            confirmed: true,
          })
        ).status,
        200,
      );
      await service.disconnect(
        (await accounts.workspace(account.owner)).account,
        free.installation_id,
      );
      const reconnected = await connect(free.installation_id);
      assert.equal(reconnected.license.status, "noncommercial");
      assert.equal(reconnected.shown.use, "noncommercial");
      assert.deepEqual(
        (await dependencies.store.get<Installation>(connected.pk))!.data
          .release,
        retiredRelease,
        "disconnect/reconnect preserves opaque installer provenance",
      );
      assert.equal((await accounts.workspace(account.owner)).github.length, 1);
      assert.equal(
        (await service.accountTrial(account.id)).trial_started_at,
        trial.trial_started_at,
      );
      assert.equal((await read(work.key)).use, "commercial");
      // A manually installed instance can declare its use at its first authenticated approval.
      assert.equal(
        (await connect(crypto.randomUUID(), "noncommercial")).license.status,
        "noncommercial",
      );
    } finally {
      client.destroy();
    }
  },
);
