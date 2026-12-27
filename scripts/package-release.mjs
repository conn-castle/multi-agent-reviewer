#!/usr/bin/env node
// Package browser/internal release metadata from digest-pinned images.
// Native-pin reads use an AWS reader session; this command never uploads artifacts.
// A failure is one JSON line on stderr: msg release_package_failed, a stable
// reason, and a MAR-authored detail. Build tools keep their own output.
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { parseArgs } from "node:util";
import { bootstrapTemplate } from "./browser-bootstrap.mjs";

// The single list of release image targets; release.yml and the package
// publisher read it from here. checkArtifactParameters ties it to the stack.
export const targets = ["trusted", "codex", "claude", "antigravity", "grok", "muse"];
// The Lambda packages the worker carries (LambdaPackages in internal/install).
export const lambdaPackages = ["management", "webhook", "review-status", "review-recorder"];
const usage = "Usage: node scripts/package-release.mjs --version vX.Y.Z --images images.json --out <new-directory>";
export const validPublicAlias = alias => typeof alias === "string" && alias.length >= 2 && alias.length <= 50 && alias === alias.trim() && /^[a-z][a-z0-9]+(?:[._-][a-z0-9]+)*$/.test(alias);
const imageReference = /^public\.ecr\.aws\/([^/]+)\/mar\/([a-z-]+)@sha256:[a-f0-9]{64}$/;

function failure(reason, detail, fields = {}) {
  return Object.assign(new Error(detail), { reason, fields });
}

// Runs a build tool with its own output inherited; a failure names the step.
function run(reason, detail, command, args, options) {
  try {
    execFileSync(command, args, options);
  } catch (error) {
    throw failure(reason, detail, { exit_code: error.status ?? undefined, signal: error.signal ?? undefined, code: error.code });
  }
}

// Mirrors releaseParameter in infrastructure/lib/release.ts and the installer's
// CloudFormation parameter names: review-status -> ReviewStatusCode.
function artifactParameter(name, kind) {
  return name.split("-").map(part => part[0].toUpperCase() + part.slice(1)).join("") + kind;
}

function parseOptions(args) {
  let values;
  try {
    ({ values } = parseArgs({ args, options: {
      worker: {type:"string"}, version: { type: "string" }, images: { type: "string" }, out: { type: "string" },
    } }));
  } catch {
    throw failure("usage", usage);
  }
  if (!/^v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/.test(values.version ?? "") || !values.images || !values.out) {
    throw failure("usage", usage);
  }
  return values;
}

// Names every missing, extra and malformed target instead of one generic error.
export function parseImages(text) {
  let images;
  try { images = JSON.parse(text); } catch { throw failure("invalid_images", "images.json is not valid JSON"); }
  if (images === null || typeof images !== "object" || Array.isArray(images)) {
    throw failure("invalid_images", "images.json must be a JSON object mapping each target to an image reference");
  }
  const missing = targets.filter(target => !Object.hasOwn(images, target));
  const extra = Object.keys(images).filter(key => !targets.includes(key));
  const invalid = targets.filter(target => Object.hasOwn(images, target) &&
    !(typeof images[target] === "string" && images[target] === images[target].trim() && imageReference.test(images[target]) && validPublicAlias(images[target].match(imageReference)[1]) && images[target].match(imageReference)[2] === target));
  const aliases = new Set(Object.values(images).map(ref => typeof ref === "string" ? ref.match(imageReference)?.[1] : undefined));
  if (missing.length || extra.length || invalid.length || aliases.size !== 1) {
    throw failure("invalid_images", `images.json invalid: missing=[${missing}] extra=[${extra}] invalid=[${invalid}]; each of the ${targets.length} targets needs a canonical digest-pinned public.ecr.aws/<alias>/mar/<target> reference with one shared alias`);
  }
  return images;
}

// The installer supplies one parameter per release image and Lambda package. A
// stack artifact outside the release would otherwise fail only at install time.
export function checkArtifactParameters(template) {
  const actual = Object.keys(template?.Parameters ?? {}).filter(name => /(?:Digest|Code)$/.test(name));
  const expected = [...targets.map(name => artifactParameter(name, "Digest")), ...lambdaPackages.map(name => artifactParameter(name, "Code"))];
  const missing = expected.filter(name => !actual.includes(name));
  const extra = actual.filter(name => !expected.includes(name));
  if (missing.length || extra.length) {
    throw failure("template_parameters_mismatch", `Application template artifact parameters differ from the release: missing=[${missing}] extra=[${extra}]`);
  }
}

