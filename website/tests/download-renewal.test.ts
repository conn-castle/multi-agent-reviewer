import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";
import test from "node:test";
import { createHash, randomUUID } from "node:crypto";
import {
  DynamoDBClient,
  CreateTableCommand,
  DeleteItemCommand,
  QueryCommand,
} from "@aws-sdk/client-dynamodb";
import { LicenseStore, change } from "../lib/license-store.ts";
import { DynamoAccountStore } from "../lib/account-store.ts";
import {
  DownloadRenewals,
  handleDownloadRenewal,
  renewalProof,
} from "../lib/download-renewal.ts";
import { installationDownloads } from "../lib/installation-downloads-aws.ts";
import {
  handleInstallationDownload,
  type DownloadDependencies,
  type InstallationRelease,
} from "../lib/installation-downloads.ts";
import {
  handleInstallationStatus,
  statusToken,
} from "../lib/installation-status.ts";
import type { Installation } from "../lib/licensing.ts";
import { AccountError } from "../lib/account.ts";
const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
const hash = (s: string) => createHash("sha256").update(s).digest("hex");
test(
  "only the installation's own AWS setup can request a fresh download renewal, which crosses real storage/HTTP boundaries atomically without license linkage or expired-token revival",
  { skip: endpoint ? false : "Requires disposable loopback DynamoDB." },
  async () => {
    assert.ok(
      ["localhost", "127.0.0.1", "[::1]"].includes(new URL(endpoint!).hostname),
    );
    const table = `mar-download-renewal-${randomUUID()}`;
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
      maxAttempts: 1,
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
    const store = new LicenseStore(client, table, () => now);
    const account = (
      await new DynamoAccountStore(client, table).workspace("google-owner")
    ).account;
    const release: InstallationRelease = {
      installer_interface: 5,
      version: "v1.2.3",
      qualified: true,
      release_id: "a".repeat(64),
      template_url: "https://release.s3.amazonaws.com/starter.json",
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
    const deps: DownloadDependencies = {
      ...installationDownloads(),
      now: () => now,
      owner: async () => account.owner,
      account: async () => account,
      limit: async () => {},
      release: async () => release,
      profileReady: async () => {},
      profile: async () => ({ id: 77, login: "administrator", type: "User" }),
      sign: async () => "https://private.s3.amazonaws.com/file",
    };
    // The actual signed-in launch transaction issues the bearer that the AWS
    // starter receives and derives its renewal proof from.
    const launch = await (
      await handleInstallationDownload(
        new Request("https://multiagentreviewer.com/api/account/install", {
          method: "POST",
          headers: {
            origin: "https://multiagentreviewer.com",
            "content-type": "application/json",
          },
          body: JSON.stringify({
            use: "commercial",
            confirmed: true,
            admin_id: 77,
            aws_account_id: "012345678901",
            region: "us-east-1",
          }),
        }),
        deps,
      )
    ).json();
    // Feed the actual customer starter and progress request into the vendor
    // HTTP boundary: cross-language proof/UUID/digest drift fails here.
    const producer = spawnSync(
      "python3",
      [
        "-B",
        "-c",
        `
import json,os,sys
from unittest.mock import patch
sys.path.insert(0,'internal/browserinstall/assets')
from start_test import Controls
fixture=Controls()
fixture.setUp()
try:
    os.environ['MAR_INSTALLATION_ID']=os.environ['MAR_TEST_INSTALLATION']
    fixture.event['ResourceProperties'].update(InstallationID=os.environ['MAR_TEST_INSTALLATION'],DownloadToken=os.environ['MAR_TEST_DOWNLOAD'])
    control=fixture.create()
    module=fixture.modules['progress']
    sent=[]
    def vendor(path,value,token=None):
        sent.append(value)
        return 201,{'request_id':value['request_id'],'approval_url':module.VENDOR+'/account/download-renewal?id='+value['request_id']},{}
    with patch.object(module,'vendor',side_effect=vendor):
        module.request_renewal(control)
    print('MAR_RESULT '+json.dumps({'body':sent[0],'claim_secret':module.renewal_record(control)[1]['secret']}))
finally:
    fixture.doCleanups()
`,
      ],
      {
        cwd: fileURLToPath(new URL("../../", import.meta.url)),
        env: {
          ...process.env,
          MAR_TEST_INSTALLATION: launch.installation_id,
          MAR_TEST_DOWNLOAD: launch.token,
        },
        encoding: "utf8",
        timeout: 10_000,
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
    const request = customer.body,
      secret = customer.claim_secret,
      id = request.request_id;
    assert.equal(request.installation_id, launch.installation_id);
    assert.equal(request.release_id, release.release_id);
    const encrypted = new Map<string, string>();
    const service = new DownloadRenewals(store, deps, {
      encrypt: async (token, id) => {
        const cipher = `cipher:${id}:${hash(token)}`;
        encrypted.set(cipher, token);
        return cipher;
      },
      decrypt: async (cipher, id) => {
        assert.ok(cipher.startsWith(`cipher:${id}:`));
        return encrypted.get(cipher)!;
      },
    });
    // Distinct client addresses keep the per-address limit out of this case.
    let address = 0;
    const machine = (value: unknown) =>
      handleDownloadRenewal(
        new Request(
          "https://multiagentreviewer.com/api/installation-downloads/renewal",
          {
            method: "POST",
            headers: {
              "Content-Type": "application/json",
              "X-Forwarded-For": `127.0.0.${++address % 250}`,
            },
            body: JSON.stringify(value),
          },
        ),
        service,
      );
    const browser = (
      value: unknown,
      origin = "https://multiagentreviewer.com",
      owner = account,
    ) =>
      handleDownloadRenewal(
        new Request(
          "https://multiagentreviewer.com/api/account/download-renewal",
          {
            method: "POST",
            headers: { "Content-Type": "application/json", Origin: origin },
            body: JSON.stringify(value),
          },
        ),
        service,
        owner,
      );
    const previewOf = (requestId: string) =>
      handleDownloadRenewal(
        new Request(
          `https://multiagentreviewer.com/api/account/download-renewal?id=${requestId}`,
        ),
        service,
        account,
      );
    const download = (token: string) =>
      handleInstallationDownload(
        new Request(
          "https://multiagentreviewer.com/api/installation-downloads/worker",
          { headers: { Authorization: `Bearer ${token}` } },
        ),
        deps,
      );
    // The launch bearer expires and its grant row is deleted (table TTL); the
    // Create's renewal proof stays valid on its own durable record.
    now += 8 * 3600_000 + 1000;
    assert.equal((await download(launch.token)).status, 401);
    await client.send(
      new DeleteItemCommand({
        TableName: table,
        Key: {
          pk: { S: `installation-download/${hash(launch.token)}` },
          sk: { S: "grant" },
        },
      }),
    );
    // Knowing the IDs, a status credential or a launch bearer used directly is
    // not proof. Every failure is the same 401 and creates no approval link.
    const refusals = [
      { renewal_proof: undefined },
      { renewal_proof: "short" },
      { renewal_proof: "r".repeat(43) },
      { renewal_proof: statusToken(hash(launch.token)) },
      { renewal_proof: launch.token },
      { installation_id: randomUUID() },
      { release_id: "b".repeat(64) },
    ];
    const bodies = new Set<string>();
    for (const variant of refusals) {
      const attempt = randomUUID();
      const response = await machine({
        ...request,
        request_id: attempt,
        ...variant,
      });
      assert.equal(response.status, 401, JSON.stringify(variant));
      const body = await response.json();
      assert.equal(body.approval_url, undefined);
      const { request_id: _correlation, ...answer } = body;
      bodies.add(JSON.stringify(answer));
      assert.equal(await store.get(`download-renewal/${attempt}`), null);
    }
    assert.equal(bodies.size, 1, "no installation existence oracle");
    assert.equal(
      (await machine({ ...request, claim_digest: "not-a-digest" })).status,
      400,
    );
    // The proof itself carries no download or status authority.
    assert.equal((await download(request.renewal_proof)).status, 401);
    const statusAttempt = await handleInstallationStatus(
      new Request(
        "https://multiagentreviewer.com/api/installation-downloads/status",
        {
          method: "POST",
          headers: {
            authorization: `Bearer ${request.renewal_proof}`,
            "content-type": "application/json",
          },
          body: "{}",
        },
      ),
      store,
      deps,
    );
    assert.equal(statusAttempt.status, 401);
    const first = await (await machine(request)).json();
    assert.equal(
      first.approval_url,
      `https://multiagentreviewer.com/account/download-renewal?id=${id}`,
    );
    assert.equal((await machine(request)).status, 201);
    assert.equal(
      (await machine({ ...request, renewal_proof: undefined })).status,
      401,
      "a repeat is proven again",
    );
    assert.equal(
      (await machine({ ...request, claim_digest: "f".repeat(64) })).status,
      409,
    );
    assert.equal(
      (await machine({ request_id: id, claim_secret: secret })).status,
      202,
    );
    const originalSetup = (await store.get<Installation>(
      `installation/${launch.installation_id}`,
    ))!;
    await store.save([
      change(
        originalSetup.pk,
        {
          ...originalSetup.data,
          release: {
            ...originalSetup.data.release!,
            installer_interface: 4,
          } as unknown as InstallationRelease,
        },
        originalSetup,
      ),
    ]);
    const retiredSetup = (await store.get<Installation>(originalSetup.pk))!;
    const retiredRenewal = await previewOf(id);
    assert.equal(retiredRenewal.status, 409);
    assert.equal(
      (await retiredRenewal.json()).error,
      "unsupported_installer_interface",
    );
    assert.deepEqual(await store.get(originalSetup.pk), retiredSetup);
    await store.save([
      change(originalSetup.pk, originalSetup.data, retiredSetup),
    ]);
    const preview = await (await previewOf(id)).json();
    const approval = {
      request_id: id,
      revision: preview.revision,
      installation_revision: preview.installation_revision,
      confirmed: true,
    };
    assert.equal(
      (await browser(approval, "https://attacker.invalid")).status,
      403,
    );
    assert.equal(
      (await browser(approval, undefined, { ...account, owner: "other" }))
        .status,
      404,
    );
    assert.equal((await browser({ ...approval, revision: 44 })).status, 409);
    const concurrent = await Promise.all([
      browser(approval),
      browser(approval),
    ]);
    assert.ok(concurrent.some((response) => response.status === 200));
    assert.ok(
      concurrent.every((response) => [200, 409].includes(response.status)),
    );
    for (const response of concurrent) {
      const browserBody = JSON.stringify(await response.json());
      for (const token of encrypted.values())
        assert.equal(browserBody.includes(token), false);
    }
    const ledger = await client.send(
      new QueryCommand({
        TableName: table,
        KeyConditionExpression: "pk = :pk AND begins_with(sk, :download)",
        ExpressionAttributeValues: {
          ":pk": { S: `account/${account.id}` },
          ":download": { S: "download/" },
        },
        Select: "COUNT",
      }),
    );
    assert.equal(ledger.Count, 2, "one launch and one renewal ledger entry");
    now += 2100;
    const delivered = await (
      await machine({ request_id: id, claim_secret: secret })
    ).json();
    assert.equal(delivered.installation_id, launch.installation_id);
    assert.equal(delivered.release_id, release.release_id);
    assert.equal(
      delivered.expires_at,
      Math.floor((now - 2100) / 1000) + 8 * 3600,
    );
    assert.equal((await download(delivered.token)).status, 200);
    now += 2100;
    assert.equal(
      (await (await machine({ request_id: id, claim_secret: secret })).json())
        .token,
      delivered.token,
    );
    assert.equal(
      (await machine({ request_id: id, claim_secret: "x".repeat(43) })).status,
      401,
    );
    // A later renewal is still proven by the original Create, not by a chain
    // of renewed bearers.
    assert.equal(
      (
        await machine({
          ...request,
          request_id: randomUUID(),
          renewal_proof: renewalProof(hash(delivered.token)),
        })
      ).status,
      401,
    );
    const secondID = randomUUID(),
      secondSecret = "s".repeat(43);
    assert.equal(
      (
        await machine({
          ...request,
          request_id: secondID,
          claim_digest: hash(secondSecret),
        })
      ).status,
      201,
    );
    const second = await service.preview(secondID, account);
    await service.approve(
      secondID,
      second.saved.version,
      second.installation.version,
      account,
    );
    const renewedAgain = await (
      await machine({ request_id: secondID, claim_secret: secondSecret })
    ).json();
    assert.equal((await download(renewedAgain.token)).status, 200);
    assert.equal(
      (await store.get<Installation>(`installation/${launch.installation_id}`))!
        .data.status,
      "unlinked",
    );
    assert.equal(
      (await store.list(`license-key/${hash(delivered.token)}`)).length,
      0,
    );
    // A pending request saved before creation required proof is never shown
    // for approval, and a proven retry cannot adopt it.
    const legacyID = randomUUID();
    await store.save([
      change(`download-renewal/${legacyID}`, {
        id: legacyID,
        installation: launch.installation_id,
        release: release.release_id,
        claimHash: request.claim_digest,
        status: "pending",
        expires: now + 600_000,
      }),
    ]);
    const legacyPreview = await previewOf(legacyID);
    assert.equal(legacyPreview.status, 409);
    assert.equal((await legacyPreview.json()).error, "renewal_unproven");
    const legacyApproval = await browser({
      request_id: legacyID,
      revision: 0,
      installation_revision: (await store.get(
        `installation/${launch.installation_id}`,
      ))!.version,
      confirmed: true,
    });
    assert.equal((await legacyApproval.json()).error, "renewal_unproven");
    assert.equal(
      (await machine({ ...request, request_id: legacyID })).status,
      409,
    );
    const deniedID = randomUUID();
    assert.equal(
      (await machine({ ...request, request_id: deniedID })).status,
      201,
    );
    const deniedPreview = await service.preview(deniedID, account);
    assert.equal(
      (
        await browser({
          request_id: deniedID,
          revision: deniedPreview.saved.version,
          installation_revision: deniedPreview.installation.version,
          confirmed: true,
          deny: true,
        })
      ).status,
      200,
    );
    const deniedClaim = await machine({
      request_id: deniedID,
      claim_secret: secret,
    });
    assert.equal(deniedClaim.status, 403);
    assert.equal((await deniedClaim.json()).error, "renewal_denied");
    const another = randomUUID();
    await machine({ ...request, request_id: another });
    const next = await service.preview(another, account);
    await store.save([
      change(
        next.installation.pk,
        { ...next.installation.data, status: "connected" },
        next.installation,
      ),
    ]);
    await assert.rejects(
      service.approve(another, 0, next.installation.version, account),
      (error) =>
        error instanceof AccountError && error.code === "installation_changed",
    );
    now += 600_000;
    assert.equal(
      (await machine({ request_id: id, claim_secret: secret })).status,
      410,
    );
    assert.equal((await machine(request)).status, 410);
    assert.equal((await download(launch.token)).status, 401);
    now += 8 * 3600_000;
    assert.equal((await download(delivered.token)).status, 401);
    client.destroy();
  },
);
