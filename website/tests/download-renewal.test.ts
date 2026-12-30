import {
  installationRelease,
  downloadFixture,
} from "./installation-fixture.ts";
import {
  dynamoTable,
  skipDynamo,
  configureDynamo,
} from "./dynamodb-fixture.ts";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";
import test from "node:test";
import { createHash, randomUUID } from "node:crypto";
import { DeleteItemCommand } from "@aws-sdk/client-dynamodb";
import { getItem, queryItems } from "../lib/dynamodb.ts";
import { isUUIDv4 } from "../lib/identifiers.ts";
import { LicenseStore, change } from "../lib/license-store.ts";
import { DynamoAccountStore } from "../lib/account-store.ts";
import {
  DownloadRenewals,
  handleDownloadRenewal,
  renewalProof,
} from "../lib/download-renewal.ts";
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
const hash = (s: string) => createHash("sha256").update(s).digest("hex");
test(
  "only the installation's own AWS setup can request a fresh download renewal, which crosses real storage/HTTP boundaries atomically without license linkage or expired-token revival",
  { skip: skipDynamo },
  async () => {
    const { client, table } = await dynamoTable("download-renewal", 1);
    configureDynamo(table);
    let now = Date.now();
    const store = new LicenseStore(client, table, () => now);
    const account = (
      await new DynamoAccountStore(client, table).workspace("google-owner")
    ).account;
    const release = installationRelease();
    const deps: DownloadDependencies = {
      ...downloadFixture(account, release, () => now),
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
        async () => ({ service }),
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
        async () => ({ service, account: owner }),
      );
    const previewOf = (requestId: string) =>
      handleDownloadRenewal(
        new Request(
          `https://multiagentreviewer.com/api/account/download-renewal?id=${requestId}`,
        ),
        async () => ({ service, account }),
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
      async () => ({ store, deps }),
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
    const retiredRenewalBody = await retiredRenewal.json();
    assert.equal(retiredRenewalBody.error, "unsupported_installer_interface");
    assert.doesNotMatch(retiredRenewalBody.message, /interface5/i);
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
    // The current release is available, but the saved VersionId has no bucket.
    deps.release = async (saved) =>
      saved?.artifacts.worker.version ? null : release;
    assert.equal(
      (await (await browser(approval)).json()).error,
      "installer_not_ready",
    );
    deps.release = async () => release;
    // Race each revision after preview but before the approval transaction.
    const ready = deps.profileReady;
    for (const pk of [`download-renewal/${id}`, originalSetup.pk]) {
      const row = (await store.get(pk))!;
      deps.profileReady = () => store.save([change(pk, row.data, row)]);
      assert.equal(
        (await (await browser(approval)).json()).error,
        "connection_changed",
      );
      const current = await service.preview(id, account);
      assert.equal(current.saved.data.status, "pending");
      approval.revision = current.saved.version;
      approval.installation_revision = current.installation.version;
    }
    deps.profileReady = ready;
    for (const token of encrypted.values())
      assert.equal((await download(token)).status, 401);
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
    const ledger = await queryItems(
      client,
      table,
      `account/${account.id}`,
      { prefix: "download/" },
      (item) => item,
    );
    assert.equal(ledger.length, 2, "one launch and one renewal ledger entry");
    const requestedAt = new Date(now).toISOString();
    const fields = {
      account: account.id,
      installation: launch.installation_id,
      release: release.release_id,
      requestedAt,
    };
    const suffix = ledger[0].sk.S!.split("/").at(-1);
    assert.ok(isUUIDv4(suffix));
    const { data, version, ...renewed } = ledger[1];
    assert.equal(version.N, "0");
    assert.deepEqual(JSON.parse(data.S!), fields);
    for (const [item, at, end] of [
      [ledger[0], launch.created_at, suffix],
      [renewed, requestedAt, id],
    ] as const)
      assert.deepEqual(item, {
        pk: { S: `account/${account.id}` },
        sk: { S: `download/${at}/${end}` },
        account: { S: account.id },
        installation: { S: launch.installation_id },
        release: { S: release.release_id },
        requestedAt: { S: at },
      });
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
    const grant = (await getItem(
      client,
      table,
      `installation-download/${hash(delivered.token)}`,
      "grant",
    ))!;
    assert.equal(grant.version.N, "0");
    assert.equal(grant.expiresAt.N, String(delivered.expires_at));
    assert.deepEqual(JSON.parse(grant.data.S!), {
      ...fields,
      release,
      use: "commercial",
      owner: account.owner,
      expiresAt: delivered.expires_at,
    });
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
