import { after, test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import https from "node:https";
import { execFileSync, spawnSync } from "node:child_process";
import { createRequire } from "node:module";
import {
  publishArtifacts,
  prepareArtifactPackage,
  releaseFiles,
  sha256,
  awsCLI,
  readPublic,
  validateArtifactDestination,
} from "./publish-public-artifacts.mjs";
import { changeCatalog } from "./release-catalog.mjs";
const scratchRoot =
  process.env.MAR_PUBLIC_ARTIFACT_TEST_TMPDIR ?? os.tmpdir();
fs.mkdirSync(scratchRoot, { recursive: true });
const scratch = fs.mkdtempSync(
  path.join(scratchRoot, "public-artifacts-test-"),
);
after(() => fs.rmSync(scratch, { recursive: true, force: true }));
const env = {
  ...process.env,
  MAR_VENDOR_ACCOUNT_ID: "555566667777",
  TAG: "v1.2.3",
  GITHUB_REPOSITORY: "conn-castle/multi-agent-reviewer",
  GITHUB_REF: "refs/tags/v1.2.3",
  GITHUB_SHA: "c".repeat(40),
  GITHUB_RUN_ID: "123",
  GITHUB_RUN_ATTEMPT: "1",
};
const digest = "sha256:" + "a".repeat(64),
  bundle = "b".repeat(64);
const pin = (raw) => ({ sha256: sha256(raw), bytes: raw.length });
const encode = (v) => Buffer.from(JSON.stringify(v, null, 2) + "\n");
function stack() {
  return {
    Stacks: [
      {
        StackName: "mar-ecr-public-publisher",
        StackId:
          "arn:aws:cloudformation:us-east-1:555566667777:stack/mar-ecr-public-publisher/fixture-123",
        StackStatus: "UPDATE_COMPLETE",
        Outputs: [
          {
            OutputKey: "ArtifactBucketName",
            OutputValue: "fixture-artifact-bucket",
          },
          {
            OutputKey: "ArtifactDistributionDomainName",
            OutputValue: "d123fixture.cloudfront.net",
          },
          { OutputKey: "ArtifactDistributionId", OutputValue: "E123FIXTURE" },
          { OutputKey: "ReleaseCatalogBucketName", OutputValue: "fixture-catalog" },
          { OutputKey: "StarterBucketName", OutputValue: "fixture-starters" },
        ],
      },
    ],
  };
}
function fixture() {
  const directory = fs.mkdtempSync(path.join(scratch, "case-"));
  const browser = path.join(directory, "browser"),
    notices = path.join(directory, "notices");
  fs.mkdirSync(browser);
  fs.mkdirSync(notices);
  const worker = Buffer.from("original-worker-byte-fixture"),
    release = encode({
      version: env.TAG,
      native_worker_sha256: sha256(worker),
      native_tools: {
        schema: 1,
        providers: Object.fromEntries(
          ["codex", "claude", "antigravity", "grok", "muse"].map((k) => [
            k,
            { version: "fixture" },
          ]),
        ),
      },
      native_recipe: digest,
      prepared_images: Object.fromEntries(
        ["codex", "claude", "antigravity", "grok", "muse"].map((k) => [
          k,
          digest,
        ]),
      ),
      images: { management: "public.ecr.aws/fixture/mar/management@" + digest },
    });
  const manifest = {
    version: env.TAG,
    release_id: bundle,
    installer_interface: 5,
    artifacts: {
      release: { file: "release.json", ...pin(release) },
      worker: { file: "worker", ...pin(worker) },
    },
  };
  for (const [n, raw] of Object.entries({
    worker,
    "release.json": release,
    "manifest.json": encode(manifest),
  }))
    fs.writeFileSync(path.join(browser, n), raw);
  const checksums = path.join(directory, "checksums.txt");
  fs.writeFileSync(checksums, `${sha256(release)}  release.json\n`);
  for (const name of Object.keys(releaseFiles).filter((n) =>
    n.startsWith("third-party/"),
  ))
    fs.writeFileSync(
      path.join(notices, path.basename(name)),
      `original notice ${name}\n`,
    );
  const pkg = path.join(directory, "package");
  prepareArtifactPackage({ browser, notices, checksums, out: pkg, env });
  return {
    directory,
    pkg,
    worker,
    release,
    manifest,
    options: {
      mode: "release",
      package: pkg,
      receipts: path.join(directory, "receipts"),
      env,
    },
  };
}
function transport(mode = "create") {
  const objects = new Map(),
    calls = [],
    publicCalls = [];
  let conflicted = false;
  const aws = (args) => {
    calls.push({ args });
    const arg = (k) => args[args.indexOf(k) + 1];
    if (args[0] === "sts")
      return {
        Account: mode === "wrong-account" ? "333344445555" : "555566667777",
        Arn:
          mode === "sso"
            ? "arn:aws:sts::555566667777:assumed-role/AWSReservedSSO_AdministratorAccess_123/operator"
            : mode === "wrong-role"
              ? "arn:aws:sts::555566667777:assumed-role/Other/session"
              : "arn:aws:sts::555566667777:assumed-role/MarECRPublicPublisher/mar-release-123",
      };
    if (args[0] === "cloudformation") {
      const v = stack();
      if (mode === "missing-outputs") v.Stacks[0].Outputs = [];
      return v;
    }
    assert.equal(args[0], "s3api");
    const key = arg("--key");
    assert.equal(arg("--bucket"), "fixture-artifact-bucket");
    assert.equal(arg("--expected-bucket-owner"), "555566667777");
    if (args[1] === "put-object") {
      assert.equal(arg("--if-none-match"), "*");
      assert.equal(arg("--server-side-encryption"), "AES256");
      assert.equal(arg("--checksum-algorithm"), "SHA256");
      const raw = fs.readFileSync(arg("--body"));
      assert.equal(
        Buffer.from(arg("--checksum-sha256"), "base64").toString("hex"),
        sha256(raw),
      );
      if (mode === "403" || (mode === "partial" && objects.size === 2))
        throw Object.assign(new Error("AWS put denied (AccessDenied)"), {
          awsCode: "AccessDenied",
        });
      if (mode === "409" && !conflicted) {
        conflicted = true;
        throw Object.assign(new Error("conflict"), {
          awsCode: "ConditionalRequestConflict",
        });
      }
      if ((mode === "reuse" || mode === "different") && !objects.has(key))
        objects.set(
          key,
          mode === "different" ? Buffer.alloc(raw.length, 42) : raw,
        );
      if (objects.has(key))
        throw Object.assign(new Error("exists"), {
          awsCode: "PreconditionFailed",
        });
      objects.set(key, raw);
      if (mode === "lost")
        throw Object.assign(new Error("lost response"), { ambiguous: true });
      return {
        VersionId: "fixture-version",
        ChecksumSHA256: arg("--checksum-sha256"),
        ServerSideEncryption: "AES256",
        ...(mode === "composite" ? { ChecksumType: "COMPOSITE" } : {}),
      };
    }
    assert.equal(args[1], "get-object");
    const raw = objects.get(key);
    assert.ok(raw);
    if (mode === "read-403")
      throw Object.assign(new Error("read denied"), {
        awsCode: "AccessDenied",
      });
    if (mode === "read-404")
      throw Object.assign(new Error("read missing"), { awsCode: "NoSuchKey" });
    const expected = Number(arg("--range").split("-")[1]);
    fs.writeFileSync(args.at(-1), raw.subarray(0, expected + 1));
    return {
      VersionId: "fixture-version",
      ContentLength: raw.length,
      ServerSideEncryption: "AES256",
      ContentRange: `bytes 0-${raw.length - 1}/${raw.length}`,
    };
  };
  const read = async (url, ref) => {
    publicCalls.push(url);
    assert.ok(url.startsWith("https://d123fixture.cloudfront.net/"));
    assert.deepEqual(pin(objects.get(new URL(url).pathname.slice(1))), {
      sha256: ref.sha256,
      bytes: ref.bytes,
    });
  };
  return { aws, read, sleep: async () => {}, objects, calls, publicCalls };
}
test("retained template preserves destination/outputs and enforces private create-only uncompressed delivery", () => {
  const t = JSON.parse(
      fs.readFileSync("infrastructure/ecr-public-publisher.json", "utf8"),
    ),
    r = t.Resources;
  // Deployment must reject every destination except the vendor account/region.
  assert.equal(t.Rules.PublisherDestination.RuleCondition, undefined);
  assert.deepEqual(
    t.Rules.PublisherDestination.Assertions.map((assertion) => assertion.Assert),
    [
      { "Fn::Equals": [{ Ref: "AWS::AccountId" }, { Ref: "VendorAccountId" }] },
      { "Fn::Equals": [{ Ref: "AWS::Region" }, "us-east-1"] },
    ],
  );
  // Exact output names and resource bindings are the publisher's stack API.
  assert.deepEqual(t.Outputs.PublisherRoleArn.Value, {
    "Fn::GetAtt": ["PublisherRole", "Arn"],
  });
  assert.deepEqual(t.Outputs.ArtifactBucketName.Value, { Ref: "ArtifactBucket" });
  assert.deepEqual(t.Outputs.ArtifactDistributionDomainName.Value, {
    "Fn::GetAtt": ["ArtifactDistribution", "DomainName"],
  });
  assert.deepEqual(t.Outputs.ArtifactDistributionId.Value, {
    Ref: "ArtifactDistribution",
  });
  for (const name of [
    "PublisherRole",
    "ArtifactBucket",
    "ArtifactBucketPolicy",
    "ArtifactOAC",
    "ArtifactDistribution",
    "ReleaseCatalogBucket",
    "ReleaseCatalogBucketPolicy",
  ]) {
    assert.equal(r[name].DeletionPolicy, "Retain");
    assert.equal(r[name].UpdateReplacePolicy, "Retain");
  }
  const bucket = r.ArtifactBucket.Properties;
  assert.equal(bucket.BucketName, undefined);
  assert.deepEqual(bucket.PublicAccessBlockConfiguration, {
    BlockPublicAcls: true,
    IgnorePublicAcls: true,
    BlockPublicPolicy: true,
    RestrictPublicBuckets: true,
  });
  assert.equal(bucket.VersioningConfiguration.Status, "Enabled");
  assert.equal(
    bucket.OwnershipControls.Rules[0].ObjectOwnership,
    "BucketOwnerEnforced",
  );
  assert.equal(
    bucket.BucketEncryption.ServerSideEncryptionConfiguration[0]
      .ServerSideEncryptionByDefault.SSEAlgorithm,
    "AES256",
  );
  assert.deepEqual(r.ArtifactOAC.Properties.OriginAccessControlConfig, {
    Name: { "Fn::Sub": "${AWS::StackName}-artifacts" },
    OriginAccessControlOriginType: "s3",
    SigningBehavior: "always",
    SigningProtocol: "sigv4",
  });
  const d = r.ArtifactDistribution.Properties.DistributionConfig;
  assert.equal(d.Enabled, true);
  assert.equal(d.Origins.length, 1);
  assert.equal(d.DefaultCacheBehavior.TargetOriginId, d.Origins[0].Id);
  assert.deepEqual(d.Origins[0].OriginAccessControlId, { Ref: "ArtifactOAC" });
  assert.deepEqual(d.DefaultCacheBehavior.CachedMethods, ["GET", "HEAD"]);
  assert.equal(d.DefaultCacheBehavior.Compress, false);
  assert.equal(d.CacheBehaviors, undefined);
  assert.equal(
    d.DefaultCacheBehavior.CachePolicyId,
    "b2884449-e4de-46a7-ac36-70bc7f1ddd6d",
  );
  assert.deepEqual(d.DefaultCacheBehavior.AllowedMethods, ["GET", "HEAD"]);
  assert.equal(d.DefaultCacheBehavior.ViewerProtocolPolicy, "https-only");
  assert.deepEqual(d.ViewerCertificate, { CloudFrontDefaultCertificate: true });
  assert.deepEqual(
    d.CustomErrorResponses,
    [403, 404].map((ErrorCode) => ({ ErrorCode, ErrorCachingMinTTL: 0 })),
  );
  assert.deepEqual(d.Origins[0].DomainName, {
    "Fn::GetAtt": ["ArtifactBucket", "RegionalDomainName"],
  });
  // Installations sign the catalog URL path directly as the S3 object key.
  assert.equal(d.Origins[0].OriginPath, undefined);
  assert.equal(d.Origins[0].S3OriginConfig.OriginAccessIdentity, "");
  const bucketPolicy = r.ArtifactBucketPolicy.Properties;
  assert.deepEqual(bucketPolicy.Bucket, { Ref: "ArtifactBucket" });
  assert.equal(bucketPolicy.PolicyDocument.Statement.length, 2);
  const [allow, deny] = bucketPolicy.PolicyDocument.Statement;
  assert.equal(allow.Effect, "Allow");
  assert.deepEqual(allow.Principal, { Service: "cloudfront.amazonaws.com" });
  assert.equal(allow.Action, "s3:GetObject");
  assert.deepEqual(allow.Resource, [
    { "Fn::Sub": "${ArtifactBucket.Arn}/releases/*" },
  ]);
  assert.deepEqual(
    allow.Condition.StringEquals["AWS:SourceAccount"],
    { Ref: "VendorAccountId" },
  );
  assert.deepEqual(allow.Condition.StringEquals["AWS:SourceArn"], {
    "Fn::Sub":
      "arn:aws:cloudfront::${VendorAccountId}:distribution/${ArtifactDistribution}",
  });
  assert.deepEqual(deny, {
    Effect: "Deny",
    Principal: "*",
    Action: "s3:PutObject",
    Resource: { "Fn::Sub": "${ArtifactBucket.Arn}/*" },
    Condition: { Null: { "s3:if-none-match": "true" } },
  });
  // The catalog bucket is as private, but not behind CloudFront, and its one
  // object is replaced: every write must state which version it expects.
  assert.deepEqual(r.ReleaseCatalogBucket.Properties, bucket);
  assert.deepEqual(t.Outputs.ReleaseCatalogBucketName.Value, {
    Ref: "ReleaseCatalogBucket",
  });
  assert.deepEqual(r.ReleaseCatalogBucketPolicy.Properties, {
    Bucket: { Ref: "ReleaseCatalogBucket" },
    PolicyDocument: {
      Version: "2012-10-17",
      Statement: [
        {
          Effect: "Deny",
          Principal: "*",
          Action: "s3:PutObject",
          Resource: { "Fn::Sub": "${ReleaseCatalogBucket.Arn}/*" },
          Condition: {
            Null: { "s3:if-match": "true", "s3:if-none-match": "true" },
          },
        },
      ],
    },
  });
  const statements =
    r.PublisherRole.Properties.Policies[1].PolicyDocument.Statement;
  assert.deepEqual(statements, [
    {
      Effect: "Allow",
      Action: "cloudformation:DescribeStacks",
      Resource: { "Fn::Sub": "arn:aws:cloudformation:us-east-1:${VendorAccountId}:stack/mar-ecr-public-publisher/*" },
    },
    {
      Effect: "Allow",
      Action: ["s3:PutObject", "s3:GetObject"],
      Resource: [{ "Fn::Sub": "${ArtifactBucket.Arn}/releases/*" }],
    },
    {
      Effect: "Allow",
      Action: ["s3:GetObject", "s3:PutObject"],
      Resource: {
        "Fn::Sub":
          "arn:${AWS::Partition}:s3:::${StarterBucketName}/bootstrap/*/starter.json",
      },
    },
  ]);
  assert.doesNotMatch(
    JSON.stringify(statements),
    /Delete|ListBucket|qualification|cloudfront:|iam:|Scan|Query|BatchWrite/,
  );
});
test("destination refuses unstable stacks, wrong account/region, duplicate/missing outputs and non-CDN hosts", () => {
  for (const change of [
    (s) => (s.Stacks = []),
    (s) => (s.Stacks[0].StackStatus = "UPDATE_IN_PROGRESS"),
    (s) =>
      (s.Stacks[0].StackId = s.Stacks[0].StackId.replace(
        "555566667777",
        "333344445555",
      )),
    (s) =>
      (s.Stacks[0].StackId = s.Stacks[0].StackId.replace(
        "us-east-1",
        "us-west-2",
      )),
    (s) => (s.Stacks[0].Outputs = []),
    (s) => s.Stacks[0].Outputs.push(s.Stacks[0].Outputs[0]),
    (s) =>
      (s.Stacks[0].Outputs[1].OutputValue = "evil.cloudfront.net.example.com"),
  ]) {
    const s = stack();
    change(s);
    assert.throws(() => validateArtifactDestination(s, env.MAR_VENDOR_ACCOUNT_ID));
  }
});
test("actual publisher verifies conditional creation, exact reuse, races and committed lost responses through raw S3 then public GET", async () => {
  for (const mode of ["create", "reuse", "409", "lost"]) {
    const f = fixture(),
      io = transport(mode),
      result = await publishArtifacts(f.options, io);
    assert.equal(result.receipt.status, "complete");
    assert.equal(io.objects.size, 9);
    assert.equal(io.publicCalls.length, 9);
    assert.equal(io.calls[0].args[0], "sts");
    assert.equal(io.calls[1].args[0], "cloudformation");
    assert.deepEqual(result.receipt.published.worker, {
      url: `https://d123fixture.cloudfront.net/releases/v1.2.3/${bundle}/${sha256(f.worker)}/worker`,
      ...pin(f.worker),
    });
    assert.deepEqual(result.receipt.published.release, {
      url: `https://d123fixture.cloudfront.net/releases/v1.2.3/${bundle}/${sha256(f.release)}/release.json`,
      ...pin(f.release),
    });
    const map = JSON.parse(
      fs.readFileSync(path.join(result.directory, "publications.json")),
    );
    assert.deepEqual(map[sha256(f.worker)], result.receipt.published.worker);
    assert.equal(
      fs.statSync(path.join(result.directory, "receipt.json")).mode & 0o777,
      0o600,
    );
    assert.ok(
      io.calls.every(
        (c) =>
          !c.args
            .join(" ")
            .match(
              /head-object|delete|list-objects|copy-object|multipart|sync/,
            ),
      ),
    );
    const puts = io.calls.filter((c) => c.args[1] === "put-object");
    assert.equal(puts.length, mode === "lost" ? 18 : mode === "409" ? 10 : 9);
    if (mode === "reuse" || mode === "lost")
      assert.ok(
        result.receipt.objects.every((o) =>
          o.attempts.includes("PreconditionFailed"),
        ),
      );
  }
});
test("conflict, explicit403, composite checksum and failed S3 reads never infer absence/success; retain partial receipts", async () => {
  for (const mode of [
    "different",
    "403",
    "read-403",
    "read-404",
    "partial",
    "composite",
  ]) {
    const f = fixture(),
      io = transport(mode);
    let failed;
    try {
      await publishArtifacts(f.options, io);
    } catch (e) {
      failed = e;
    }
    assert.ok(failed, mode);
    const receipt = JSON.parse(
      fs.readFileSync(path.join(failed.receiptDirectory, "receipt.json")),
    );
    assert.equal(receipt.status, "failed");
    assert.ok(receipt.objects.length > 0);
    assert.equal(
      io.calls.some((c) => c.args[1] === "head-object"),
      false,
    );
    const published = JSON.parse(
      fs.readFileSync(path.join(failed.receiptDirectory, "publications.json")),
    );
    assert.equal(Object.keys(published).length, mode === "partial" ? 2 : 0);
    if (mode === "403")
      assert.equal(
        io.calls.filter((c) => c.args[1] === "get-object").length,
        0,
      );
    if (mode === "different")
      assert.equal(
        io.calls.filter((c) => c.args[1] === "put-object").length,
        1,
      );
  }
});
test("source/mode/hash/size/path failures precede data AWS and wrong account/role/outputs precede S3", async () => {
  for (const change of [
    (f) => (f.options.mode = "other"),
    (f) => (f.options.env = { ...env, GITHUB_SHA: "bad" }),
    (f) => (f.options.env = { ...env, GITHUB_REPOSITORY: "other/repo" }),
    (f) => (f.options.env = { ...env, GITHUB_REF: "refs/heads/main" }),
    (f) => (f.options.env = { ...env, GITHUB_RUN_ID: "124" }),
    (f) => fs.appendFileSync(path.join(f.pkg, "worker"), "changed"),
    (f) => fs.writeFileSync(path.join(f.pkg, "cohort.json"), "{}"),
    (f) => {
      fs.unlinkSync(path.join(f.pkg, "worker"));
      fs.symlinkSync(
        path.join(f.directory, "browser/worker"),
        path.join(f.pkg, "worker"),
      );
    },
    (f) => fs.truncateSync(path.join(f.pkg, "release.json"), (2 << 20) + 1),
    (f) => fs.truncateSync(path.join(f.pkg, "worker"), (128 << 20) + 1),
    (f) => (f.options.profile = "multi-agent-reviewer-prod-sso"),
  ]) {
    const f = fixture(),
      io = transport();
    change(f);
    await assert.rejects(publishArtifacts(f.options, io));
    assert.equal(io.calls.length, 0);
  }
  for (const mode of ["wrong-account", "wrong-role", "missing-outputs"]) {
    const f = fixture(),
      io = transport(mode);
    await assert.rejects(publishArtifacts(f.options, io));
    assert.equal(io.calls.filter((c) => c.args[0] === "s3api").length, 0);
  }
});
async function publicHTTPS(prefix, handler) {
  const dir = fs.mkdtempSync(path.join(scratch, prefix));
  execFileSync(
    "timeout",
    [
      "-k",
      "5s",
      "15s",
      "openssl",
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-keyout",
      path.join(dir, "key.pem"),
      "-out",
      path.join(dir, "cert.pem"),
      "-days",
      "1",
      "-subj",
      "/CN=localhost",
      "-addext",
      "subjectAltName=DNS:localhost",
    ],
    { stdio: "ignore", timeout: 21000 },
  );
  const cert = fs.readFileSync(path.join(dir, "cert.pem"));
  const server = https.createServer(
    { key: fs.readFileSync(path.join(dir, "key.pem")), cert },
    handler,
  );
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const get = (url, opts, cb) =>
    https.get(
      `https://localhost:${server.address().port}${new URL(url).pathname}`,
      {
        ...opts,
        ca: cert,
        lookup: (_host, opts, cb) =>
          opts.all
            ? cb(null, [{ address: "127.0.0.1", family: 4 }])
            : cb(null, "127.0.0.1", 4),
      },
      cb,
    );
  return { get, close: () => new Promise((resolve) => server.close(resolve)) };
}
test("public readback uses actual HTTPS raw bytes, rejects redirect/status/encoding/short/corrupt/oversized bodies and sends no credentials", async () => {
  const raw = Buffer.from("original raw bytes");
  let mode = "good",
    requests = 0;
  const { get, close } = await publicHTTPS("readback-https-", (req, res) => {
    requests++;
    assert.equal(req.headers["accept-encoding"], "identity");
    assert.equal(req.headers.authorization, undefined);
    assert.equal(req.headers.cookie, undefined);
    res.statusCode = mode === "redirect" ? 302 : mode === "status" ? 403 : 200;
    if (mode !== "missing-length")
      res.setHeader(
        "Content-Length",
        mode === "long" ? raw.length + 1 : raw.length,
      );
    else res.setHeader("Transfer-Encoding", "chunked");
    if (mode === "encoding") res.setHeader("Content-Encoding", "gzip");
    if (mode === "redirect")
      res.setHeader("Location", "https://example.com/secret");
    if (mode === "short") {
      res.write(raw.subarray(0, -1));
      res.socket.end();
      return;
    }
    res.end(
      mode === "corrupt"
        ? Buffer.alloc(raw.length, 42)
        : mode === "long"
          ? Buffer.concat([raw, Buffer.from("x")])
          : raw,
    );
  });
  try {
    for (mode of [
      "good",
      "redirect",
      "status",
      "encoding",
      "short",
      "corrupt",
      "long",
      "missing-length",
    ]) {
      const action = readPublic(
        "https://d123fixture.cloudfront.net/bytes",
        pin(raw),
        { get },
      );
      if (mode === "good") await action;
      else await assert.rejects(action);
    }
    assert.equal(requests, 8);
  } finally {
    await close();
  }
});
async function withFakeAwsBin(script, run) {
  const dir = fs.mkdtempSync(path.join(scratch, "cli-"));
  const stateFile = path.join(dir, "state.json");
  fs.writeFileSync(
    path.join(dir, "aws"),
    `#!${process.execPath}\nconst stateFile = ${JSON.stringify(stateFile)};\n${script}`,
    { mode: 0o755 },
  );
  const oldPath = process.env.PATH;
  process.env.PATH = dir + path.delimiter + oldPath;
  try {
    await run(stateFile);
  } finally {
    process.env.PATH = oldPath;
  }
}

test("real bounded AWS CLI adapter carries owner/condition/checksum without leaking raw failure text", async () => {
  await withFakeAwsBin(`
const fs=require('node:fs');const args=process.argv.slice(2);fs.writeFileSync(stateFile,JSON.stringify(args));if(args[0]==='deny'||args[0]==='ChecksumMismatch'||args[0]==='ValidationError'){console.error('An error occurred ('+(args[0]==='deny'?'AccessDenied':args[0])+') when calling PutObject: timeout secret-token');process.exit(254);}console.log(JSON.stringify({ok:true}));
`, (stateFile) => {
    const args = [
      "s3api",
      "put-object",
      "--if-none-match",
      "*",
      "--expected-bucket-owner",
      "555566667777",
      "--server-side-encryption",
      "AES256",
      "--checksum-sha256",
      Buffer.alloc(32).toString("base64"),
    ];
    assert.deepEqual(awsCLI(args), { ok: true });
    const actual = JSON.parse(fs.readFileSync(stateFile));
    assert.deepEqual(actual, [
      ...args,
      "--region",
      "us-east-1",
      "--output",
      "json",
      "--no-cli-pager",
    ]);
    assert.throws(
      () => awsCLI(["deny", "put-object"]),
      (e) =>
        e.awsCode === "AccessDenied" &&
        !e.ambiguous &&
        !e.message.includes("secret-token"),
    );
    for (const code of ["ChecksumMismatch", "ValidationError"])
      assert.throws(
        () => awsCLI([code, "put-object"]),
        (e) => e.awsCode === code && !e.ambiguous,
      );
  });
});
test("release publication requires fresh validation and a passing qualification or a verified reuse", () => {
  const yaml = createRequire(new URL("../infrastructure/package.json", import.meta.url))("js-yaml");
  const workflow = yaml.load(fs.readFileSync(".github/workflows/release.yml", "utf8"));
  const { validate, qualify, publish, package: packageJob, "publish-artifacts": artifacts } = workflow.jobs;
  assert.deepEqual(workflow.on, { push: { tags: ["v*"] } });
  assert.equal(validate.permissions.actions, "read");
  const freshness = validate.steps.findIndex(step => step.run === "node scripts/check-cli-upgrades.mjs");
  const lookup = validate.steps.findIndex(step => step.id === "qualification-lookup");
  const receipt = validate.steps.findIndex(step => step.id === "qualification-receipt");
  const summary = validate.steps.findIndex(step => step.run?.includes("GITHUB_STEP_SUMMARY"));
  assert.ok(freshness >= 0 && freshness < lookup && lookup < receipt && receipt < summary);
  assert.equal(validate.steps[freshness].if, undefined);
  assert.equal(validate.steps[lookup]["continue-on-error"], true);
  assert.match(validate.steps[lookup].run, /node scripts\/find-release-qualification\.mjs$/);
  const matchingRun = "steps.qualification-lookup.outcome == 'success' && steps.qualification-lookup.outputs.run-id != ''";
  assert.equal(validate.steps[receipt].if, matchingRun);
  assert.equal(validate.steps[receipt]["continue-on-error"], true);
  assert.match(validate.steps[receipt].uses, /^actions\/upload-artifact@/);
  assert.deepEqual(validate.steps[receipt].with, {
    name: "qualification-reuse-${{ github.run_attempt }}",
    path: "${{ runner.temp }}/qualification-reuse.json",
    "if-no-files-found": "error",
  });
  assert.equal(validate.steps[summary].if, "steps.qualification-receipt.outcome == 'success'");
  assert.equal(validate.steps[summary].env.REUSED_RUN_ID, "${{ steps.qualification-lookup.outputs.run-id }}");
  assert.equal(validate.steps[summary].env.REUSED_RUN_URL, "${{ steps.qualification-lookup.outputs.run-url }}");
  assert.equal(validate.outputs["reused-run-id"],
    "${{ steps.qualification-receipt.outcome == 'success' && steps.qualification-lookup.outputs.run-id || '' }}");
  assert.equal(qualify.needs, "validate");
  assert.equal(qualify.uses, "./.github/workflows/test.yml");
  assert.ok("workflow_call" in yaml.load(fs.readFileSync(".github/workflows/test.yml", "utf8")).on);
  assert.equal(qualify.if, "needs.validate.outputs.reused-run-id == ''");
  assert.deepEqual(publish.needs, ["validate", "qualify"]);
  assert.equal(publish.if.replace(/\s+/g, " "),
    "${{ !cancelled() && needs.validate.result == 'success' && " +
    "(needs.qualify.result == 'success' || (needs.qualify.result == 'skipped' && needs.validate.outputs.reused-run-id != '')) }}");
  const rds = publish.steps.findIndex(step => step.run?.includes("node scripts/check-rds-ca.mjs"));
  const aws = publish.steps.findIndex(step => step.uses?.startsWith("aws-actions/configure-aws-credentials@"));
  assert.ok(rds >= 0 && rds < aws);
  assert.equal(publish.steps[rds].if, "needs.validate.outputs.reused-run-id != ''");
  assert.equal(publish.steps[rds].run, "timeout -k 5s 45s node scripts/check-rds-ca.mjs");
  assert.equal(publish.steps[rds]["continue-on-error"], undefined);
  assert.equal(packageJob.needs, "publish");
  assert.equal(packageJob.if, "${{ !cancelled() && needs.publish.result == 'success' }}");
  assert.equal(artifacts.needs, "package");
  assert.equal(artifacts.if, "${{ !cancelled() && needs.package.result == 'success' }}");
  for (const [name, job] of Object.entries(workflow.jobs))
    for (const step of job.steps ?? [])
      assert.doesNotMatch(step.run ?? "", /scripts\/qualify(-images)?\.mjs/, name + " must not run qualification itself");
});

test("workflow isolates the environment reader session and preserves immutable artifact lineage", () => {
  const require = createRequire(
    new URL("../infrastructure/package.json", import.meta.url),
  );
  const yaml = require("js-yaml");
  const w = yaml.load(fs.readFileSync(".github/workflows/release.yml", "utf8"));
  assert.deepEqual(Object.keys(w.jobs), [
    "validate",
    "qualify",
    "publish",
    "package",
    "publish-artifacts",
  ]);
  assert.equal(w.jobs.package.permissions["id-token"], "write");
  assert.equal(w.jobs.package.environment, "release-package-reader");
  // Only the two publisher jobs can mint a tag-form subject. Environment jobs
  // get an environment-form subject even when triggered by a release tag.
  assert.deepEqual(Object.entries(w.jobs).filter(([, job]) => job.permissions?.["id-token"] === "write" && !job.environment).map(([name]) => name), ["publish", "publish-artifacts"]);
  assert.equal(w.jobs["publish-artifacts"].permissions["id-token"], "write");
  assert.equal(w.jobs["publish-artifacts"].needs, "package");
  const steps = w.jobs["publish-artifacts"].steps;
  const download = steps.find((s) =>
    s.uses?.startsWith("actions/download-artifact@"),
  );
  assert.equal(
    download.with["artifact-ids"],
    "${{ needs.package.outputs.package-artifact-id }}",
  );
  assert.equal(download.with.name, undefined);
  assert.equal(
    w.jobs.package.outputs["package-artifact-id"],
    "${{ steps.package-artifact.outputs.artifact-id }}",
  );
  for (const job of [w.jobs.publish, w.jobs.package, w.jobs["publish-artifacts"]]) {
    const auth = job.steps.find(s => s.uses?.startsWith("aws-actions/configure-aws-credentials@"));
    const expectedRole = job === w.jobs.package
      ? "${{ secrets.MAR_ECR_PUBLIC_READER_ROLE }}"
      : "${{ secrets.MAR_ECR_PUBLIC_PUBLISHER_ROLE }}";
    assert.equal(auth.with["role-to-assume"], expectedRole);
    assert.equal(auth.with["allowed-account-ids"], "${{ secrets.MAR_VENDOR_ACCOUNT_ID }}");
    for (const step of job.steps.filter(s => s.run?.includes("node scripts/publish-public-")))
      assert.equal(step.env.MAR_VENDOR_ACCOUNT_ID, auth.with["allowed-account-ids"]);
  }
  const packageSteps = w.jobs.package.steps;
  const reader = packageSteps.find(s => s.id === "package-reader");
  assert.equal(reader.uses, "aws-actions/configure-aws-credentials@8e892652a41b1e9ca2f311aa8742dfd36271f739");
  assert.deepEqual(reader.with, {
    "role-to-assume": "${{ secrets.MAR_ECR_PUBLIC_READER_ROLE }}",
    "aws-region": "us-east-1", "allowed-account-ids": "${{ secrets.MAR_VENDOR_ACCOUNT_ID }}",
    "role-session-name": "mar-package-${{ github.run_id }}", "role-duration-seconds": 3600,
    "unset-current-credentials": true, "output-env-credentials": false, "output-credentials": true,
  });
  assert.equal(w.jobs.package.env, undefined);
  const credentialConsumers = packageSteps.filter(s => JSON.stringify(s.env ?? {}).includes("steps.package-reader.outputs."));
  assert.equal(credentialConsumers.length, 1);
  const pins = credentialConsumers[0];
  assert.deepEqual(pins.env, {
    TAG: "${{ github.ref_name }}",
    AWS_ACCESS_KEY_ID: "${{ steps.package-reader.outputs.aws-access-key-id }}",
    AWS_SECRET_ACCESS_KEY: "${{ steps.package-reader.outputs.aws-secret-access-key }}",
    AWS_SESSION_TOKEN: "${{ steps.package-reader.outputs.aws-session-token }}",
  });
  assert.match(pins.run, /^node scripts\/package-release\.mjs [^\n]+\n$/);
  assert.ok(packageSteps.indexOf(reader) < packageSteps.indexOf(pins));
  for (const step of packageSteps.filter(s => s !== reader && s !== pins))
    assert.doesNotMatch(JSON.stringify(step), /steps\.package-reader\.outputs\.|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN/);

  const prepare = packageSteps.filter(s => s.run?.includes("node scripts/publish-public-artifacts.mjs --prepare"));
  assert.equal(prepare.length, 1);
  assert.deepEqual(prepare[0].env, { MAR_VENDOR_ACCOUNT_ID: "${{ secrets.MAR_VENDOR_ACCOUNT_ID }}", TAG: "${{ github.ref_name }}" });
  // Exercise the indirect releaseContext dependency with the workflow's TAG.
  const f = fixture();
  const prepareEnv = Object.fromEntries(["GITHUB_REPOSITORY", "GITHUB_REF", "GITHUB_SHA", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"].map(key => [key, env[key]]));
  prepareEnv.MAR_VENDOR_ACCOUNT_ID = env.MAR_VENDOR_ACCOUNT_ID;
  prepareEnv.TAG = prepare[0].env.TAG === "${{ github.ref_name }}" ? env.TAG : prepare[0].env.TAG;
  const prepareArgs = ["scripts/publish-public-artifacts.mjs", "--prepare", "--browser", path.join(f.directory, "browser"), "--checksums", path.join(f.directory, "checksums.txt"), "--notices", path.join(f.directory, "notices"), "--out", path.join(f.directory, "workflow-prepared")];
  const prepared = spawnSync(process.execPath, prepareArgs, { env: prepareEnv, encoding: "utf8", timeout: 30_000 });
  assert.equal(prepared.status, 0, prepared.stderr);
  const missingTag = spawnSync(process.execPath, [...prepareArgs.slice(0, -1), path.join(f.directory, "missing-tag")], { env: { ...prepareEnv, TAG: undefined }, encoding: "utf8", timeout: 30_000 });
  assert.equal(missingTag.status, 1);
  assert.match(missingTag.stderr, /Release requires the exact repository, tag, revision and workflow run/);

  const originals = packageSteps.find((s) => s.id === "package-artifact");
  assert.ok(originals.uses.startsWith("actions/upload-artifact@"));
  // A second upload path in originals changes the archive's common ancestor
  // and breaks the fixed extraction consumed by the public publisher.
  assert.equal(originals.with.path, "${{ runner.temp }}/public-release");
  assert.equal(download.with.path, originals.with.path);
  assert.equal(download.with["merge-multiple"], true);
  const provenanceUploads = packageSteps.filter(
    (s) =>
      s.uses?.startsWith("actions/upload-artifact@") &&
      s.with.path === "${{ runner.temp }}/release/native-pins.json",
  );
  assert.equal(
    provenanceUploads.length,
    1,
    "Retain the actual pin-computation record in a separate artifact",
  );
  const provenance = provenanceUploads[0];
  assert.equal(provenance.uses, originals.uses);
  assert.equal(
    provenance.with.name,
    "release-package-provenance-${{ github.run_attempt }}",
  );
  assert.equal(provenance.with["include-hidden-files"], true);
  assert.equal(provenance.with["if-no-files-found"], "error");
  assert.ok(provenance.if === undefined || provenance.if === "success()");
  assert.ok(!provenance["continue-on-error"]);
  const draftIndex = packageSteps.findIndex((s) =>
    s.run?.includes("gh release create"),
  );
  assert.ok(packageSteps.indexOf(originals) < packageSteps.indexOf(provenance));
  assert.ok(packageSteps.indexOf(provenance) < draftIndex);
  assert.doesNotMatch(
    JSON.stringify(steps),
    /npm|docker|setup-go|go build|package-release\.mjs|curl|wget/,
  );
  assert.equal(
    steps.find((s) => s.name?.startsWith("Retain per-attempt")).if,
    "always()",
  );
  assert.ok(
    steps
      .find((s) => s.uses?.startsWith("aws-actions/"))
      .uses.endsWith("@8e892652a41b1e9ca2f311aa8742dfd36271f739"),
  );
});
test("public propagation retries are bounded, preserve S3 proof on failure and never repeat writes after public failure", async () => {
  for (const succeed of [true, false]) {
    const f = fixture(),
      io = transport();
    let attempts = 0;
    const read = async (url, ref) => {
      attempts++;
      if (attempts <= 3 || !succeed) throw Error("Public bytes unavailable");
      return io.read(url, ref);
    };
    if (succeed) {
      const result = await publishArtifacts(f.options, { ...io, read });
      assert.equal(result.receipt.status, "complete");
      assert.equal(attempts, 12);
      assert.equal(
        io.calls.filter((c) => c.args[1] === "put-object").length,
        9,
      );
    } else {
      let failed;
      try {
        await publishArtifacts(f.options, { ...io, read });
      } catch (e) {
        failed = e;
      }
      assert.ok(failed);
      const receipt = JSON.parse(
        fs.readFileSync(path.join(failed.receiptDirectory, "receipt.json")),
      );
      assert.equal(attempts, 4);
      assert.equal(receipt.objects[0].status, "s3-verified");
      assert.equal(
        io.calls.filter((c) => c.args[1] === "put-object").length,
        1,
      );
      assert.equal(Object.keys(receipt.files).length, 0);
    }
  }
});
test("CLI parser refuses caller keys or arbitrary input directories before invoking an AWS executable", () => {
  const result = spawnSync(
    process.execPath,
    [
      "scripts/publish-public-artifacts.mjs",
      "--mode",
      "release",
      "--key",
      "releases/arbitrary",
    ],
    { encoding: "utf8", timeout: 10000 },
  );
  assert.equal(result.status, 1);
  assert.match(result.stderr, /Unknown option/);
});
test("full orchestrator uses bounded native CLI adapter for committed coded failures, GET retries, stale-proof refusal and permanent403", async () => {
  for (const mode of [
    "lost",
    "reuse",
    "403",
    "InternalError",
    "ServiceUnavailable",
    "SlowDown",
    "RequestTimeout",
    "137",
    "get-drop",
    "get-503",
    "get-exhaust",
    "get-403",
    "stale",
    "integrity",
    "put-exhaust",
    "numeric-503",
    "numeric-get-exhaust",
  ]) {
    const f = fixture();
    await withFakeAwsBin(`
const fs=require('node:fs'),crypto=require('node:crypto');const a=process.argv.slice(2),s=JSON.parse(fs.readFileSync(stateFile));s.calls.push(a);const save=()=>fs.writeFileSync(stateFile,JSON.stringify(s)),out=v=>{save();console.log(JSON.stringify(v));},arg=k=>a[a.indexOf(k)+1],error=code=>{save();console.error('An error occurred ('+code+') when calling the operation (reached max retries: 0): secret-token');process.exit(254);};
if(a[0]==='sts')out({Account:'555566667777',Arn:'arn:aws:sts::555566667777:assumed-role/MarECRPublicPublisher/mar-release-123'});
else if(a[0]==='cloudformation')out(${JSON.stringify(stack())});
else if(a[0]==='s3api'&&a[1]==='put-object'){
 const raw=fs.readFileSync(arg('--body')),key=arg('--key');if(arg('--if-none-match')!=='*'||arg('--expected-bucket-owner')!=='555566667777'||arg('--server-side-encryption')!=='AES256'||arg('--checksum-algorithm')!=='SHA256'||arg('--checksum-sha256')!==crypto.createHash('sha256').update(raw).digest('base64'))throw Error('bad conditional checksum/owner');
 if(s.mode==='403')error('AccessDenied');if(s.mode==='put-exhaust'){if(!s.objects[key])s.objects[key]=raw.toString('base64');error('InternalError');}if(s.mode==='reuse'&&!s.objects[key])s.objects[key]=raw.toString('base64');if(s.objects[key])error('PreconditionFailed');s.objects[key]=raw.toString('base64');
 if(['InternalError','ServiceUnavailable','SlowDown','RequestTimeout'].includes(s.mode))error(s.mode);
 if(s.mode==='numeric-503'||s.mode==='numeric-get-exhaust')error('503');
 if(s.mode==='get-drop')error('InternalError');if(s.mode==='get-503'||s.mode==='get-exhaust')error('ServiceUnavailable');
 save();if(s.mode==='137')process.exit(137);console.error('Connection was closed before valid response secret-token');process.exit(1);
}else if(a[0]==='s3api'&&a[1]==='get-object'){
 const raw=Buffer.from(s.objects[arg('--key')],'base64');const outfile=a[a.indexOf('--region')-1];
 const gets=s.calls.filter(c=>c[1]==='get-object'&&c[c.indexOf('--key')+1]===arg('--key')).length;
 if(s.mode==='get-403')error('AccessDenied');
 if(s.mode==='numeric-get-exhaust'||(s.mode==='numeric-503'&&gets===1))error('503');
 if(s.mode==='get-exhaust'||(s.mode==='get-503'&&gets===1))error('ServiceUnavailable');
 if((s.mode==='get-drop'||s.mode==='stale')&&gets===1){fs.writeFileSync(outfile,raw);save();console.error('Connection was closed before valid response secret-token');process.exit(1);}
 if(s.mode!=='stale')fs.writeFileSync(outfile,s.mode==='integrity'?Buffer.alloc(raw.length,42):raw);
 out({VersionId:'native-cli-fixture',ServerSideEncryption:'AES256',ContentLength:raw.length,ContentRange:'bytes 0-'+(raw.length-1)+'/'+raw.length});
}else{save();throw Error('unexpected CLI');}
`, async (stateFile) => {
      fs.writeFileSync(stateFile, encode({ mode, objects: {}, calls: [] }));
      const read = async (url, ref) => {
        const state = JSON.parse(fs.readFileSync(stateFile)),
          raw = Buffer.from(
            state.objects[new URL(url).pathname.slice(1)],
            "base64",
          );
        assert.deepEqual(pin(raw), { sha256: ref.sha256, bytes: ref.bytes });
      };
      const failure = [
        "403",
        "get-403",
        "get-exhaust",
        "stale",
        "integrity",
        "numeric-get-exhaust",
      ].includes(mode);
      if (failure) {
        let failed;
        await assert.rejects(
          publishArtifacts(f.options, { read, sleep: async () => {} }),
          (e) => {
            failed = e;
            return !e.message.includes("secret-token");
          },
        );
        const receipt = JSON.parse(
          fs.readFileSync(path.join(failed.receiptDirectory, "receipt.json")),
        );
        assert.equal(receipt.status, "failed");
        assert.equal(Object.keys(receipt.files).length, 0);
        assert.equal(receipt.objects[0].status, "pending");
        if (mode === "403" || mode === "get-403")
          assert.equal(failed.awsCode, "AccessDenied");
      } else {
        const result = await publishArtifacts(f.options, {
          read,
          sleep: async () => {},
        });
        assert.equal(result.receipt.status, "complete");
        if (mode === "numeric-503")
          assert.ok(
            result.receipt.objects.every(
              (r) =>
                r.attempts.includes("503") &&
                r.read_attempts.includes("503") &&
                r.status === "public-verified",
            ),
          );
        assert.ok(
          result.receipt.objects.every((r) =>
            mode === "put-exhaust"
              ? r.attempts.length === 3 &&
                r.attempts.every((a) => a === "InternalError")
              : r.attempts.includes("PreconditionFailed"),
          ),
        );
        assert.doesNotMatch(
          fs.readFileSync(path.join(result.directory, "receipt.json"), "utf8"),
          /secret-token/,
        );
      }
      const state = JSON.parse(fs.readFileSync(stateFile));
      const puts = state.calls.filter((a) => a[1] === "put-object"),
        gets = state.calls.filter((a) => a[1] === "get-object");
      if (failure) {
        assert.equal(puts.length, mode === "403" ? 1 : 2);
        assert.equal(
          gets.length,
          mode === "403"
            ? 0
            : ["get-exhaust", "numeric-get-exhaust"].includes(mode)
              ? 3
              : mode === "stale"
                ? 2
                : 1,
        );
      } else {
        assert.equal(
          puts.length,
          mode === "reuse" ? 9 : mode === "put-exhaust" ? 27 : 18,
        );
        assert.equal(
          gets.length,
          ["get-drop", "get-503", "numeric-503"].includes(mode) ? 18 : 9,
        );
      }
      const outputs = gets.map((a) => a[a.indexOf("--region") - 1]);
      assert.equal(
        new Set(outputs).size,
        outputs.length,
        "Each GET attempt owns a new output file",
      );
      assert.ok(
        state.calls.every(
          (a) =>
            a.includes("--region") &&
            a[a.indexOf("--region") + 1] === "us-east-1",
        ),
      );
      assert.ok(
        state.calls.every(
          (a) =>
            !a.includes("head-object") &&
            !a.join(" ").match(/delete|copy-object|multipart|list-objects/),
        ),
      );
    });
  }
});
test("original version cohort cannot be silently repinned by a later source even when worker/release bytes match", async () => {
  const f = fixture(),
    io = transport();
  await publishArtifacts(f.options, io);
  const oldObjects = new Map(io.objects),
    before = io.calls.length;
  const cohortFile = path.join(f.pkg, "cohort.json"),
    cohort = JSON.parse(fs.readFileSync(cohortFile));
  cohort.revision = "d".repeat(40);
  fs.writeFileSync(cohortFile, encode(cohort));
  const options = {
    ...f.options,
    env: { ...env, GITHUB_SHA: cohort.revision, GITHUB_RUN_ATTEMPT: "2" },
  };
  await assert.rejects(
    publishArtifacts(options, io),
    /Authoritative S3 object differs/,
  );
  assert.deepEqual(io.objects, oldObjects);
  assert.equal(
    io.calls.slice(before).filter((c) => c.args[1] === "put-object").length,
    1,
  );
});
test("authoritative GET integrity, encryption and version failures remain permanent with no public proof", async () => {
  for (const change of [
    (got) => got.ContentLength++,
    (got) => (got.ServerSideEncryption = "aws:kms"),
    (got) => {
      delete got.VersionId;
    },
    (got) => (got.ChecksumType = "COMPOSITE"),
    (got) => (got.ChecksumSHA256 = Buffer.alloc(32).toString("base64")),
  ]) {
    const f = fixture(),
      io = transport();
    const aws = (args, opts) => {
      const got = io.aws(args, opts);
      if (args[1] === "get-object") change(got);
      return got;
    };
    await assert.rejects(
      publishArtifacts(f.options, { ...io, aws }),
      /Authoritative S3 object differs/,
    );
    assert.equal(io.calls.filter((c) => c.args[1] === "put-object").length, 1);
    assert.equal(io.calls.filter((c) => c.args[1] === "get-object").length, 1);
    assert.equal(io.publicCalls.length, 0);
  }
});

test("native CLI numeric 5xx classification is exact and preserves permanent numeric/unknown codes", async () => {
  await withFakeAwsBin(`
const args = process.argv.slice(2);
console.error('An error occurred (' + args[2] + ') when calling the ' + args[1] + ' operation (reached max retries: 0): secret-token');
process.exit(254);
`, () => {
    for (const operation of ["put-object", "get-object"])
      for (const [code, ambiguous] of [
        ["500", true],
        ["502", true],
        ["503", true],
        ["504", true],
        ["599", true],
        ["403", false],
        ["409", false],
        ["412", false],
        ["600", false],
        ["0503", false],
        ["503Suffix", false],
        ["5000", false],
        ["x503", false],
        ["UnknownError", false],
      ])
        assert.throws(
          () => awsCLI(["s3api", operation, code]),
          (e) =>
            e.awsCode === code &&
            e.ambiguous === ambiguous &&
            !e.message.includes("secret-token"),
        );
  });
});
test("catalog changes keep every entry, state the version they replace and are read back", async () => {
  const file = (name, value) => {
    const target = path.join(scratch, name);
    fs.writeFileSync(target, JSON.stringify(value));
    return target;
  };
  const templateURL = (name) =>
    `https://fixture-starters.s3.us-east-1.amazonaws.com/bootstrap/${name}/starter.json`;
  const entry = (version, id, withdrawn = false) => {
    const artifact = (name) => ({
      url: `https://d123fixture.cloudfront.net/releases/${version}/${id}/${"c".repeat(64)}/${name}`,
      sha256: "c".repeat(64),
      bytes: 9,
    });
    return { version, bundle_id: id, release: artifact("release.json"), worker: artifact("worker"), withdrawn, template_url: templateURL("v1") };
  };
  const old = entry("v1.0.0", "1".repeat(64)),
    bad = entry("v1.1.0", "2".repeat(64), true);
  const document = (...entries) => ({ protocol: "mar-lifecycle/2", entries });
  // One S3 object: its ETag is its write count. `fault` alters the next write.
  const store = { raw: null, etag: 0, fault: null };
  const failure = (awsCode, ambiguous = false) =>
    Object.assign(new Error(awsCode), { awsCode, ambiguous });
  const aws = (args) => {
    const arg = (k) => args[args.indexOf(k) + 1];
    if (args[0] === "sts") return { Account: store.account ?? env.MAR_VENDOR_ACCOUNT_ID };
    if (args[0] === "cloudformation") return stack();
    assert.deepEqual([arg("--bucket"), arg("--key"), arg("--expected-bucket-owner")], ["fixture-catalog", "releases.json", env.MAR_VENDOR_ACCOUNT_ID]);
    if (args[1] === "get-object") {
      if (!store.raw) throw failure("NoSuchKey");
      fs.writeFileSync(args.at(-1), store.raw);
      return { ETag: String(store.etag), VersionId: `v${store.etag}` };
    }
    const create = args.includes("--if-none-match");
    assert.ok(create ? arg("--if-none-match") === "*" : args.includes("--if-match"));
    const { fault } = store;
    store.fault = null;
    if (fault === "raced") store.etag++;
    if (create ? store.raw : arg("--if-match") !== String(store.etag)) throw failure("PreconditionFailed");
    if (fault !== "dropped") {
      store.raw = fs.readFileSync(arg("--body"));
      store.etag++;
    }
    if (fault) throw failure(undefined, true);
    return {};
  };
  const starter = file("starter.json", { starter: 2 });
  const readURL = async (url, ref) => {
    assert.equal(url, templateURL("v2"));
    assert.equal(ref.sha256, sha256(fs.readFileSync(starter)), "other starter deployed");
  };
  const run = (command, options) => changeCatalog(command, options, { aws, readURL, env });
  let receipts = 0;
  const published = (change = {}) => {
    const { version, bundle_id, release, worker } = entry("v2.0.0", "3".repeat(64));
    return file(`receipt-${receipts++}.json`, { schema: "mar-publication-receipt/1", mode: "release", status: "complete", identity: { Account: env.MAR_VENDOR_ACCOUNT_ID }, source: { version, bundle_id }, published: { release, worker }, ...change });
  };
  const promotion = (change) => ({ receipt: published(change), starter, "template-url": templateURL("v2") });
  const stored = () => JSON.parse(store.raw);

  await assert.rejects(run("promote", promotion()), /NoSuchKey/, "a missing catalog must be seeded with its history");
  const seed = { catalog: file("seed.json", document(bad, old)) };
  await run("seed", seed);
  await assert.rejects(run("seed", seed), /nothing was written/);

  // None of these reaches the stored catalog.
  for (const [command, options, message] of [
    ["promote", promotion({ status: "failed" }), /completed publication receipt/],
    ["promote", promotion({ identity: { Account: "333344445555" } }), /completed publication receipt/],
    ["promote", promotion({ source: { version: "v1.0.0", bundle_id: "3".repeat(64) } }), /published CloudFront path/],
    ["promote", { ...promotion(), "template-url": templateURL("v2").replace("fixture-starters", "other-bucket") }, /approved starter/],
    ["promote", { ...promotion(), starter: seed.catalog }, /does not serve the --starter/],
    ["withdraw", { version: "v1.1.0" }, /not an active/],
    ["withdraw", { version: "v1.0.0" }, /last active release/],
    ["withdraw", { version: "v1.0.0", receipt: "x" }, /Usage/],
  ])
    await assert.rejects(run(command, options), message);
  store.account = "333344445555";
  await assert.rejects(run("inspect"), /vendor account/);
  delete store.account;
  for (const [fault, message] of [["raced", /nothing was written/], ["dropped", /differs/]]) {
    store.fault = fault;
    await assert.rejects(run("promote", promotion()), message);
  }
  assert.deepEqual(stored(), document(bad, old));

  // A lost reply to a write that succeeded is settled by the readback.
  store.fault = "lost";
  const promoted = await run("promote", promotion());
  const next = { ...entry("v2.0.0", "3".repeat(64)), template_url: templateURL("v2") };
  assert.deepEqual(stored(), document(next, bad, old));
  assert.equal(promoted.latest, "v2.0.0");
  assert.equal(promoted.version_id, `v${store.etag}`);
  await assert.rejects(run("promote", promotion()), /version is malformed or repeated/);
  assert.equal((await run("withdraw", { version: "v2.0.0" })).latest, "v1.0.0");
  const none = await run("withdraw", { version: "v1.0.0", "allow-no-active-release": true });
  assert.equal(none.latest, null);
  assert.deepEqual(stored(), document({ ...next, withdrawn: true }, bad, { ...old, withdrawn: true }));
  assert.deepEqual((await run("inspect")).catalog, stored());
});
