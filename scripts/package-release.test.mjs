import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createHash } from "node:crypto";
import jsonata from "../infrastructure/node_modules/jsonata/jsonata.js";
import { browserStarter } from "./browser-starter.mjs";
import { checkImageParameters, targets } from "./package-release.mjs";
import { checkPackages, main as privacyMain } from "./package-release-privacy.mjs";

const script = fileURLToPath(new URL("./package-release.mjs", import.meta.url));
const digest = "a".repeat(64);
const valid = Object.fromEntries(["trusted", "codex", "claude", "antigravity", "grok", "muse", "webhook", "review-status", "management"]
  .map(target => [target, `ghcr.io/owner/mar/${target}@sha256:${digest}`]));
const ciEnv = { GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "2", GITHUB_REF: "refs/tags/v1.2.3", GITHUB_SHA: "c".repeat(40) };

// Runs the packaging command as the release workflow does. The failing cases
// stop at validation before synthesis, so no CDK or Go build runs.
function packageRelease(t, { version = "v1.2.3", images = valid, out } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "mar-package-release-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const imagesFile = path.join(dir, "images.json");
  fs.writeFileSync(imagesFile, typeof images === "string" ? images : JSON.stringify(images));
  const outDir = out ? out(dir) : path.join(dir, "release");
  const result = spawnSync(process.execPath, [script, "--version", version, "--images", imagesFile, "--out", outDir],
    { encoding: "utf8", env: { ...process.env, ...ciEnv } });
  return { status: result.status, stdout: result.stdout, stderr: result.stderr, outDir };
}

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
  const { management, ...missing } = valid;
  assert.ok(management);
  const cases = [
    [missing, "missing=[management] extra=[] invalid=[]"],
    [{ ...valid, reviewer: valid.trusted }, "missing=[] extra=[reviewer] invalid=[]"],
    [{ ...valid, codex: `docker.io/owner/mar/codex@sha256:${digest}` }, "missing=[] extra=[] invalid=[codex]"],
    [{ ...valid, grok: "ghcr.io/owner/mar/grok:v1.2.3" }, "missing=[] extra=[] invalid=[grok]"],
    [{ ...valid, "review-status": `ghcr.io/owner/mar/review-status@sha256:${"A".repeat(64)}` }, "missing=[] extra=[] invalid=[review-status]"],
    [{ ...valid, webhook: 7 }, "missing=[] extra=[] invalid=[webhook]"],
  ];
  for (const [images, detail] of cases) {
    const result = packageRelease(t, { images });
    assert.equal(result.status, 1, detail);
    assert.deepEqual(failureRecord(result), { ...failureRecord(result), reason: "invalid_images",
      detail: `images.json invalid: ${detail}; each of the 9 targets needs a digest-pinned GHCR reference` });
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
  "AntigravityDigest", "GrokDigest", "MuseDigest", "WebhookDigest", "ReviewStatusDigest", "ManagementDigest", "GitHubAppId", "GitHubInstallationId"];
const template = names => ({ Parameters: Object.fromEntries(names.map(name => [name, { Type: "String" }])) });

