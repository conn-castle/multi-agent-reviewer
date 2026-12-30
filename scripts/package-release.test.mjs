import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createHash } from "node:crypto";
import jsonata from "../infrastructure/node_modules/jsonata/jsonata.js";
import { bootstrapTemplate } from "./browser-bootstrap.mjs";
import { browserStarter } from "./browser-starter.mjs";
import { checkArtifactParameters, lambdaPackages, targets } from "./package-release.mjs";

const script = fileURLToPath(new URL("./package-release.mjs", import.meta.url));
const digest = "a".repeat(64);
const valid = Object.fromEntries(["trusted", "codex", "claude", "antigravity", "grok", "muse"]
  .map(target => [target, `public.ecr.aws/example/mar/${target}@sha256:${digest}`]));
const lambdaCode = Object.fromEntries(lambdaPackages.map(name => [name, { sha256: digest, bytes: 1 }]));
const ciEnv = { GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "2", GITHUB_REF: "refs/tags/v1.2.3", GITHUB_SHA: "c".repeat(40) };

// Runs the packaging command as the release workflow does. The failing cases
// stop at validation before synthesis, so no CDK or Go build runs.
function packageRelease(t, { version = "v1.2.3", images = valid, out, environment = {} } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "mar-package-release-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const imagesFile = path.join(dir, "images.json");
  fs.writeFileSync(imagesFile, typeof images === "string" ? images : JSON.stringify(images));
  const outDir = out ? out(dir) : path.join(dir, "release");
  // Synthetic worker exercises packaging orchestration without nonexistent
  // public fixture digests or vendor traffic. Go tests exercise the assembler.
  const worker=path.join(dir,'synthetic-worker.cjs');
  const inventory=JSON.parse(fs.readFileSync(new URL('../internal/install/native-tools.json',import.meta.url),'utf8'));
  inventory.providers=Object.fromEntries(Object.entries(inventory.providers).sort().map(([p,t])=>[p,{...t,env:Object.fromEntries(Object.entries(t.env).sort())}]));
  const recipe='sha256:'+createHash('sha256').update('mar-native-layer/1\n'+JSON.stringify(inventory).replaceAll('&','\\u0026')).digest('hex');
  fs.writeFileSync(worker,`#!${process.execPath}
const fs=require('node:fs'),crypto=require('node:crypto');const a=process.argv.slice(2),arg=n=>a[a.indexOf(n)+1];
const images=JSON.parse(fs.readFileSync(arg('--images')));
fs.writeFileSync(arg('--out'),JSON.stringify({images,native_tools:${JSON.stringify(inventory)},native_recipe:${JSON.stringify(recipe)},worker_sha256:crypto.createHash('sha256').update(fs.readFileSync(__filename)).digest('hex'),lambda_code:${JSON.stringify(lambdaCode)},prepared_images:Object.fromEntries(['codex','claude','antigravity','grok','muse'].map(p=>[p,'sha256:'+'b'.repeat(64)]))}));
`,{mode:0o755});
  const result = spawnSync(process.execPath, [script, "--worker",worker, "--version", version, "--images", imagesFile, "--out", outDir],
    { encoding: "utf8", env: { ...process.env, ...ciEnv, ...environment } });
  return { status: result.status, stdout: result.stdout, stderr: result.stderr, outDir, worker };
}

// Run real child processes in a tiny checkout. The CDK fixture records its
// environment and deliberately stops before template assembly; the existing
// packaging test below exercises successful synthesis and the original format.
test("build and synth omit credentials while pins receives only the reader session", t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "mar-package-environments-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const scripts = path.join(dir, "scripts"), bin = path.join(dir, "bin");
  const cdk = path.join(dir, "infrastructure/node_modules/aws-cdk/bin");
  for (const directory of [scripts, bin, cdk]) fs.mkdirSync(directory, { recursive: true });
  for (const name of ["package-release.mjs", "browser-bootstrap.mjs"])
    fs.copyFileSync(new URL(name, import.meta.url), path.join(scripts, name));
  const observations = path.join(dir, "observations.jsonl");
  const record = `const fs=require('node:fs');const record=stage=>fs.appendFileSync(${JSON.stringify(observations)},JSON.stringify({stage,env:process.env,args:process.argv.slice(2)})+'\\n');`;
  const worker = path.join(dir, "fixture-worker.cjs");
  fs.writeFileSync(worker, `#!${process.execPath}
${record}
record('pins');
const a=process.argv.slice(2),arg=n=>a[a.indexOf(n)+1];
fs.writeFileSync(arg('--out'),JSON.stringify({images:JSON.parse(fs.readFileSync(arg('--images')))}));
`, { mode: 0o755 });
  fs.writeFileSync(path.join(bin, "go"), `#!${process.execPath}
${record}
record(process.argv[2]==='run'?'lambda':'build');
if(process.argv[2]==='build')fs.copyFileSync(${JSON.stringify(worker)},process.argv[process.argv.indexOf('-o')+1]);
`, { mode: 0o755 });
  fs.writeFileSync(path.join(cdk, "cdk"), `${record}
record('synth');process.exit(42);`);
  const images = path.join(dir, "images.json");
  fs.writeFileSync(images, JSON.stringify(valid));
  const session = { AWS_ACCESS_KEY_ID: "synthetic-reader", AWS_SECRET_ACCESS_KEY: "synthetic-secret", AWS_SESSION_TOKEN: "synthetic-session" };
  const caFile = path.join(dir, "fixture-ca.pem");
  fs.writeFileSync(caFile, "");
  const networkAndBuild = {
    HTTP_PROXY: "http://synthetic-proxy-user:synthetic-proxy-password@proxy.invalid:8080",
    HTTPS_PROXY: "http://proxy.invalid:8080", NO_PROXY: "localhost,127.0.0.1",
    http_proxy: "http://proxy.invalid:8080", https_proxy: "http://proxy.invalid:8080", no_proxy: "localhost",
    SSL_CERT_FILE: caFile, SSL_CERT_DIR: dir, NODE_EXTRA_CA_CERTS: caFile,
    GOFLAGS: "-mod=readonly", GOPRIVATE: "private.example.test", GONOSUMDB: "private.example.test",
    GOINSECURE: "insecure.example.test", GOENV: "off",
  };
  // Do not inherit real parent proxy credentials into recorded observations.
  const parentEnv = {
    ...ciEnv, ...session, ...networkAndBuild, PATH: bin + path.delimiter + process.env.PATH, HOME: dir,
    AWS_CA_BUNDLE: caFile, npm_config_registry_token: "synthetic-npm-token",
    AWS_REGION: "eu-west-1", AWS_PROFILE: "unrelated-profile", AWS_CONFIG_FILE: "/unrelated/config",
    AWS_SHARED_CREDENTIALS_FILE: "/unrelated/credentials", AWS_ROLE_ARN: "unrelated-role",
    AWS_WEB_IDENTITY_TOKEN_FILE: "/unrelated/token", AWS_CONTAINER_CREDENTIALS_FULL_URI: "http://invalid",
    AWS_ENDPOINT_URL: "http://invalid", AWS_FUTURE_CREDENTIAL_SETTING: "unrelated",
    ACTIONS_ID_TOKEN_REQUEST_URL: "https://oidc.invalid", ACTIONS_ID_TOKEN_REQUEST_TOKEN: "synthetic-oidc",
    GH_TOKEN: "synthetic-github", GITHUB_TOKEN: "synthetic-github", NODE_OPTIONS: "--no-warnings",
    UNRELATED_SERVICE_TOKEN: "synthetic-unrelated-token",
  };
  for (const suppliedWorker of [false, true]) {
    fs.writeFileSync(observations, "");
    const result = spawnSync(process.execPath, [path.join(scripts, "package-release.mjs"),
      ...(suppliedWorker ? ["--worker", worker] : []), "--version", "v1.2.3", "--images", images,
      "--out", path.join(dir, suppliedWorker ? "supplied" : "built")],
      { encoding: "utf8", env: parentEnv, timeout: 30_000 });
    assert.equal(result.status, 1, result.stderr);
    assert.equal(failureRecord(result).reason, "cdk_synth_failed");
    const children = fs.readFileSync(observations, "utf8").trim().split("\n").map(JSON.parse);
    assert.deepEqual(children.map(child => child.stage), suppliedWorker ? ["pins", "synth"] : ["lambda", "build", "pins", "synth"]);
    for (const { stage, env, args } of children) {
      assert.deepEqual(Object.fromEntries(Object.entries(env).filter(([key]) => key.startsWith("AWS_"))), stage === "pins" ? { ...session, AWS_CA_BUNDLE: caFile } : {}, stage);
      assert.deepEqual(Object.keys(env).filter(key => key.startsWith("ACTIONS_") || key.startsWith("GITHUB_") || key === "GH_TOKEN" || key === "NODE_OPTIONS" || key.startsWith("npm_config_")), [], stage);
      assert.equal(env.UNRELATED_SERVICE_TOKEN, undefined, stage + " unrelated secret inheritance");
      assert.equal(env.PATH, parentEnv.PATH);
      for (const [key, value] of Object.entries(networkAndBuild)) assert.equal(env[key], value, stage + " " + key);
      for (const secret of [...Object.values(session), "synthetic-oidc", "synthetic-github", "synthetic-npm-token", "synthetic-proxy-password", "synthetic-unrelated-token"]) {
        assert.equal(JSON.stringify(args).includes(secret), false, stage + " argument disclosure");
        assert.equal((result.stdout + result.stderr).includes(secret), false, stage + " log disclosure");
      }
    }
    const native = fs.readFileSync(path.join(dir, suppliedWorker ? "supplied" : "built", "native-pins.json"), "utf8");
    for (const secret of Object.values(session)) assert.equal(native.includes(secret), false, "native-pin provenance contains credentials");
    const pins = children.find(child => child.stage === "pins");
    assert.deepEqual(pins.args.slice(0, 2), ["internal-native", "pins"]);
  }
});