// Keep build/synth inputs explicit. This limits credential inheritance; code in
// the same CI job is not sandboxed by these child environments.
function childEnvironments(env) {
  const build = Object.fromEntries([
    "PATH", "HOME", "TMPDIR", "TMP", "TEMP", "SystemRoot", "LANG", "LC_ALL",
    "GOCACHE", "GOMODCACHE", "GOPATH", "GOPROXY", "GOSUMDB", "GOTOOLCHAIN",
    "GOFLAGS", "GOPRIVATE", "GONOSUMDB", "GOINSECURE", "GOENV",
    "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
    "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
  ].filter(key => env[key] !== undefined).map(key => [key, env[key]]));
  const pins = { ...build };
  // AWS_CA_BUNDLE configures TLS, not credential identity, and is pins-only.
  for (const key of ["AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CA_BUNDLE"]) {
    if (env[key] !== undefined) pins[key] = env[key];
  }
  return { build, pins };
}

function main(args) {
  const values = parseOptions(args);
  const childEnv = childEnvironments(process.env);
  const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
  const out = path.resolve(values.out);
  let text;
  try { text = fs.readFileSync(values.images, "utf8"); } catch (error) {
    throw failure("images_unreadable", "images.json could not be read", { code: error.code });
  }
  const images = parseImages(text);
  if (fs.existsSync(out)) throw failure("output_exists", `Release output ${out} already exists; choose a new directory`);
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.mkdirSync(out); // Require an unused output directory.
  // The worker embeds the Lambda packages, so build those first. Build it ONCE, compute against actual published pins with that exact binary,
  // and retain it for packaging without another Go compilation.
  const worker = values.worker ? path.resolve(values.worker) : path.join(out,"worker");
  if (!values.worker) run("lambda_packages_failed","Lambda package build failed","go",["run","./cmd/package-lambdas"],{cwd:root,stdio:"inherit",env:childEnv.build,timeout:240000});
  if (!values.worker) run("worker_build_failed","Installation worker build failed","go",["build","-trimpath","-buildvcs=false","-ldflags=-s -w -buildid=","-o",worker,"./cmd/browser-install"],{cwd:root,stdio:"inherit",env:{...childEnv.build,CGO_ENABLED:"0",GOOS:"linux",GOARCH:"amd64"},timeout:240000});
  const nativeFile=path.join(out,"native-pins.json");
  run("native_preparation_failed","Could not compute prepared runtime pins",worker,["internal-native","pins","--images",path.resolve(values.images),"--out",nativeFile],{cwd:root,stdio:"inherit",env:childEnv.pins,timeout:28*60*1000});
  const native=JSON.parse(fs.readFileSync(nativeFile,"utf8"));
  if (targets.some(target=>native.images?.[target]!==images[target])) throw failure("native_inputs_mismatch","Prepared runtimes do not match published bases");
  const assembly = path.join(out, "assembly");
  run("cdk_synth_failed", "CDK synthesis of the release templates failed", process.execPath, ["node_modules/aws-cdk/bin/cdk", "synth",
    "MarAssets", "MultiAgentReviewer", "MultiAgentReviewerLifecycle", "--output", assembly,
    "--no-version-reporting", "--no-path-metadata", "--no-asset-metadata", "--lookups", "false", "--quiet"], {
    cwd: path.join(root, "infrastructure"), stdio: "inherit", env: childEnv.build,
  });
  const bundle = {
    version: values.version, images, native_worker_sha256:native.worker_sha256, native_tools:native.native_tools, native_recipe:native.native_recipe, prepared_images:native.prepared_images, lambda_code:native.lambda_code,
    assets_template: JSON.parse(fs.readFileSync(path.join(assembly, "MarAssets.template.json"), "utf8")),
    application_template: JSON.parse(fs.readFileSync(path.join(assembly, "MultiAgentReviewer.template.json"), "utf8")),
  };
  checkArtifactParameters(bundle.application_template);
  bundle.bootstrap_template = bootstrapTemplate(bundle.application_template);
  bundle.lifecycle_template = JSON.parse(fs.readFileSync(path.join(assembly,"MultiAgentReviewerLifecycle.template.json"),"utf8"));
  // Updates only install releases whose history schema equals the installed one.
  bundle.schema = createHash("sha256").update(fs.readFileSync(path.join(root, "internal/postgres/schema.sql"))).digest("hex");
  const raw = JSON.stringify(bundle);
  fs.writeFileSync(path.join(out, "release.json"), raw);
  fs.writeFileSync(path.join(out, "checksums.txt"), `${createHash("sha256").update(raw).digest("hex")}  release.json\n`);
  console.log(`Release metadata and checksums: ${out}`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    main(process.argv.slice(2));
  } catch (error) {
    const env = process.env;
    // Only MAR-authored detail is logged; an unexpected error is named by type.
    const known = typeof error?.reason === "string";
    console.error(JSON.stringify({
      level: "ERROR", msg: "release_package_failed",
      run_id: env.GITHUB_RUN_ID, run_attempt: env.GITHUB_RUN_ATTEMPT, ref: env.GITHUB_REF, sha: env.GITHUB_SHA,
      reason: known ? error.reason : "unexpected_error",
      detail: known ? error.message : "Release packaging failed unexpectedly",
      error_type: known ? undefined : error?.name, code: known ? undefined : error?.code,
      ...(known ? error.fields : {}),
    }));
    process.exitCode = 1;
  }
}