test("application template digest parameters must match the release targets", () => {
  assert.doesNotThrow(() => checkImageParameters(template(synthesizedParameters)));
  assert.throws(() => checkImageParameters(template([...synthesizedParameters, "ScannerDigest"])),
    { reason: "template_parameters_mismatch",
      message: "Application template image parameters differ from release targets: missing=[] extra=[ScannerDigest]" });
  assert.throws(() => checkImageParameters(template(synthesizedParameters.filter(name => name !== "ReviewStatusDigest"))),
    { message: "Application template image parameters differ from release targets: missing=[ReviewStatusDigest] extra=[]" });
  assert.throws(() => checkImageParameters({}), /missing=\[TrustedDigest,CodexDigest/);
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
  const stack = fs.readFileSync(fileURLToPath(new URL("../infrastructure/lib/stack.ts", import.meta.url)), "utf8");
  const declared = /export const IMAGE_TARGETS = \[([^\]]*)\]/.exec(stack);
  assert.ok(declared, "IMAGE_TARGETS declaration not found in infrastructure/lib/stack.ts");
  assert.deepEqual(targets, [...declared[1].matchAll(/"([^"]+)"/g)].map(match => match[1]));
});

// Fake gh: maps each package path to a gh result; records every lookup.
function fakeGh(results) {
  const calls = [];
  const gh = args => {
    calls.push(args);
    const target = decodeURIComponent(args[1].split("/").at(-1)).split("/").at(-1);
    return results[target] ?? { status: 0, stdout: JSON.stringify({ visibility: "private" }) };
  };
  return { gh, calls };
}

function privacy({ args, env = {}, results = {} }) {
  const { gh, calls } = fakeGh(results);
  const lines = [];
  const status = privacyMain({ args, gh, write: line => lines.push(line),
    env: { ...ciEnv, IMAGE_NAMESPACE: "conn-castle/mar", OWNER_TYPE: "Organization", ...env } });
  const records = lines.map(line => JSON.parse(line));
  for (const record of records) {
    assert.deepEqual([record.msg, record.run_id, record.run_attempt, record.ref, record.sha],
      ["release_package_privacy", "42", "2", ciEnv.GITHUB_REF, ciEnv.GITHUB_SHA]);
  }
  return { status, records, calls };
}

test("package privacy passes every private package and absent packages before the first push", () => {
  const before = privacy({ args: ["before_push"], results: { codex: { status: 1, stdout: JSON.stringify({ message: "Not Found", status: "404" }) } } });
  assert.equal(before.status, 0);
  assert.equal(before.calls.length, targets.length);
  assert.deepEqual(before.calls[0], ["api", "/orgs/conn-castle/packages/container/mar%2Ftrusted"]);
  assert.deepEqual(before.records, [{ ...before.records[0], level: "INFO", stage: "before_push", reason: "private", checked: 9 }]);
  const after = privacy({ args: ["after_push", "--target", "review-status"] });
  assert.equal(after.status, 0);
  assert.deepEqual(after.calls, [["api", "/orgs/conn-castle/packages/container/mar%2Freview-status"]]);
  assert.equal(after.records[0].checked, 1);
});

test("package privacy names public packages and differentiates lookup failures", () => {
  const cases = [
    [["before_push"], { grok: { status: 0, stdout: JSON.stringify({ visibility: "public" }) } },
      { stage: "before_push", target: "grok", reason: "package_public", visibility: "public" }],
    [["after_push", "--target", "grok"], { grok: { status: 0, stdout: "not json" } },
      { stage: "after_push", target: "grok", reason: "package_public", visibility: "unknown" }],
    // After a push the package must exist: 404 is a failure, not absence.
    [["after_push", "--target", "grok"], { grok: { status: 1, stdout: JSON.stringify({ status: "404" }) } },
      { stage: "after_push", target: "grok", reason: "package_lookup_failed", gh_exit: 1, http_status: 404 }],
    [["before_push"], { claude: { status: 1, stdout: JSON.stringify({ message: "Forbidden", status: "403" }) } },
      { stage: "before_push", target: "claude", reason: "package_lookup_failed", gh_exit: 1, http_status: 403 }],
    [["before_push"], { trusted: { status: 1, stdout: "" } },
      { stage: "before_push", target: "trusted", reason: "package_lookup_failed", gh_exit: 1 }],
    [["before_push"], { trusted: { status: null, error: Object.assign(new Error("spawn gh ENOENT"), { code: "ENOENT" }) } },
      { stage: "before_push", target: "trusted", reason: "package_lookup_failed", gh_error: "ENOENT" }],
  ];
  for (const [args, results, expected] of cases) {
    const result = privacy({ args, results });
    assert.equal(result.status, 1, JSON.stringify(expected));
    assert.equal(result.records.length, 1);
    const { level, detail, ...fields } = result.records[0];
    assert.equal(level, "ERROR");
    assert.equal(typeof detail, "string");
    assert.deepEqual(fields, { msg: "release_package_privacy", ...Object.fromEntries(Object.entries(ciEnv)
      .map(([key, value]) => [key.replace("GITHUB_", "").toLowerCase(), value])), ...expected });
    assert.doesNotMatch(JSON.stringify(result.records), /Forbidden|ENOENT spawn|not json/);
  }
});

test("package privacy refuses a user namespace and invalid invocations", () => {
  const user = privacy({ args: ["before_push"], env: { OWNER_TYPE: "User" } });
  assert.equal(user.status, 1);
  assert.equal(user.calls.length, 0);
  assert.equal(user.records[0].reason, "owner_not_organization");
  for (const args of [[], ["during_push"], ["after_push", "--target", "scanner"], ["after_push", "--bogus"]]) {
    const result = privacy({ args });
    assert.equal(result.status, 1, args.join(" "));
    assert.equal(result.records[0].reason, "usage", args.join(" "));
    assert.equal(result.calls.length, 0);
  }
  assert.equal(privacy({ args: ["before_push"], env: { IMAGE_NAMESPACE: "conn-castle" } }).records[0].reason, "usage");
});

test("checkPackages stops at the first failing target", () => {
  const { gh, calls } = fakeGh({ codex: { status: 0, stdout: JSON.stringify({ visibility: "internal" }) } });
  const logged = [];
  assert.equal(checkPackages({ stage: "before_push", owner: "o", repo: "mar", ownerType: "Organization", gh,
    log: (level, fields) => logged.push({ level, ...fields }) }), false);
  assert.equal(calls.length, 2);
  assert.deepEqual(logged.map(record => [record.level, record.target, record.visibility]), [["ERROR", "codex", "internal"]]);
});

// The real packaging path: CDK synthesis, four cross-builds, archives and
// checksums. It needs the infrastructure dependencies (npm ci --prefix
// infrastructure) and takes minutes.
test("packages four archives, the release bundle, and matching checksums", { timeout: 20 * 60_000 }, t => {
  const cdk = fileURLToPath(new URL("../infrastructure/node_modules/aws-cdk/bin/cdk", import.meta.url));
  assert.ok(fs.existsSync(cdk), "infrastructure dependencies are missing; run npm ci --prefix infrastructure first");
  const result = packageRelease(t);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /Release archives and checksums: /);
  const bundle = JSON.parse(fs.readFileSync(path.join(result.outDir, "release.json"), "utf8"));
  assert.equal(bundle.version, "v1.2.3");
  assert.deepEqual(bundle.images, valid);
  assert.ok(bundle.assets_template.Resources, "assets template");
  assert.doesNotThrow(() => checkImageParameters(bundle.application_template));
  // The installer role can create every managed policy the synthesized stack declares.
  const starter = browserStarter();
  for (const [id, { Type, Properties }] of Object.entries(bundle.application_template.Resources)) {
    if (Type !== "AWS::IAM::ManagedPolicy") continue;
    for (const key of ["Path", "ManagedPolicyName"])
      assert.ok(["undefined", "string"].includes(typeof Properties[key]), `${id} ${key} is not a literal; extend this check`);
    const arn = `arn:aws:iam::111122223333:policy${Properties.Path ?? "/"}${Properties.ManagedPolicyName ?? `MultiAgentReviewer-${id}-GeneratedSuffix`}`;
    assert.ok(installerAllows(starter, "iam:CreatePolicy", arn), `installer cannot create ${id}`);
  }
  const bootstrap = bundle.bootstrap_template;
  assert.ok(bootstrap, "browser bootstrap template");
  assert.equal(bootstrap.Outputs.InstallPhase.Value, "bootstrap");
  for (const key of ["ManagementUrl", "WebhookUrl"]) {
    assert.deepEqual(bootstrap.Outputs[key], bundle.application_template.Outputs[key], "permanent endpoint identity changed");
    const urlID = bootstrap.Outputs[key].Value["Fn::GetAtt"][0];
    assert.deepEqual(bootstrap.Resources[urlID], bundle.application_template.Resources[urlID], "Function URL resource was changed");
    const fnID = bootstrap.Resources[urlID].Properties.TargetFunctionArn["Fn::GetAtt"][0];
    assert.equal(bootstrap.Resources[fnID].Properties.PackageType, "Image");
    assert.deepEqual(bootstrap.Resources[fnID].Properties.Code, bundle.application_template.Resources[fnID].Properties.Code);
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
  const fullStatements = JSON.stringify(Object.values(application).filter(r=>r.Type==="AWS::IAM::Policy"&&r.Properties.Roles.some(role=>role.Ref===fullManagement.Properties.Role["Fn::GetAtt"][0])).flatMap(r=>r.Properties.PolicyDocument.Statement));
  for (const key of ["progress", "complete", "attempt", "identity", "selection", "workflow", "execution"])
    assert.ok(fullStatements.includes(`multi-agent-reviewer/setup/${key}"`), `full management cannot read setup ${key}`);
  for (const name of ["MultiAgentReviewerInstaller"])
    assert.ok(fullStatements.includes(`:stateMachine:${name}"`) && fullStatements.includes(`:execution:${name}:*"`), `full management cannot read ${name} status`);
  assert.equal(fullStatements.includes("setup/download-authorization"), false, "full management must not read setup bearer grants");

  assert.ok(Object.entries(bootstrap.Resources).every(([id,r]) => bundle.application_template.Resources[id]?.Type === r.Type), "bootstrap introduces removable resources");
  assert.equal(Object.values(bootstrap.Resources).some(r=>r.Type.startsWith("AWS::ECS::")||r.Type.startsWith("AWS::RDS::")||r.Type==="AWS::StepFunctions::StateMachine"),false);

  const archives = ["linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"].map(platform => `mar_v1.2.3_${platform}.tar.gz`);
  const sha256 = file => createHash("sha256").update(fs.readFileSync(path.join(result.outDir, file))).digest("hex");
  assert.equal(fs.readFileSync(path.join(result.outDir, "checksums.txt"), "utf8"),
    [...archives, "release.json"].map(file => `${sha256(file)}  ${file}`).join("\n") + "\n");
  for (const archive of archives) {
    const listing = spawnSync("tar", ["-tzf", path.join(result.outDir, archive)], { encoding: "utf8" });
    assert.equal(listing.stdout, "mar\n", archive);
  }
});


test("starter can deploy native tasks and a first failed install does not reserve its fixed project forever",()=>{
 const template=browserStarter();
 for(const key of ["InstallerProject","InstallerRole"])assert.equal(template.Resources[key].DeletionPolicy,"RetainExceptOnCreate");
 const statements=template.Resources.InstallerRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 const actions=new Set(statements.flatMap(s=>s.Action));
 for(const action of ["ecs:CreateCluster","ecs:RegisterTaskDefinition","ecs:TagResource","ecs:DescribeTaskDefinition","ecs:DeleteCluster","ecs:DeregisterTaskDefinition"])assert.ok(actions.has(action),`installer cannot perform required CloudFormation operation ${action}`);
 assert.equal(template.Resources.InstallerProject.Properties.ConcurrentBuildLimit,1);
 assert.ok(template.Resources.InstallerProject.Properties.TimeoutInMinutes<60,"worker must finish before the custom-resource callback expires");
 for(const key of ["DownloadToken","SetupToken"])assert.notEqual(template.Parameters[key].NoEcho,true,"AWS ignores NoEcho values in quick-create links");
});

// Evaluates the starter's installer role policy for one action and resource
// ARN, using IAM's case-insensitive action and wildcard matching. Statement
// shapes it cannot evaluate (conditions, Not* elements, other intrinsics) fail.
function installerAllows(template,action,arn,{account="111122223333",region="us-east-1"}={}){
 const resolve=value=>{
  if(typeof value==="string")return value;
  assert.ok(Object.keys(value).length===1&&typeof value["Fn::Sub"]==="string",`unsupported installer policy Resource ${JSON.stringify(value)}`);
  return value["Fn::Sub"].replace(/\$\{AWS::Partition\}/g,"aws").replace(/\$\{AWS::AccountId\}/g,account).replace(/\$\{AWS::Region\}/g,region);
 };
 const matches=(pattern,value,flags="")=>new RegExp(`^${pattern.replace(/[.+^${}()|[\]\\]/g,"\\$&").replace(/\*/g,".*").replace(/\?/g,".")}$`,flags).test(value);
 const applies=s=>[s.Action].flat().some(a=>matches(a,action,"i"))&&[s.Resource].flat().map(resolve).some(r=>matches(r,arn));
 const statements=template.Resources.InstallerRole.Properties.Policies.flatMap(p=>p.PolicyDocument.Statement);
 for(const s of statements){
  assert.deepEqual(Object.keys(s).filter(k=>!["Sid","Effect","Action","Resource"].includes(k)),[],`unsupported installer policy statement ${JSON.stringify(s)}`);
  [s.Resource].flat().forEach(resolve);
 }
 return statements.some(s=>s.Effect==="Allow"&&applies(s))&&!statements.some(s=>s.Effect==="Deny"&&applies(s));
}

test("installer manages the stack's generated managed policies but no policies outside the MAR namespace",()=>{
 const template=browserStarter(),account="111122223333";
 // CloudFormation names an unnamed AWS::IAM::ManagedPolicy <stack>-<logical ID>-<suffix>.
 const marPolicy=`arn:aws:iam::${account}:policy/MultiAgentReviewer-ReviewMachineRoleOverflowPolicy184C173AA-0Zae9llBoqPd`;
 const marRole=`arn:aws:iam::${account}:role/MultiAgentReviewer-ReviewMachineRole645479C0-AbCdEf`;
 // AWS::IAM::ManagedPolicy create/read/update/delete handler permissions on the policy itself.
 const policyActions=["iam:CreatePolicy","iam:GetPolicy","iam:GetPolicyVersion","iam:ListEntitiesForPolicy","iam:ListPolicyVersions","iam:CreatePolicyVersion","iam:DeletePolicyVersion","iam:DeletePolicy"];
 for(const action of policyActions){
  assert.ok(installerAllows(template,action,marPolicy,{account}),`installer cannot ${action} a MAR managed policy`);
  for(const other of [`arn:aws:iam::${account}:policy/CustomerPolicy`,`arn:aws:iam::${account}:policy/team/MultiAgentReviewer-Policy`,"arn:aws:iam::222233334444:policy/MultiAgentReviewer-Policy","arn:aws:iam::aws:policy/AdministratorAccess"])
   assert.equal(installerAllows(template,action,other,{account}),false,`installer can ${action} ${other}`);
 }
 // Attachment is authorized on the role; the application never attaches users or groups.
 for(const action of ["iam:AttachRolePolicy","iam:DetachRolePolicy"]){
  assert.ok(installerAllows(template,action,marRole,{account}),`installer cannot ${action} a MAR role`);
  assert.equal(installerAllows(template,action,`arn:aws:iam::${account}:role/CustomerRole`,{account}),false);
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
  for (const name of ["AdminID", "InstallationID", "DownloadToken", "SetupToken", "ReleaseID", "WorkerSHA256", "BundleSHA256"]) {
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

test("interface 4 controls are ready before acknowledgement, with private starter and constrained progress authority", () => {
  const template = browserStarter(), resources = template.Resources;
  assert.deepEqual(Object.keys(template.Parameters).sort(), ["AdminID","ExpectedAWSAccount","InstallationID","DownloadToken","SetupToken","ReleaseID","WorkerSHA256","BundleSHA256"].sort());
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