// The failure is one correlated JSON record: stable reason, MAR detail.
function failureRecord(result) {
  const lines = result.stderr.trim().split("\n");
  const record = JSON.parse(lines.at(-1));
  assert.deepEqual({ level: record.level, msg: record.msg, run_id: record.run_id, run_attempt: record.run_attempt, ref: record.ref, sha: record.sha },
    { level: "ERROR", msg: "release_package_failed", run_id: "42", run_attempt: "2", ref: ciEnv.GITHUB_REF, sha: ciEnv.GITHUB_SHA });
  return record;
}

test("rejects a malformed release version with usage", t => {
  for (const version of ["1.2.3", "v1.2", "v1.2.3-", "v1.2.3+build"]) {
    const result = packageRelease(t, { version });
    assert.equal(result.status, 1, version);
    const record = failureRecord(result);
    assert.equal(record.reason, "usage", version);
    assert.match(record.detail, /^Usage: node scripts\/package-release\.mjs/, version);
    assert.equal(fs.existsSync(result.outDir), false, version);
  }
});

test("names missing, extra and invalid image targets", t => {
  const { trusted, ...missing } = valid;
  assert.ok(trusted);
  const cases = [
    [missing, "missing=[trusted] extra=[] invalid=[]"],
    [{ ...valid, reviewer: valid.trusted }, "missing=[] extra=[reviewer] invalid=[]"],
    [{ ...valid, codex: `docker.io/owner/mar/codex@sha256:${digest}` }, "missing=[] extra=[] invalid=[codex]"],
    [{ ...valid, grok: "public.ecr.aws/example/mar/grok:v1.2.3" }, "missing=[] extra=[] invalid=[grok]"],
    [{ ...valid, muse: `public.ecr.aws/example/mar/muse@sha256:${"A".repeat(64)}` }, "missing=[] extra=[] invalid=[muse]"],
    [{ ...valid, claude: 7 }, "missing=[] extra=[] invalid=[claude]"],
  ];
  for (const [images, detail] of cases) {
    const result = packageRelease(t, { images });
    assert.equal(result.status, 1, detail);
    assert.deepEqual(failureRecord(result), { ...failureRecord(result), reason: "invalid_images",
      detail: `images.json invalid: ${detail}; each of the 6 targets needs a canonical digest-pinned public.ecr.aws/<alias>/mar/<target> reference with one shared alias` });
    assert.equal(fs.existsSync(result.outDir), false);
  }
});

test("reports malformed images.json without the parser's input excerpt", t => {
  const result = packageRelease(t, { images: "{\"trusted\": ghcr" });
  assert.equal(result.status, 1);
  assert.equal(failureRecord(result).reason, "invalid_images");
  assert.equal(failureRecord(result).detail, "images.json is not valid JSON");
  assert.doesNotMatch(result.stderr, /ghcr/);
  const array = packageRelease(t, { images: [] });
  assert.equal(failureRecord(array).detail, "images.json must be a JSON object mapping each target to an image reference");
});

test("refuses to reuse an existing output directory", t => {
  let existing;
  const result = packageRelease(t, { out: dir => {
    existing = path.join(dir, "release");
    fs.mkdirSync(existing);
    fs.writeFileSync(path.join(existing, "checksums.txt"), "earlier build\n");
    return existing;
  } });
  assert.equal(result.status, 1);
  assert.equal(failureRecord(result).reason, "output_exists");
  assert.equal(failureRecord(result).detail, `Release output ${existing} already exists; choose a new directory`);
  assert.equal(fs.readFileSync(path.join(existing, "checksums.txt"), "utf8"), "earlier build\n");
  assert.deepEqual(fs.readdirSync(existing), ["checksums.txt"]);
});

// Parameter names as synthesized in MultiAgentReviewer.template.json and
// submitted by internal/install.
const synthesizedParameters = ["ArtifactsBucket", "ImageRepositoryName", "TrustedDigest", "CodexDigest", "ClaudeDigest",
  "AntigravityDigest", "GrokDigest", "MuseDigest", "ManagementCode", "WebhookCode", "ReviewStatusCode", "ReviewRecorderCode", "GitHubAppId", "GitHubInstallationId"];
const template = names => ({ Parameters: Object.fromEntries(names.map(name => [name, { Type: "String" }])) });

test("application template artifact parameters must match the release", () => {
  assert.doesNotThrow(() => checkArtifactParameters(template(synthesizedParameters)));
  assert.throws(() => checkArtifactParameters(template([...synthesizedParameters, "ScannerDigest"])),
    { reason: "template_parameters_mismatch",
      message: "Application template artifact parameters differ from the release: missing=[] extra=[ScannerDigest]" });
  assert.throws(() => checkArtifactParameters(template(synthesizedParameters.filter(name => name !== "ReviewStatusCode"))),
    { message: "Application template artifact parameters differ from the release: missing=[ReviewStatusCode] extra=[]" });
  assert.throws(() => checkArtifactParameters({}), /missing=\[TrustedDigest,CodexDigest/);
});

test("reports an unreadable images file by reason without the path", t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "mar-package-release-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const result = spawnSync(process.execPath, [script, "--version", "v1.2.3", "--images", path.join(dir, "absent.json"),
    "--out", path.join(dir, "release")], { encoding: "utf8", env: { ...process.env, ...ciEnv } });
  assert.equal(result.status, 1);
  const record = failureRecord(result);
  assert.deepEqual([record.reason, record.detail, record.code], ["images_unreadable", "images.json could not be read", "ENOENT"]);
  assert.doesNotMatch(result.stderr, /absent\.json/);
});

test("release targets are the stack's image targets", () => {
  const stack = spawnSync(process.execPath, [
    "-r", "ts-node/register/transpile-only", "-p", 'JSON.stringify(require("./lib/stack").IMAGE_TARGETS)',
  ], { cwd: new URL("../infrastructure/", import.meta.url), encoding: "utf8",
    env: { ...process.env, TS_NODE_PREFER_TS_EXTS: "true" } });
  assert.equal(stack.status, 0, stack.stderr);
  assert.deepEqual(targets, JSON.parse(stack.stdout));
});

