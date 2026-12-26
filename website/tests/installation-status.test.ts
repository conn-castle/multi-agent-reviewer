import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { createHash, randomUUID } from "node:crypto";
import {
  CreateTableCommand,
  DynamoDBClient,
  ScanCommand,
} from "@aws-sdk/client-dynamodb";
import { updateNotice } from "../lib/installation-details.ts";
import { LicenseStore, change } from "../lib/license-store.ts";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import {
  handleInstallationDownload,
  type InstallationRelease,
} from "../lib/installation-downloads.ts";
import {
  handleInstallationStatus,
  statusToken,
} from "../lib/installation-status.ts";
import { Licensing } from "../lib/licensing.ts";
import {
  handleInstallationAccount,
  handleLicense,
  safely,
} from "../lib/license-http.ts";
import { DownloadRenewals, renewalProof } from "../lib/download-renewal.ts";
const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
const hash = (value: string) =>
  createHash("sha256").update(value).digest("hex");
test(
  "destination reservations and narrow installation reports preserve ownership, ordering, renewal and concurrency across real storage",
  { skip: endpoint ? false : "Requires disposable loopback DynamoDB." },
  async () => {
    assert.ok(
      ["127.0.0.1", "localhost", "[::1]"].includes(new URL(endpoint!).hostname),
    );
    const table = `mar-installation-status-${randomUUID()}`;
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
      maxAttempts: 1,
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
    let now = Date.now();
    let owner: string | null = "report-owner";
    const account = (
      await new DynamoAccountStore(client, table).workspace(owner)
    ).account;
    const store = new LicenseStore(client, table, () => now);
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
    const deps = {
      ...installationDownloads(),
      owner: async () => owner,
      account: async () => account,
      now: () => now,
      limit: async () => {},
      release: async () => release,
      profileReady: async () => {},
      profile: async () => ({ id: 77, login: "administrator", type: "User" }),
    };
    const body = {
      use: "commercial",
      confirmed: true,
      admin_id: 77,
      aws_account_id: "012345678901",
      region: "us-east-1",
    };
    const start = (value: unknown) =>
      handleInstallationDownload(
        new Request("https://multiagentreviewer.com/api/account/install", {
          method: "POST",
          headers: {
            origin: "https://multiagentreviewer.com",
            "content-type": "application/json",
          },
          body: JSON.stringify(value),
        }),
        deps,
      );
    assert.equal(
      (await start({ ...body, aws_account_id: undefined })).status,
      400,
    );
    const raced = await Promise.all([
      start(body),
      start({ ...body, region: "us-east-2" }),
    ]);
    assert.deepEqual(raced.map((r) => r.status).sort(), [200, 409]);
    const winner = await raced.find((r) => r.status === 200)!.json();
    const duplicate = await raced.find((r) => r.status === 409)!.json();
    assert.equal(duplicate.installation_id, winner.installation_id);
    const all = await client.send(new ScanCommand({ TableName: table }));
    assert.equal(
      all.Items!.filter((i) => i.pk.S?.startsWith("installation-download/"))
        .length,
      1,
      "losing concurrent request must mint no download",
    );
    assert.equal(
      all.Items!.filter((i) => i.pk.S?.startsWith("installation-status-key/"))
        .length,
      1,
      "losing concurrent request must mint no status credential",
    );
    const persisted = await store.get<any>(
      `installation/${winner.installation_id}`,
    );
    assert.equal(persisted!.data.selection.awsAccountId, body.aws_account_id);
    const again = await start({ ...body, region: "eu-west-1" });
    assert.equal(again.status, 409);
    assert.equal((await again.json()).installation_id, winner.installation_id);
    const token = statusToken(hash(winner.token));
    // Exercise the actual packaged customer reporter against the vendor HTTP
    // receiver, including its domain-separated credential and wire field names.
    const producer = spawnSync(
      "python3",
      [
        "-B",
        "-c",
        `
import json,os,sys
sys.path.insert(0,'internal/browserinstall/assets')
from status_test import Status
fixture=Status();fixture.setUp()
try:
    m=fixture.mod
    c=m.read('control');c['installation']=os.environ['MAR_TEST_INSTALLATION'];m.write('control',c,True)
    os.environ['MAR_INSTALLATION_ID']=c['installation'];os.environ['MAR_DOWNLOAD_TOKEN']=os.environ['MAR_TEST_DOWNLOAD']
    fixture.state('starting',1)
    m.handler({},None)
    args=fixture.vendor.call_args.args
    print('MAR_RESULT '+json.dumps({'body':args[1],'token':args[2]}))
finally:fixture.doCleanups()
`,
      ],
      {
        cwd: fileURLToPath(new URL("../../", import.meta.url)),
        env: {
          ...process.env,
          MAR_TEST_INSTALLATION: winner.installation_id,
          MAR_TEST_DOWNLOAD: winner.token,
        },
        encoding: "utf8",
        timeout: 10000,
      },
    );
    assert.equal(producer.status, 0, producer.stderr);
    // Handlers also log to stdout, so the result line carries a marker.
    const customer = JSON.parse(
      producer.stdout
        .split("\n")
        .find((line) => line.startsWith("MAR_RESULT "))!
        .slice(11),
    );
    assert.equal(
      customer.token,
      token,
      "actual Python reporting capability must match the saved vendor credential",
    );
    const report = customer.body;
    assert.equal(report.installation_id, winner.installation_id);
    assert.equal(report.stage, "setup_started");
    const send = (value: unknown = report, key = token) =>
      handleInstallationStatus(
        new Request(
          "https://multiagentreviewer.com/api/installation-downloads/status",
          {
            method: "POST",
            headers: {
              authorization: `Bearer ${key}`,
              "content-type": "application/json",
            },
            body: JSON.stringify(value),
          },
        ),
        store,
        deps,
      );
    const get = () =>
      handleInstallationStatus(
        new Request(
          `https://multiagentreviewer.com/api/account/installations/${winner.installation_id}/progress`,
        ),
        store,
        deps,
        winner.installation_id,
      );
    assert.deepEqual(await (await get()).json(), {
      progress: null,
      server_time: new Date(now).toISOString(),
    });
    assert.equal(
      (await send(report, winner.token)).status,
      401,
      "download access is not a status credential",
    );
    assert.equal(
      (await send({ ...report, installation_id: randomUUID() })).status,
      403,
    );
    assert.equal(
      (await send({ ...report, release_id: "b".repeat(64) })).status,
      403,
    );
    assert.equal(
      (await send({ ...report, message: "private log" })).status,
      400,
    );
    assert.equal(
      (await send({ ...report, observed_at: report.observed_at + " private" }))
        .status,
      400,
    );
    assert.equal(
      (await send({ ...report, stage: "installed_and_billed" })).status,
      400,
    );
    // Status is a current installer action, even while ordinary account listing
    // remains available for completed records with opaque retired provenance.
    const originalSetup = (await store.get<any>(
      `installation/${winner.installation_id}`,
    ))!;
    await store.save([
      change(
        originalSetup.pk,
        {
          ...originalSetup.data,
          release: { ...originalSetup.data.release, installer_interface: 4 },
        },
        originalSetup,
      ),
    ]);
    const retiredSetup = (await store.get<any>(originalSetup.pk))!;
    const retiredStatus = await send();
    assert.equal(retiredStatus.status, 409);
    const retiredStatusBody = await retiredStatus.json();
    assert.equal(retiredStatusBody.error, "unsupported_installer_interface");
    assert.doesNotMatch(retiredStatusBody.message, /interface5/i);
    assert.deepEqual(await store.get(originalSetup.pk), retiredSetup);
    assert.equal(
      await store.get(`installation-progress/${winner.installation_id}`),
      null,
    );
    await store.save([
      change(originalSetup.pk, originalSetup.data, retiredSetup),
    ]);
    assert.equal((await send()).status, 200);
    now += 60000;
    assert.equal((await send()).status, 200);
    let view = await (await get()).json();
    assert.equal(view.progress.observed_at, report.observed_at);
    assert.equal(
      view.progress.received_at,
      new Date(now).toISOString(),
      "heartbeat renews receipt, not observation",
    );
    for (const message of [
      "Preparing review tools",
      "Download interrupted. Retrying automatically.",
    ]) {
      const sequence = message === "Preparing review tools" ? 2 : 3;
      const response = await send({
        ...report,
        stage: "installing",
        sequence,
        message,
      });
      assert.equal(response.status, 200);
      const saved = await store.get<any>(
        `installation-progress/${winner.installation_id}`,
      );
      assert.equal(saved!.data.message, message);
      assert.equal(
        (
          await send({
            ...report,
            stage: "installing",
            sequence,
            message:
              "Preparing review tools" === message
                ? "Download interrupted. Retrying automatically."
                : "Preparing review tools",
          })
        ).status,
        409,
      );
    }
    const github = {
      ...report,
      stage: "github_setup",
      sequence: 4,
      observed_at: new Date(now).toISOString(),
    };
    assert.equal((await send(github)).status, 200);
    // The verified outcome follows its phase write: the same version adds
    // only an opaque envelope, which the owner reads back unchanged.
    const handoff = "v1." + "A".repeat(80);
    assert.equal((await send({ ...github, handoff })).status, 200);
    assert.equal((await (await get()).json()).progress.handoff, handoff);
    // A late exact repeat without the optional envelope is still a heartbeat
    // and keeps it; a new envelope for the same report replaces it.
    now += 30000;
    assert.equal((await send(github)).status, 200);
    view = await (await get()).json();
    assert.equal(view.progress.handoff, handoff);
    assert.equal(view.progress.received_at, new Date(now).toISOString());
    const resealed = "v1." + "B".repeat(80);
    assert.equal((await send({ ...github, handoff: resealed })).status, 200);
    assert.equal((await (await get()).json()).progress.handoff, resealed);
    assert.equal(
      (await send({ ...github, handoff: "https://private.example/setup" }))
        .status,
      400,
    );
    assert.equal(
      (await send({ ...github, stage: "aws_complete" })).status,
      409,
    );
    assert.deepEqual(await (await send()).json(), { accepted: false });
    view = await (await get()).json();
    assert.equal(view.progress.stage, "github_setup");
    assert.equal(
      view.progress.handoff,
      resealed,
      "older reports change nothing",
    );
    // Losing a build must not erase AWS/GitHub milestones. A retry and a
    // subsequent generic failure also keep the last confirmed steps.
    assert.equal(
      (await send({ ...report, stage: "confirm_installation", sequence: 5 }))
        .status,
      200,
    );
    const stopped = {
      ...report,
      stage: "needs_attention",
      sequence: 6,
      reason: "review_infrastructure_failed",
    };
    assert.equal((await send(stopped)).status, 200);
    view = await (await get()).json();
    assert.equal(view.progress.completed_steps, 2);
    assert.equal(view.progress.reason, "review_infrastructure_failed");
    assert.equal(
      (await send({ ...stopped, reason: "account_connection_failed" })).status,
      409,
    );
    assert.equal(
      (await send({ ...stopped, reason: "private log with arn:aws:..." }))
        .status,
      400,
    );
    assert.equal(
      (await send({ ...report, completed_steps: 3, sequence: 7 })).status,
      400,
    );
    assert.equal(
      (await send({ ...report, stage: "installing", sequence: 7 })).status,
      200,
    );
    assert.equal(
      (await send({ ...report, stage: "needs_attention", sequence: 8 })).status,
      200,
    );
    assert.equal((await (await get()).json()).progress.completed_steps, 2);

    now += 9 * 3600_000;
    const complete = {
      ...report,
      stage: "aws_complete",
      sequence: 9,
      observed_at: new Date(now).toISOString(),
    };
    assert.equal(
      (await send(complete)).status,
      200,
      "status authority survives eight-hour download expiry",
    );
    assert.equal(
      (await (await get()).json()).progress.handoff,
      undefined,
      "a newer report carries only its own envelope",
    );
    const expired = await handleInstallationDownload(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/worker",
        { headers: { authorization: `Bearer ${winner.token}` } },
      ),
      deps,
    );
    assert.equal(
      expired.status,
      401,
      "status reporting must not revive download access",
    );
    owner = null;
    assert.equal((await get()).status, 401);
    owner = "other-owner";
    assert.equal((await get()).status, 404);
    owner = account.owner;
    // A fresh owner-approved download renewal also provisions status-only access;
    // existing reporting credentials keep their limited authority through renewal.
    const renewals = new DownloadRenewals(store, deps, {
      encrypt: async (x) => x,
      decrypt: async (x) => x,
    });
    const renewalId = randomUUID(),
      claim = "c".repeat(43);
    await renewals.create(
      {
        request_id: renewalId,
        installation_id: winner.installation_id,
        release_id: release.release_id,
        claim_digest: hash(claim),
        renewal_proof: renewalProof(hash(winner.token)),
      },
      "127.0.0.1",
    );
    const renewalSetup = (await store.get(
      `installation/${winner.installation_id}`,
    ))!;
    await renewals.approve(renewalId, 0, renewalSetup.version, account);
    const delivery = await renewals.claim(renewalId, claim);
    assert.equal(
      (
        await send(
          { ...complete, sequence: 10 },
          statusToken(hash((delivery as { token: string }).token)),
        )
      ).status,
      200,
    );
    assert.equal((await send({ ...complete, sequence: 11 })).status, 200);
    // Automatic linking or a purpose change can save the installation while a
    // report is in flight. The report still lands on a fresh installation read.
    const save = store.save.bind(store);
    let installationSaved = false;
    store.save = (async (...args: Parameters<typeof save>) => {
      if (!installationSaved) {
        installationSaved = true;
        const saved = (await store.get(
          `installation/${winner.installation_id}`,
        ))!;
        await save([change(saved.pk, saved.data, saved)]);
      }
      return save(...args);
    }) as typeof store.save;
    assert.equal((await send({ ...complete, sequence: 11 })).status, 200);
    assert.ok(installationSaved);
    store.save = save;
    const after = await store.get<any>(
      `installation/${winner.installation_id}`,
    );
    assert.equal(after!.data.status, "unlinked");
    assert.equal(after!.data.selection.administrator.id, 77);
    assert.equal(
      await store.get(`trial/${account.id}`),
      null,
      "status must not start a trial",
    );

    // Abandonment cleanup is an owner action, not AWS deletion. Exercise it
    // through the same HTTP boundary as the account UI, against real storage.
    const accounts = new DynamoAccountStore(client, table);
    const outside = (await accounts.workspace("outside-owner")).account;
    const unavailable = async (): Promise<never> => {
      throw Error("No external key issuance expected during removal");
    };
    let service = new Licensing({
      store,
      now: () => now,
      account: (id) => accounts.account(id),
      origin: "https://multiagentreviewer.com",
      keys: {
        create: unavailable,
        verify: unavailable,
        get: unavailable,
        list: unavailable,
        revoke: unavailable,
      },
      delivery: { encrypt: async (x) => x, decrypt: async (x) => x },
    });
    const cleanupBefore = await service.setupForCleanup(
      account,
      winner.installation_id,
    );
    assert.equal(
      cleanupBefore.aws_reported,
      true,
      "known AWS work requires the resource cleanup guide",
    );
    const remove = (
      revision: number,
      who = account,
      origin = "https://multiagentreviewer.com",
      confirmed = true,
    ) =>
      safely("installation_account", () =>
        handleInstallationAccount(
          new Request(
            "https://multiagentreviewer.com/api/account/installations/remove",
            {
              method: "POST",
              headers: { origin, "content-type": "application/json" },
              body: JSON.stringify({
                installation_id: winner.installation_id,
                revision,
                confirmed,
              }),
            },
          ),
          service,
          who,
        ),
      );
    assert.equal((await remove(cleanupBefore.revision, outside)).status, 404);
    assert.equal(
      (
        await remove(
          cleanupBefore.revision,
          account,
          "https://attacker.example",
        )
      ).status,
      403,
    );
    assert.equal(
      (await remove(cleanupBefore.revision, account, undefined, false)).status,
      400,
    );
    const link = await service.create(
      winner.installation_id,
      "unfinished installation",
      "203.0.113.8",
    );
    await service.approve(link.link_id, account);
    assert.equal(
      (await remove(cleanupBefore.revision)).status,
      409,
      "a stale cleanup page cannot discard a newer connection decision",
    );
    const cleanup = await service.setupForCleanup(
      account,
      winner.installation_id,
    );
    assert.equal(cleanup.status, "pending");
    const removed = await remove(cleanup.revision);
    assert.equal(removed.status, 200);
    assert.deepEqual((await removed.json()).installations, []);
    assert.equal(
      (await remove(cleanup.revision)).status,
      200,
      "retry after a lost response is idempotent",
    );
    service = new Licensing({
      ...service.deps,
      store: new LicenseStore(client, table, () => now),
    });
    assert.equal(
      (await service.setupForCleanup(account, winner.installation_id)).status,
      "removed",
      "cleanup instructions remain bookmarkable across service restarts",
    );
    assert.equal((await get()).status, 404);
    assert.equal(
      (await send({ ...complete, sequence: 12 })).status,
      403,
      "removed setup cannot continue reporting",
    );
    const claimResult = await handleLicense(
      new Request(
        `https://multiagentreviewer.com/api/installation-links/${link.link_id}/claim`,
        {
          method: "POST",
          headers: { authorization: `Bearer ${link.claim_secret}` },
        },
      ),
      async () => service,
    );
    assert.equal(
      claimResult.status,
      403,
      "a pending private connection grant is cancelled atomically",
    );
    await assert.rejects(
      service.create(winner.installation_id, "stale AWS setup", "203.0.113.9"),
      (failure) => (failure as any).code === "setup_removed",
    );
    // A stale Retry installation tab reports the removal, not a connection.
    const retried = await start({
      ...body,
      installation_id: winner.installation_id,
    });
    assert.equal(retried.status, 410);
    assert.equal((await retried.json()).error, "setup_removed");
    const staleDownload = await handleInstallationDownload(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/worker",
        {
          headers: {
            authorization: `Bearer ${(delivery as { token: string }).token}`,
          },
        },
      ),
      deps,
    );
    assert.equal(
      staleDownload.status,
      401,
      "unexpired download grants cannot revive a removed setup",
    );
    const fresh = await start(body);
    assert.equal(
      fresh.status,
      200,
      "removal frees the AWS destination for a deliberate fresh installation",
    );
    assert.notEqual(
      (await fresh.json()).installation_id,
      winner.installation_id,
    );
    assert.equal(
      await store.get(`trial/${account.id}`),
      null,
      "removal does not alter the trial",
    );

    // Older installations without browser setup records can also be abandoned before credential delivery.
    const nativeID = randomUUID();
    const native = await service.create(
      nativeID,
      "CLI installation",
      "203.0.113.10",
    );
    await service.approve(native.link_id, account, false, "noncommercial");
    const nativeCleanup = await service.setupForCleanup(account, nativeID);
    assert.equal(nativeCleanup.selection, null);
    assert.equal(nativeCleanup.label, "CLI installation");
    const malformed = await store.get<any>(`installation/${nativeID}`);
    let current = malformed!;
    for (const invalid of [
      { ...malformed!.data, createdAt: undefined },
      { ...malformed!.data, status: "unlinked", selection: undefined },
    ]) {
      await store.save([change(current.pk, invalid, current)]);
      current = (await store.get<any>(current.pk))!;
      for (const read of [
        () => service.installations(account),
        () => service.setupForCleanup(account, nativeID),
      ]) {
        await assert.rejects(
          read,
          (failure: any) =>
            failure.name === "InvalidInstallationRecordError" &&
            failure.installationID === nativeID,
        );
      }
    }
    await store.save([change(current.pk, malformed!.data, current)]);
    const restored = await service.setupForCleanup(account, nativeID);
    await service.removeSetup(account, nativeID, restored.revision);
    assert.equal(
      (await service.setupForCleanup(account, nativeID)).status,
      "removed",
    );
  },
);

test("workspace update alerts distinguish paused updates from catalog failures", () => {
  for (const [phase, available, blocker, expected] of [
    ["", "", "", ""],
    ["", "v2.0.0", "", "MAR v2.0.0 available"],
    ["backup", "v2.0.0", "", "MAR update in progress"],
    ["checks_failed", "v2.0.0", "", "MAR update needs attention"],
    ["", "", "Catalog unavailable", "MAR update check failed"],
  ]) {
    assert.equal(updateNotice({ phase, available, blocker }), expected);
  }
});