// The real packaging path: CDK synthesis and browser release
// checksums. It needs the infrastructure dependencies (npm ci --prefix
// infrastructure) and takes minutes.
test("packages browser metadata and matching checksums without public CLI archives", { timeout: 20 * 60_000 }, t => {
  const cdk = fileURLToPath(new URL("../infrastructure/node_modules/aws-cdk/bin/cdk", import.meta.url));
  assert.ok(fs.existsSync(cdk), "infrastructure dependencies are missing; run npm ci --prefix infrastructure first");
  const session = { AWS_ACCESS_KEY_ID: "synthetic-reader", AWS_SECRET_ACCESS_KEY: "synthetic-secret", AWS_SESSION_TOKEN: "synthetic-session" };
  const result = packageRelease(t, { environment: session });
  assert.equal(result.status, 0, result.stderr);
  for (const secret of Object.values(session)) {
    assert.equal((result.stdout + result.stderr).includes(secret), false, "credential in logs");
    for (const name of ["release.json", "native-pins.json"])
      assert.equal(fs.readFileSync(path.join(result.outDir, name), "utf8").includes(secret), false, "credential in " + name);
  }
  assert.match(result.stdout, /Release metadata and checksums: /);
  const bundle = JSON.parse(fs.readFileSync(path.join(result.outDir, "release.json"), "utf8"));
  assert.equal(bundle.version, "v1.2.3");
  assert.deepEqual(bundle.images, valid);
  assert.deepEqual(bundle.lambda_code, lambdaCode);
  assert.ok(bundle.assets_template.Resources, "assets template");
  const schema = fs.readFileSync(fileURLToPath(new URL("../internal/postgres/schema.sql", import.meta.url)));
  assert.equal(bundle.schema, createHash("sha256").update(schema).digest("hex"), "release declares its history schema");
  for (const name of ["assets_template", "application_template", "bootstrap_template", "lifecycle_template"]) {
    const template = bundle[name];
    assert.deepEqual(template.Parameters.ReleaseID, {Type: "String", AllowedPattern: "[a-f0-9]{64}"}, name);
    assert.deepEqual(template.Outputs.ReleaseID, {Value: {Ref: "ReleaseID"}}, name);
    for (const resource of Object.values(template.Resources)) {
      assert.equal(JSON.stringify(resource).includes('"Ref":"ReleaseID"'), false, `${name}: release identity propagated to resource`);
    }
  }
  assert.doesNotThrow(() => checkArtifactParameters(bundle.application_template));
  const starter = browserStarter();
  const assets = bundle.assets_template;
  const bucket = assets.Resources[assets.Outputs.Bucket.Value.Ref];
  assert.equal(bucket.Type, "AWS::S3::Bucket");
  assert.equal(bucket.Properties.ObjectLockEnabled, true);
  assert.equal(bucket.Properties.ObjectLockConfiguration, undefined);
  assert.deepEqual(
    bucket.Properties.LifecycleConfiguration.Rules.map((rule) => rule.Prefix),
    ["snapshots/", "snapshots/", "status-queue/", "status-queue/", "releases/", "releases/"],
  );
  assert.deepEqual(starter.Resources.InstallerCache.Properties.LifecycleConfiguration, {
    Rules: [{ Id: "ExpireInstallerCache", Prefix: "", Status: "Enabled", ExpirationInDays: 30 }],
  });
  const installerRoleArn = "arn:aws:iam::111122223333:role/MultiAgentReviewerInstallation";
  assert.equal(installerAllows(starter, "iam:DeleteRolePolicy", installerRoleArn), true);
  assert.equal(installerAllows(starter, "iam:DeleteRole", installerRoleArn), false);
  assert.equal(installerAllows(starter, "iam:PutRolePolicy", installerRoleArn), false);
  const [vaultId, vaultAttribute] = assets.Outputs.ReviewBackupVaultName.Value["Fn::GetAtt"];
  assert.equal(vaultAttribute, "BackupVaultName");
  assert.equal(assets.Resources[vaultId].Type, "AWS::Backup::BackupVault");
  const vaultArn = "arn:aws:backup:us-east-1:111122223333:backup-vault:mar-auth-s3-7o4rcrfjwqk0";
  const keyArn = "arn:aws:kms:us-east-1:111122223333:key/74ff8aa3-69e4-4c2f-944d-35243669c705";
  const artifactsArn = "arn:aws:s3:::marassets-artifacts82dd59a1-7o4rcrfjwqk0";
  const assetsCreation = [
    ["cloudformation:CreateStack", "arn:aws:cloudformation:us-east-1:111122223333:stack/MarAssets/fixture"],
    ["s3:PutBucketPolicy", artifactsArn],
    ["s3:PutObject", `${artifactsArn}/releases/fixture/application.json`],
    ...["CreateBackupVault", "DescribeBackupVault", "GetBackupVaultAccessPolicy", "GetBackupVaultNotifications",
      "ListTags", "TagResource", "UntagResource"].map(action => [`backup:${action}`, vaultArn]),
    ...["Mount", "MountCapsule"].map(action => [`backup-storage:${action}`, "*"]),
    ...["CreateGrant", "GenerateDataKey", "Decrypt", "RetireGrant", "DescribeKey"].map(action => [`kms:${action}`, keyArn]),
  ];
  for (const [action, arn] of assetsCreation)
    assert.ok(installerAllows(starter, action, arn), `MarAssets creation needs ${action} on ${arn}`);
  // The installer role can create every managed policy the synthesized application declares.
  for (const [id, { Type, Properties }] of Object.entries(bundle.application_template.Resources)) {
    if (Type !== "AWS::IAM::ManagedPolicy") continue;
    for (const key of ["Path", "ManagedPolicyName"])
      assert.ok(["undefined", "string"].includes(typeof Properties[key]), `${id} ${key} is not a literal; extend this check`);
    const arn = `arn:aws:iam::111122223333:policy${Properties.Path ?? "/"}${Properties.ManagedPolicyName ?? `MultiAgentReviewer-${id}-GeneratedSuffix`}`;
    assert.ok(installerAllows(starter, "iam:CreatePolicy", arn), `installer cannot create ${id}`);
  }
  // The installer role can create, tag, and delete every CloudWatch alarm in application and lifecycle templates.
  const alarmActions = ["cloudwatch:PutMetricAlarm", "cloudwatch:DeleteAlarms", "cloudwatch:TagResource", "cloudwatch:ListTagsForResource", "cloudwatch:UntagResource"];
  for (const [stackName, resources] of [
    ["MultiAgentReviewer", bundle.application_template.Resources],
    ["MultiAgentReviewerLifecycle", bundle.lifecycle_template.Resources],
  ]) {
    const alarms = Object.entries(resources).filter(([, r]) => r.Type === "AWS::CloudWatch::Alarm");
    assert.ok(alarms.length > 0, `expected AWS::CloudWatch::Alarm resources in ${stackName}`);
    for (const [id, r] of alarms) {
      const explicitName = r.Properties?.AlarmName;
      assert.ok(
        explicitName === undefined || (typeof explicitName === "string" && explicitName.startsWith(`${stackName}-`)),
        `${stackName}.${id} AlarmName must be omitted or start with ${stackName}-`,
      );
      const alarmName = typeof explicitName === "string" ? explicitName : `${stackName}-${id}-AbCdEfGhIjKl`;
      const alarmArn = `arn:aws:cloudwatch:us-east-1:111122223333:alarm:${alarmName}`;
      for (const action of alarmActions) {
        assert.ok(installerAllows(starter, action, alarmArn), `installer cannot ${action} ${stackName}.${id} (${alarmArn})`);
      }
    }
  }
  const bootstrap = bundle.bootstrap_template;
  assert.ok(bootstrap, "browser bootstrap template");
  assert.equal(bootstrap.Outputs.InstallPhase.Value, "bootstrap");
  for (const key of ["ManagementUrl", "WebhookUrl"]) {
    assert.deepEqual(bootstrap.Outputs[key], bundle.application_template.Outputs[key], "permanent endpoint identity changed");
    const urlID = bootstrap.Outputs[key].Value["Fn::GetAtt"][0];
    assert.deepEqual(bootstrap.Resources[urlID], bundle.application_template.Resources[urlID], "Function URL resource was changed");
    const fnID = bootstrap.Resources[urlID].Properties.TargetFunctionArn["Fn::GetAtt"][0];
    assert.equal(bootstrap.Resources[fnID].Properties.PackageType, "Zip");
    assert.deepEqual(bootstrap.Resources[fnID].Properties.Code, bundle.application_template.Resources[fnID].Properties.Code);
    const missingLevel = structuredClone(bundle.application_template);
    delete missingLevel.Resources[fnID].Properties.Environment.Variables.MAR_LOG_LEVEL;
    assert.throws(() => bootstrapTemplate(missingLevel), { message: `Bootstrap requires MAR_LOG_LEVEL on ${fnID}` });
  }
  assert.ok(Object.keys(bootstrap.Resources).length < 25);
  assert.equal(Object.values(bootstrap.Resources).some(r=>r.Type.startsWith("AWS::SQS::")||r.Type==="AWS::Lambda::EventSourceMapping"),false,"bootstrap deferred queue");
  assert.equal(JSON.stringify(bootstrap).includes("MAR_STATUS_QUEUE"),false,"bootstrap deferred queue environment");
  assert.equal(JSON.stringify(bootstrap).includes("sqs:"),false,"bootstrap deferred queue permissions/dependencies");
  const management=Object.values(bootstrap.Resources).find(r=>r.Type==="AWS::Lambda::Function"&&r.Properties.Environment.Variables.MAR_AUTH_TABLE);
  assert.deepEqual(management.Properties.Environment.Variables.MAR_GITHUB_APP_ID,{Ref:"GitHubAppId"},"App-ID updates must affect a live bootstrap resource");
  assert.deepEqual(management.Properties.Environment.Variables.MAR_GITHUB_INSTALLATION_ID,{Ref:"GitHubInstallationId"});
  const policies=Object.values(bootstrap.Resources).filter(r=>r.Type==="AWS::IAM::Policy").flatMap(r=>r.Properties.PolicyDocument.Statement);
  for (const name of ["MultiAgentReviewerInstaller"]) {
    assert.ok(policies.some(s=>s.Action==="states:DescribeExecution"&&s.Resource.some(r=>r["Fn::Sub"].endsWith(`:execution:${name}:*`))),"Native workflow status must read the current installation workflow");
    assert.ok(policies.some(s=>s.Action==="states:ListExecutions"&&s.Resource.some(r=>r["Fn::Sub"].endsWith(`:stateMachine:${name}`))),"Queued bootstrap and manual renewal status requires native workflow history");
  }

  assert.equal(policies.some(s=>(Array.isArray(s.Action)?s.Action:[s.Action]).includes("cloudformation:DescribeStacks")),false,"Manual recovery guidance must not require discovery or guessed names for editable control stacks");
  // The final update replaces bootstrap before the installer reports
  // completion; the full management function keeps reading that progress.
  const application = bundle.application_template.Resources;
  const fullManagement = application[application[bundle.application_template.Outputs.ManagementUrl.Value["Fn::GetAtt"][0]].Properties.TargetFunctionArn["Fn::GetAtt"][0]];
  const managementRoleId = fullManagement.Properties.Role["Fn::GetAtt"][0];
  const attached = new Set(application[managementRoleId].Properties.ManagedPolicyArns?.map(policy => policy.Ref));
  const fullStatements = JSON.stringify(Object.entries(application).filter(([id, r]) =>
    (r.Type === "AWS::IAM::Policy" || r.Type === "AWS::IAM::ManagedPolicy") &&
    (r.Properties.Roles?.some(role => role.Ref === managementRoleId) || attached.has(id))
  ).flatMap(([, r]) => r.Properties.PolicyDocument.Statement));
  for (const key of ["progress", "complete", "attempt", "identity", "selection", "workflow", "execution"])
    assert.ok(fullStatements.includes(`multi-agent-reviewer/setup/${key}"`), `full management cannot read setup ${key}`);
  for (const name of ["MultiAgentReviewerInstaller"])
    assert.ok(fullStatements.includes(`:stateMachine:${name}"`) && fullStatements.includes(`:execution:${name}:*"`), `full management cannot read ${name} status`);
  assert.equal(fullStatements.includes("setup/download-authorization"), false, "full management must not read setup bearer grants");

  assert.ok(Object.entries(bootstrap.Resources).every(([id,r]) => bundle.application_template.Resources[id]?.Type === r.Type), "bootstrap introduces removable resources");
  assert.equal(Object.values(bootstrap.Resources).some(r=>r.Type.startsWith("AWS::ECS::")||r.Type.startsWith("AWS::RDS::")||r.Type==="AWS::StepFunctions::StateMachine"),false);

  // Execute the actual browser producer with the same original release bytes.
  const browserOut = path.join(result.outDir, "browser");
  const browser = spawnSync("timeout", ["-k", "30s", "180s", "go", "run", "./cmd/package-browser-release", "--worker",result.worker, "--release", path.join(result.outDir, "release.json"), "--out", browserOut], { encoding: "utf8", timeout: 220_000 });
  assert.equal(browser.status, 0, browser.stderr);
  assert.deepEqual(fs.readdirSync(browserOut).sort(), ["manifest.json", "release.json", "worker"]);
  assert.deepEqual(fs.readFileSync(path.join(browserOut, "release.json")), fs.readFileSync(path.join(result.outDir, "release.json")));
  const distribution = JSON.parse(fs.readFileSync(path.join(browserOut,"manifest.json"),"utf8"));
  assert.equal(distribution.installer_interface,5);
  assert.match(distribution.release_id,/^[a-f0-9]{64}$/);
  assert.deepEqual(Object.keys(distribution.artifacts).sort(),["release","worker"]);
  for (const [kind, artifact] of Object.entries(distribution.artifacts)) {
    const bytes=fs.readFileSync(path.join(browserOut,artifact.file));
    assert.equal(artifact.bytes,bytes.length);
    assert.equal(artifact.sha256,createHash("sha256").update(bytes).digest("hex"));
    if(kind==="release")assert.ok(bytes.length<2*1024**2);
  }

  const metadata = fs.readFileSync(path.join(result.outDir, "release.json"));
  assert.equal(fs.readFileSync(path.join(result.outDir, "checksums.txt"), "utf8"),
    `${createHash("sha256").update(metadata).digest("hex")}  release.json\n`);
  assert.equal(fs.readdirSync(result.outDir).some(file => file.endsWith(".tar.gz") || file.startsWith("build-")), false);

});


test("the generated setup template projects its log level to every function and build", () => {
  const { Resources, Parameters } = browserStarter();
  assert.deepEqual(Object.keys(Parameters).filter(name => /loglevel/i.test(name)), ["LogLevel"]);
  assert.equal(Parameters.LogLevel.Type, "String");
  assert.equal(Parameters.LogLevel.Default, "INFO");
  assert.deepEqual(Parameters.LogLevel.AllowedValues, ["DEBUG", "INFO", "WARN", "ERROR"]);
  const byType = type => Object.entries(Resources).filter(([, r]) => r.Type === type);

  assert.deepEqual(byType("AWS::ECS::TaskDefinition"), []);
  // Lambda and CodeBuild create their groups on first write; an update leaves
  // this stack in place, so it must not declare groups it cannot later manage.
  assert.deepEqual(byType("AWS::Logs::LogGroup"), []);
  const functions = byType("AWS::Lambda::Function");
  const projects = byType("AWS::CodeBuild::Project");
  assert.ok(projects.length > 0);
  for (const [id, project] of projects) {
    assert.deepEqual(project.Properties.Environment.EnvironmentVariables.filter(v => v.Name === "MAR_LOG_LEVEL"), [
      { Name: "MAR_LOG_LEVEL", Value: { Ref: "LogLevel" }, Type: "PLAINTEXT" },
    ], id);
  }
  assert.deepEqual(functions.map(([id]) => id).sort(), [
    "ControlTask", "Progress", "Starter", "StatusReporter",
  ]);
  for (const [id, fn] of functions) {
    assert.deepEqual(fn.Properties.Environment.Variables.MAR_LOG_LEVEL, { Ref: "LogLevel" }, id);
    assert.match(fn.Properties.Runtime, /^python/, id);
    assert.deepEqual(fn.Properties.LoggingConfig, {
      LogFormat: "JSON",
      ApplicationLogLevel: "DEBUG",
      SystemLogLevel: "WARN",
    }, id);
    const roleId = fn.Properties.Role["Fn::GetAtt"][0];
    assert.ok(Resources[roleId].Properties.ManagedPolicyArns.some(
      arn => arn["Fn::Sub"].endsWith("/AWSLambdaBasicExecutionRole"),
    ), id);
  }

  const machines = byType("AWS::StepFunctions::StateMachine");
  assert.deepEqual(machines.map(([id]) => id), ["InstallWorkflow"]);
  for (const [id, machine] of machines) {
    assert.deepEqual(machine.Properties.LoggingConfiguration, {
      Level: "OFF",
      IncludeExecutionData: false,
    }, id);
    const roleId = machine.Properties.RoleArn["Fn::GetAtt"][0];
    assert.doesNotMatch(JSON.stringify(Resources[roleId]), /"logs:/i);
  }
});

// Lambda's Python runtime sets the root logger to the function's application
// log level (DEBUG here) and attaches its own handler before loading the code.
const lambdaRuntime = String.raw`
import logging, sys, types
root = logging.getLogger()
root.setLevel(logging.DEBUG)
handler = logging.StreamHandler(sys.stdout)
handler.setFormatter(logging.Formatter("runtime %(name)s %(message)s"))
root.addHandler(handler)
sdk = types.SimpleNamespace(client=None, Session=None, SigV4Auth=None, AWSRequest=None,
                            Config=None, ClientError=Exception)
for name in ["boto3", "botocore", "botocore.auth", "botocore.awsrequest", "botocore.config", "botocore.exceptions"]:
    sys.modules[name] = sdk
module = {"__name__": "index"}
exec(compile(open(sys.argv[1]).read(), "index", "exec"), module)
for level in ["debug", "info", "warning"]:
    getattr(logging.getLogger("botocore.endpoint"), level)("sdk " + level)
    getattr(module["app_log"], level)("mar " + level)
`;

test("generated setup functions keep SDK debug records out of the logs while MAR's level is honoured", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "mar-setup-logging-"));
  try {
    for (const [id, fn] of Object.entries(browserStarter().Resources).filter(([, r]) => r.Type === "AWS::Lambda::Function")) {
      const source = path.join(dir, `${id}.py`);
      fs.writeFileSync(source, fn.Properties.Code.ZipFile);
      // Lines in emission order: each SDK record precedes MAR's record at the same level.
      for (const [level, expected] of [
        ["DEBUG", ["mar debug", "mar info", "runtime botocore.endpoint sdk warning", "mar warning"]],
        ["WARN", ["runtime botocore.endpoint sdk warning", "mar warning"]],
      ]) {
        const env = { ...Object.fromEntries(Object.keys(fn.Properties.Environment.Variables).map(name => [name, "x"])), MAR_LOG_LEVEL: level };
        const result = spawnSync("timeout", ["-k", "10s", "60s", "python3", "-I", "-B", "-c", lambdaRuntime, source],
          { encoding: "utf8", env: { PATH: process.env.PATH, ...env }, timeout: 90_000 });
        assert.equal(result.status, 0, `${id} ${level}: ${result.stderr}`);
        assert.deepEqual(result.stdout.trim().split("\n"), expected, `${id} ${level}`);
      }
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("starter can deploy native tasks and a first failed install does not reserve its fixed project forever",()=>{
 const template=browserStarter();
 for(const key of ["InstallerProject","InstallerRole"])assert.equal(template.Resources[key].DeletionPolicy,"RetainExceptOnCreate");
 const statements=template.Resources.InstallerRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 const actions=new Set(statements.flatMap(s=>s.Action));
 for(const action of ["ecs:CreateCluster","ecs:RegisterTaskDefinition","ecs:TagResource","ecs:DescribeTaskDefinition","ecs:DeleteCluster","ecs:DeregisterTaskDefinition"])assert.ok(actions.has(action),`installer cannot perform required CloudFormation operation ${action}`);
 assert.ok(installerAllows(template,"iam:CreateServiceLinkedRole","arn:aws:iam::111122223333:role/aws-service-role/ecs.amazonaws.com/AWSServiceRoleForECS"),"installer must retain service-linked-role creation");
 assert.equal(template.Resources.InstallerProject.Properties.ConcurrentBuildLimit,1);
 assert.ok(template.Resources.InstallerProject.Properties.TimeoutInMinutes<60,"worker must finish before the custom-resource callback expires");
 for(const key of ["DownloadToken","SetupToken"])assert.notEqual(template.Parameters[key].NoEcho,true,"AWS ignores NoEcho values in quick-create links");
});

// Evaluates the starter's installer role policy for one action and resource
// ARN, using IAM's case-insensitive action and wildcard matching. Statement
// shapes it cannot evaluate fail.
function installerAllows(template,action,arn,{account="111122223333",region="us-east-1",context={}}={}){
 const resolve=value=>{
  if(typeof value==="string")return value;
  if(value.Ref==="AWS::AccountId")return account;
  assert.ok(Object.keys(value).length===1&&typeof value["Fn::Sub"]==="string",`unsupported installer policy Resource ${JSON.stringify(value)}`);
  return value["Fn::Sub"].replace(/\$\{AWS::Partition\}/g,"aws").replace(/\$\{AWS::AccountId\}/g,account).replace(/\$\{AWS::Region\}/g,region);
 };
 const matches=(pattern,value,flags="")=>new RegExp(`^${pattern.replace(/[.+^${}()|[\]\\]/g,"\\$&").replace(/\*/g,".*").replace(/\?/g,".")}$`,flags).test(value);
 const resourcesMatch=s=>[s.Resource??s.NotResource].flat().map(resolve).some(r=>matches(r,arn));
 const applies=s=>[s.Action].flat().some(a=>matches(a,action,"i"))&&(s.NotResource?!resourcesMatch(s):resourcesMatch(s))&&
  Object.entries(s.Condition??{}).every(([operator,entries])=>Object.entries(entries).every(([key,value])=>{
   const found=[value].flat().map(resolve).includes(context[key]);
   return operator==="StringEquals"?found:!found;
  }));
 const statements=template.Resources.InstallerRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 for(const s of statements){
  assert.deepEqual(Object.keys(s).filter(k=>!["Sid","Effect","Action","Resource","NotResource","Condition"].includes(k)),[],`unsupported installer policy statement ${JSON.stringify(s)}`);
  assert.ok((s.Resource===undefined)!==(s.NotResource===undefined));
  for(const [operator,entries] of Object.entries(s.Condition??{})){
   assert.ok(["StringEquals","StringNotEquals"].includes(operator),"unsupported condition operator");
   for(const value of Object.values(entries))[value].flat().forEach(resolve);
  }
  [s.Resource??s.NotResource].flat().forEach(resolve);
 }
 return statements.some(s=>s.Effect==="Allow"&&applies(s))&&!statements.some(s=>s.Effect==="Deny"&&applies(s));
}

test("fresh Assets installs allow Object Lock before the bucket has an owner or a known name",()=>{
 const template=browserStarter();
 assert.deepEqual(template.Resources.InstallerProject.Properties.ServiceRole,{'Fn::GetAtt':['InstallerRole','Arn']});
 assert.deepEqual(template.Resources.InstallerRole.Properties.AssumeRolePolicyDocument.Statement[0].Principal,{Service:'codebuild.amazonaws.com'});
 for(const name of ["marassets-artifacts82dd59a1-4ukiglzx4ptw","marassets-renamedartifacts0123-abcd"]){
  const bucket=`arn:aws:s3:::${name}`;
  for(const action of ["s3:CreateBucket","s3:PutBucketVersioning","s3:PutBucketObjectLockConfiguration","s3:PutLifecycleConfiguration"]){
   assert.equal(installerAllows(template,action,bucket,{context:{}}),true,`${action} must work before ownership context exists`);
  }
 }
});

test("installer can create, use and clean up the asset notification role within its namespace",()=>{
 const template=browserStarter(),account="111122223333";
 // The asset template has a generated Lambda role, AWSLambdaBasicExecutionRole
 // attachment and inline notification policy; it creates no managed policy.
 const role=`arn:aws:iam::${account}:role/MarAssets-BucketNotificationsHandler050a0587b754454-afu4N4D0TbmV`;
 const actions=["iam:CreateRole","iam:GetRole","iam:TagRole","iam:UntagRole","iam:UpdateAssumeRolePolicy","iam:PassRole",
  "iam:AttachRolePolicy","iam:DetachRolePolicy","iam:ListAttachedRolePolicies",
  "iam:PutRolePolicy","iam:GetRolePolicy","iam:ListRolePolicies","iam:ListRoleTags","iam:DeleteRolePolicy","iam:DeleteRole"];
 for(const action of actions){
  assert.ok(installerAllows(template,action,role,{account}),`installer cannot ${action} the asset notification role`);
  for(const other of [`arn:aws:iam::${account}:role/CustomerRole`,`arn:aws:iam::${account}:role/team/MarAssets-NotificationRole`,
   `arn:aws:iam::${account}:role/MarAssetsOther-NotificationRole`,`arn:aws:iam::${account}:role/MarAssets-ops/CustomerRole`,
   `arn:aws:iam::${account}:role/MarAssets-x/CustomerRole`,`arn:aws:iam::${account}:role/MarAssets-team/CustomerRole`,"arn:aws:iam::222233334444:role/MarAssets-NotificationRole"])
   assert.equal(installerAllows(template,action,other,{account}),false,`installer can ${action} ${other}`);
 }
 for(const action of ["iam:CreatePolicy","iam:DeletePolicy"])
  assert.equal(installerAllows(template,action,`arn:aws:iam::${account}:policy/MarAssets-NotificationPolicy`,{account}),false,
   "inline notification policy must not grant an asset managed-policy namespace");
});

for(const [description,roles,actions] of [
 ["creates and cleans up truncated lifecycle roles",[
  "MultiAgentReviewerLifecyc-PhaseWorkerRole8D1F0A2B-LF2Eh6PoJ8TP",
  "MultiAgentReviewerLifecyc-BackupServiceRole3CD57978-2sIyyrCd2lnG",
  "MultiAgentReviewerLifecycle-ReplayRoleD94AFF0C-geaw4UOSxNE6",
  "MultiAgentReviewerLifecycle-WorkflowRole21EC4257-fgHFbVVHkGlW",
 ],["iam:CreateRole","iam:GetRole","iam:TagRole","iam:UntagRole","iam:UpdateAssumeRolePolicy","iam:PassRole",
  "iam:AttachRolePolicy","iam:DetachRolePolicy","iam:ListAttachedRolePolicies",
  "iam:PutRolePolicy","iam:GetRolePolicy","iam:ListRolePolicies","iam:ListRoleTags","iam:DeleteRolePolicy","iam:DeleteRole"]],
 ["updates lifecycle role settings",[
  "MultiAgentReviewerLifecyc-PhaseWorkerRole8D1F0A2B-LF2Eh6PoJ8TP",
  "MultiAgentReviewerLifecyc-BackupServiceRole3CD57978-2sIyyrCd2lnG",
  "MultiAgentReviewerLifecycle-ReplayRoleD94AFF0C-geaw4UOSxNE6",
  "MultiAgentReviewerLifecycle-WorkflowRole21EC4257-fgHFbVVHkGlW",
 ],["iam:UpdateRole","iam:UpdateRoleDescription"]],
])test(`installer ${description} only within its namespace`,()=>{
 const template=browserStarter(),account="111122223333";
 // Exact physical names from the failed installation: CloudFormation shortened
 // the stack prefix for the two longest role names to meet IAM's length limit.
 for(const role of roles){
  const arn=`arn:aws:iam::${account}:role/${role}`;
  assert.deepEqual(actions.filter(action=>!installerAllows(template,action,arn,{account})),[],`missing permissions for ${role}`);
  for(const action of actions){
   for(const other of [`arn:aws:iam::222233334444:role/${role}`,`arn:aws:iam::${account}:role/team/${role}`,
    `arn:aws:iam::${account}:role/CustomerRole`,`arn:aws:iam::${account}:role/MultiAgentReviewerLifecycOther-Role`,
    `arn:aws:iam::${account}:role/MultiAgentReviewerLifecycleOther-Role`,
    `arn:aws:iam::${account}:role/MultiAgentReviewerLifecyc-team/CustomerRole`,
    `arn:aws:iam::${account}:role/MultiAgentReviewerLifecycle-team/CustomerRole`,
    `arn:aws:iam::${account}:role/MultiAgentReviewer-team/AdminRole`,`arn:aws:iam::${account}:role/MultiAgentReviewer-team/CustomerRole`])
    assert.equal(installerAllows(template,action,other,{account}),false,`installer can ${action} ${other}`);
  }
 }
});

test("installer can create a lifecycle backup vault and read its readiness without deleting it",()=>{
 const template=browserStarter();
 const vault="arn:aws:backup:us-east-1:111122223333:backup-vault:MultiAgentReviewerPreUpdate";
 const key="arn:aws:kms:us-east-1:111122223333:key/74ff8aa3-69e4-4c2f-944d-35243669c705";
 // Required vault-create dependencies and provider read operations, excluding
 // optional notification/lock configuration and destructive operations.
 const required=[
  ...["backup:CreateBackupVault","backup:DescribeBackupVault","backup:PutBackupVaultAccessPolicy","backup:TagResource","backup:UntagResource","backup:ListTags",
   "backup:GetBackupVaultAccessPolicy","backup:GetBackupVaultNotifications"].map(action=>[action,vault]),
  ...["backup-storage:Mount","backup-storage:MountCapsule"].map(action=>[action,"*"]),
  ...["kms:CreateGrant","kms:GenerateDataKey","kms:Decrypt","kms:RetireGrant","kms:DescribeKey"].map(action=>[action,key]),
 ];
 assert.deepEqual(required.filter(([action,arn])=>!installerAllows(template,action,arn)),[],"missing vault create/read permissions");
 assert.equal(installerAllows(template,"backup:DeleteBackupVault",vault),false);
 assert.equal(installerAllows(template,"kms:ScheduleKeyDeletion",key),false);
});

test("installer can read lifecycle recovery key readiness without destructive key authority",()=>{
 const template=browserStarter(),key="arn:aws:kms:us-east-1:111122223333:key/74ff8aa3-69e4-4c2f-944d-35243669c705";
 const actions=["kms:DescribeKey","kms:GetKeyPolicy","kms:GetKeyRotationStatus","kms:ListResourceTags"];
 assert.deepEqual(actions.filter(action=>!installerAllows(template,action,key)),[],"missing key provider read permissions");
 for(const action of ["kms:ScheduleKeyDeletion","kms:DisableKey"])
  assert.equal(installerAllows(template,action,key),false,`installer can ${action} the recovery key`);
});

test("customer ECR Public login allows its bearer dependency without requiring service context",()=>{
 const template=browserStarter();
 for(const service of [undefined,"codeartifact.amazonaws.com","ecr-public.amazonaws.com"]){
  const context=service?{"sts:AWSServiceName":service}:{};
  assert.ok(installerAllows(template,"sts:GetServiceBearerToken","*",{context}),"ECR Public bearer dependency must be allowed without requiring service context");
  for(const action of ["sts:GetCallerIdentity","lambda:GetAccountSettings","ecr:GetAuthorizationToken","ecr-public:GetAuthorizationToken"])
   assert.ok(installerAllows(template,action,"*",{context}),`${action} must not inherit the bearer-token condition`);
 }
 const statements=template.Resources.InstallerRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 assert.deepEqual(statements.filter(s=>s.Action==="sts:GetServiceBearerToken"),[
  {Effect:"Allow",Action:"sts:GetServiceBearerToken",Resource:"*"},
 ]);
 assert.equal(installerAllows(template,"codeartifact:GetAuthorizationToken","*"),false,"bearer dependency must not grant CodeArtifact parent authorization");
});

test("installer manages the stack's generated managed policies but no policies outside the MAR namespace",()=>{
 const template=browserStarter(),account="111122223333";
 // CloudFormation names an unnamed AWS::IAM::ManagedPolicy <stack>-<logical ID>-<suffix>.
 const marPolicy=`arn:aws:iam::${account}:policy/MultiAgentReviewer-ReviewMachineRoleOverflowPolicy184C173AA-0Zae9llBoqPd`;
 const marRole=`arn:aws:iam::${account}:role/MultiAgentReviewer-ReviewMachineRole645479C0-AbCdEf`;
 // AWS::IAM::ManagedPolicy create/read/update/delete handler permissions on the policy itself.
 const policyActions=["iam:CreatePolicy","iam:GetPolicy","iam:GetPolicyVersion","iam:ListEntitiesForPolicy","iam:ListPolicyVersions","iam:CreatePolicyVersion","iam:DeletePolicyVersion","iam:DeletePolicy"];
 for(const action of policyActions){
  assert.ok(installerAllows(template,action,marPolicy,{account}),`installer cannot ${action} a MAR managed policy`);
  for(const other of [`arn:aws:iam::${account}:policy/CustomerPolicy`,`arn:aws:iam::${account}:policy/team/MultiAgentReviewer-Policy`,"arn:aws:iam::222233334444:policy/MultiAgentReviewer-Policy","arn:aws:iam::aws:policy/AdministratorAccess",
   `arn:aws:iam::${account}:policy/MultiAgentReviewer-shared/CustomerPolicy`,`arn:aws:iam::${account}:policy/MultiAgentReviewer-x/P`,`arn:aws:iam::${account}:policy/MultiAgentReviewerLifecycle-team/P`])
   assert.equal(installerAllows(template,action,other,{account}),false,`installer can ${action} ${other}`);
 }
 // Attachment is authorized on the role; the application never attaches users or groups.
 for(const action of ["iam:AttachRolePolicy","iam:DetachRolePolicy"]){
  assert.ok(installerAllows(template,action,marRole,{account}),`installer cannot ${action} a MAR role`);
  for(const role of ["CustomerRole","MultiAgentReviewer-team/AdminRole"])
   assert.equal(installerAllows(template,action,`arn:aws:iam::${account}:role/${role}`,{account}),false);
 }
 for(const action of ["iam:AttachUserPolicy","iam:AttachGroupPolicy"])
  assert.equal(installerAllows(template,action,`arn:aws:iam::${account}:user/MultiAgentReviewer-User`,{account})||installerAllows(template,action,`arn:aws:iam::${account}:group/MultiAgentReviewer-Group`,{account}),false);
});

test("AWS installation form explains each field and uses one administrator identity", () => {
  const template = browserStarter();
  const ui = template.Metadata["AWS::CloudFormation::Interface"];
  assert.equal(ui.ParameterLabels.AdminID.default, "GitHub administrator user ID");
  assert.match(template.Parameters.AdminID.Description, /Changing this value selects a different administrator/);
  assert.equal("AdminLogin" in template.Parameters, false);
  assert.equal(template.Resources.InstallerProject.Properties.Environment.EnvironmentVariables.some(v=>v.Name==="MAR_INITIAL_ADMIN_LOGIN"), false);
  for (const name of ["AdminID", "InstallationID", "DownloadToken", "SetupToken", "ReleaseID", "WorkerSHA256", "ReleaseSHA256"]) {
    assert.ok(ui.ParameterLabels[name]?.default.length > 10, `Missing user-facing label for ${name}`);
    assert.ok(template.Parameters[name]?.Description.length > 40, `Missing explanation for ${name}`);
    assert.ok(template.Parameters[name]?.ConstraintDescription, `Missing actionable validation for ${name}`);
    assert.equal(ui.ParameterGroups.flatMap(g=>g.Parameters).filter(p=>p===name).length, 1, `Missing or repeated group for ${name}`);
  }
  for (const name of ["DownloadToken", "SetupToken"]) assert.match(template.Parameters[name].Description, /keep private/);
  assert.equal(template.Resources.InstallerProject.Properties.Name, "MultiAgentReviewerInstaller");
  assert.equal(template.Resources.InstallWorkflow.Properties.StateMachineName, "MultiAgentReviewerInstaller");
  assert.equal(JSON.parse(template.Resources.InstallWorkflow.Properties.DefinitionString).States.RunBuild.Arguments.ProjectName, "MultiAgentReviewerInstaller");
});


test("installer worker deadline includes AWS queue and provisioning time", async () => {
  const definition=JSON.parse(browserStarter().Resources.InstallWorkflow.Properties.DefinitionString);
  const task=definition.States.RunBuild;
  const expression=task.Arguments.EnvironmentVariablesOverride.slice(2,-2);
  const env=[{Name:"MAR_BROWSER_PHASE",Value:"bootstrap",Type:"PLAINTEXT"}];
  const result=await jsonata(expression).evaluate({}, {states:{input:{env},context:{Execution:{StartTime:"2026-10-16T10:00:00.000Z"},State:{EnteredTime:"2026-10-16T12:00:00.000Z"}}}});
  assert.deepEqual(result[0],env[0]);
  const deadline=result.find(v=>v.Name==="MAR_INSTALL_DEADLINE");
  assert.equal(deadline.Value,"2026-10-16T12:46:00.000Z");
  assert.ok(Date.parse(deadline.Value)<Date.parse("2026-10-16T12:00:00.000Z")+task.TimeoutSeconds*1000);
  assert.ok(definition.TimeoutSeconds > 8*3600+task.TimeoutSeconds);
  assert.equal(definition.States.WaitForProfile.Type,"Wait");
  assert.equal(definition.States.WaitForProfile.Next,"VerifyAdministrator");
  assert.equal(definition.States.ReportResult,undefined);
  assert.equal(definition.StartAt,"Prepare");
});

test("interface5 controls are ready before acknowledgement, with private starter and constrained progress authority", () => {
  const template = browserStarter(), resources = template.Resources;
  assert.deepEqual(Object.keys(template.Parameters).sort(), ["AdminID","ExpectedAWSAccount","InstallationID","DownloadToken","SetupToken","ReleaseID","WorkerSHA256","ReleaseSHA256","LogLevel"].sort());
  assert.equal(resources.ProgressURL.Properties.TargetFunctionArn["Fn::GetAtt"][0],"Progress");
  assert.equal(resources.ProgressURL.Properties.AuthType,"NONE");
  assert.equal(resources.ProgressInvokePermission.Properties.InvokedViaFunctionUrl,true);
  assert.equal(resources.FailureReporter,undefined);
  assert.equal(resources.ResponseRole,undefined);
  for (const id of ["InstallerCache","InstallerProject","ControlTask","ProgressURL","ProgressURLPermission","ProgressInvokePermission","InstallWorkflow"]) assert.ok(resources.Installation.DependsOn.includes(id));
  for (const id of ["InstallerCache","InstallerProject","InstallWorkflow","ControlTask","Progress","ProgressURL"]) assert.equal(resources[id].DeletionPolicy,"RetainExceptOnCreate");
  const allowed = new Set(resources.ProgressRole.Properties.Policies.flatMap(policy => policy.PolicyDocument.Statement).flatMap(statement => statement.Action));
  assert.deepEqual([...allowed].sort(),["ssm:GetParameter","ssm:PutParameter","states:StartExecution","states:DescribeExecution"].sort());
  assert.equal("MAR_DOWNLOAD_TOKEN" in resources.Progress.Properties.Environment.Variables,false);
  for (const id of ["Starter","Progress","ControlTask"]) assert.ok(Buffer.byteLength(resources[id].Properties.Code.ZipFile)<4*1024*1024,"inline code exceeds the 4MB zip ceiling even before compression");
  const definition = JSON.parse(resources.InstallWorkflow.Properties.DefinitionString);
  assert.equal(definition.States.VerifyAdministrator.Next,"VerificationResult");
  assert.equal(definition.States.VerificationResult.Default,"InstallationPaused");
  assert.equal(definition.States.InstallationPaused.Type,"Fail");
  assert.equal(definition.States.VerifyOutcome.Next,"OutcomeResult");
  // Build failures in every phase go to the failure handler and terminal Fail,
  // never the non-bootstrap successful-outcome path.
  assert.equal(definition.States.RunBuild.Catch[0].Next,"BuildFailure");
  assert.equal(definition.States.BuildFailure.Parameters.Payload.operation,"failure");
  assert.equal(definition.States.BuildFailure.Next,"InstallationPaused");
  assert.equal(JSON.stringify(definition).includes("callback"),false);
});


test("build catches expose only allowlisted names and transient Lambda invocations have bounded retries",async()=>{
  const definition=JSON.parse(browserStarter().Resources.InstallWorkflow.Properties.DefinitionString);
  for(const name of ["Prepare","VerifyAdministrator","VerifyOutcome","BuildFailure"]) {
    const task=definition.States[name];const retry=task.Retry[0];
    assert.deepEqual(retry.ErrorEquals,["Lambda.ClientExecutionTimeoutException","Lambda.ServiceException","Lambda.AWSLambdaException","Lambda.SdkClientException","Lambda.TooManyRequestsException"]);
    assert.equal(retry.MaxAttempts,3);assert.equal(retry.IntervalSeconds,2);assert.equal(retry.BackoffRate,2);assert.equal(retry.MaxDelaySeconds,8);
    assert.equal(task.TimeoutSeconds,55);
  }
  const expression=definition.States.RunBuild.Catch[0].Output.slice(2,-2);
  for(const error of ["CodeBuild.AccountLimitExceededException","CodeBuild.AccessDeniedException","States.Timeout","untrusted SECRET"]) {
    const input={execution:"approved-execution",env:[]};
    const output=await jsonata(expression).evaluate({}, {states:{input,errorOutput:{Error:error,Cause:"SECRET raw CodeBuild cause"}}});
    assert.equal(output.build_error,error==="untrusted SECRET"?"BuildStartFailed":error);
    assert.equal(output.execution,input.execution);
    assert.equal(JSON.stringify(output).includes("SECRET"),false);
    assert.equal("Cause"in output,false);
  }
  assert.equal(definition.States.BuildFailure.Next,"InstallationPaused");
  assert.equal(definition.States.InstallationPaused.Type,"Fail");
});


test("new installer binds the selected AWS account and enforces account-global uniqueness without a vendor AWS role",()=>{
 const template=browserStarter(),r=template.Resources;
 assert.deepEqual(template.Rules.DestinationAccount.Assertions[0].Assert,{"Fn::Equals":[{Ref:"ExpectedAWSAccount"},{Ref:"AWS::AccountId"}]});
 assert.match(template.Rules.DestinationAccount.Assertions[0].AssertDescription,/Switch AWS sign-in/);
 assert.equal(r.InstallerRole.Properties.RoleName,"MultiAgentReviewerInstallation");
 assert.equal(r.InstallerRole.DeletionPolicy,"RetainExceptOnCreate");
 assert.deepEqual(r.InstallerProject.Properties.Environment.EnvironmentVariables.find(v=>v.Name==="MAR_EXPECTED_ACCOUNT").Value,{Ref:"ExpectedAWSAccount"});
 assert.deepEqual(r.ControlTask.Properties.Environment.Variables.MAR_EXPECTED_ACCOUNT,{Ref:"ExpectedAWSAccount"});
 assert.equal(r.StatusSchedule.Properties.ScheduleExpression,"rate(1 minute)");
 assert.equal(r.StatusPermission.Properties.Principal,"events.amazonaws.com");
 assert.deepEqual(r.StatusPermission.Properties.SourceArn,{"Fn::GetAtt":["StatusSchedule","Arn"]});
 assert.equal(r.StatusReporter.Properties.ReservedConcurrentExecutions,undefined);
 // Failed scheduled runs are not retried asynchronously on top of the next run.
 assert.deepEqual(r.StatusInvokeConfig.Properties,{FunctionName:{Ref:"StatusReporter"},Qualifier:"$LATEST",MaximumRetryAttempts:0,MaximumEventAgeInSeconds:60});
 assert.equal(Object.values(r).some(v=>v.Type==="AWS::Lambda::Url" && v.Properties.TargetFunctionArn?.["Fn::GetAtt"]?.[0]==="StatusReporter"),false);
 const statements=r.StatusRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 assert.deepEqual(statements.flatMap(s=>[s.Action]).flat().sort(),["ssm:GetParameter","ssm:PutParameter","events:DisableRule"].sort());
 assert.deepEqual(r.InstallerRole.Properties.AssumeRolePolicyDocument.Statement[0].Principal,{Service:"codebuild.amazonaws.com"});
});

test("installer grants scoped CloudWatch alarm permissions, tag-read parity, and fits IAM/CFN size limits", () => {
  const template = browserStarter();
  const account = "111122223333";
  const region = "us-east-1";

  // CloudWatch DescribeAlarms on * and negative check for unrelated CloudWatch/SNS actions.
  assert.equal(installerAllows(template, "cloudwatch:DescribeAlarms", "*", { account, region }), true);
  assert.equal(installerAllows(template, "cloudwatch:PutDashboard", "*", { account, region }), false);
  for (const snsAction of ["sns:CreateTopic", "sns:Publish", "sns:Subscribe"]) {
    assert.equal(installerAllows(template, snsAction, "*", { account, region }), false);
    assert.equal(
      installerAllows(template, snsAction, `arn:aws:sns:${region}:${account}:MultiAgentReviewer-Topic`, { account, region }),
      false,
    );
  }

  // Scoped CloudWatch alarm permissions across all MAR stack prefixes and strict negative isolation.
  const alarmActions = [
    "cloudwatch:PutMetricAlarm",
    "cloudwatch:DeleteAlarms",
    "cloudwatch:TagResource",
    "cloudwatch:ListTagsForResource",
    "cloudwatch:UntagResource",
  ];
  const allowedAlarmArns = [
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewer-AlarmWebhookErrorsCC6079D6-1A2B3C4D5E6F`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-1A2B3C4D5E6F`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecyc-AlarmFailureErrors7340BB18-1A2B3C4D5E6F`,
  ];
  const deniedAlarmArns = [
    `arn:aws:cloudwatch:${region}:${account}:alarm:OtherApp-Alarm`,
    `arn:aws:cloudwatch:${region}:222233334444:alarm:MultiAgentReviewer-Alarm`,
    `arn:aws:cloudwatch:us-west-2:${account}:alarm:MultiAgentReviewer-Alarm`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerOther-Alarm`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycleOther-Alarm`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycOther-Alarm`,
  ];
  for (const action of alarmActions) {
    for (const arn of allowedAlarmArns) {
      assert.equal(installerAllows(template, action, arn, { account, region }), true, `${action} must allow ${arn}`);
    }
    for (const arn of deniedAlarmArns) {
      assert.equal(installerAllows(template, action, arn, { account, region }), false, `${action} must deny ${arn}`);
    }
  }

  // Parity actions: iam:ListRoleTags, ssm:ListTagsForResource, backup:UntagResource.
  assert.equal(
    installerAllows(template, "iam:ListRoleTags", `arn:aws:iam::${account}:role/MultiAgentReviewer-WebhookRole-123`, { account, region }),
    true,
  );
  assert.equal(
    installerAllows(template, "iam:ListRoleTags", `arn:aws:iam::${account}:role/OtherApp-Role`, { account, region }),
    false,
  );
  assert.equal(
    installerAllows(template, "iam:ListRoleTags", "arn:aws:iam::222233334444:role/MultiAgentReviewer-WebhookRole-123", { account, region }),
    false,
  );

  assert.equal(
    installerAllows(template, "ssm:ListTagsForResource", `arn:aws:ssm:${region}:${account}:parameter/multi-agent-reviewer/license/installation`, { account, region }),
    true,
  );
  for (const deniedParam of [
    `arn:aws:ssm:${region}:${account}:parameter/other/secret`,
    `arn:aws:ssm:${region}:${account}:parameter/multi-agent-reviewer-other/secret`,
    `arn:aws:ssm:${region}:222233334444:parameter/multi-agent-reviewer/license/installation`,
    `arn:aws:ssm:us-west-2:${account}:parameter/multi-agent-reviewer/license/installation`,
  ]) {
    assert.equal(
      installerAllows(template, "ssm:ListTagsForResource", deniedParam, { account, region }),
      false,
      `ssm:ListTagsForResource must deny ${deniedParam}`,
    );
  }
  assert.equal(installerAllows(template, "backup:UntagResource", "*", { account, region }), true);

  // Guardrails: single CustomerInstallation inline policy within IAM 10,240-byte limit & CFN S3 1 MiB limit.
  const policies = template.Resources.InstallerRole.Properties.Policies;
  assert.equal(policies.length, 1);
  assert.equal(policies[0].PolicyName, "CustomerInstallation");
  const policyNonWs = JSON.stringify(policies[0].PolicyDocument).replace(/\s+/g, "");
  assert.ok(Buffer.byteLength(policyNonWs, "utf8") < 10240, `CustomerInstallation policy too large: ${Buffer.byteLength(policyNonWs, "utf8")} bytes`);
  const templateBytes = Buffer.byteLength(JSON.stringify(template), "utf8");
  assert.ok(templateBytes < 1048576, `starter template exceeds 1 MiB S3 limit: ${templateBytes} bytes`);
});
