#!/usr/bin/env node
// Original release bytes and classified public projections only. No build,
// recursive upload, credential forwarding, HEAD/absence, overwrite or delete.
import fs from "node:fs";
import path from "node:path";
import https from "node:https";
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";

export const account = "555566667777",
  region = "us-east-1",
  stackName = "mar-ecr-public-publisher";
const repository = "conn-castle/multi-agent-reviewer",
  protocol = "mar-lifecycle/1";
const hashPattern = /^[a-f0-9]{64}$/,
  versionPattern = /^v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/;
const components = ["aurora", "dynamodb", "efs", "s3", "configuration"];
export const releaseFiles = Object.freeze({
  worker: 128 << 20,
  "release.json": 2 << 20,
  "manifest.json": 2 << 20,
  "compatibility.json": 2 << 20,
  "checksums.txt": 64 << 10,
  ...Object.fromEntries(
    [
      "README.md",
      "agent-layer-LICENSE.txt",
      "gh-LICENSE.txt",
      "go-dependencies.txt",
    ].map((n) => ["third-party/" + n, 2 << 20]),
  ),
});
export const sha256 = (raw) => createHash("sha256").update(raw).digest("hex");
const need = (ok, message) => {
  if (!ok) throw new Error(message);
};
const exact = (v, keys) =>
  v &&
  typeof v === "object" &&
  !Array.isArray(v) &&
  Object.keys(v).length === keys.length &&
  keys.every((key) => Object.hasOwn(v, key));
// Match the complete string: RegExp.test coerces values and $ accepts a final newline.
const matches = (pattern, value) =>
  typeof value === "string" && pattern.exec(value)?.[0] === value;
const encode = (v) => Buffer.from(JSON.stringify(v, null, 2) + "\n");
function json(raw) {
  try {
    const text = new TextDecoder("utf-8", { fatal: true }).decode(raw),
      value = JSON.parse(text);
    // JSON.parse discards duplicate keys. Refuse them before publishing original
    // bytes, so a shadowed field cannot smuggle private text past the allowlist.
    const tokens =
        text.match(
          /"(?:\\.|[^"\\])*"|[{}:[\],]|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null/g,
        ) ?? [],
      objects = [];
    for (let i = 0; i < tokens.length; i++) {
      if (tokens[i] === "{") objects.push(new Set());
      else if (tokens[i] === "}") objects.pop();
      else if (tokens[i + 1] === ":") {
        const key = JSON.parse(tokens[i]),
          keys = objects.at(-1);
        need(!keys.has(key), "Duplicate JSON key");
        keys.add(key);
      }
    }
    return value;
  } catch {
    throw new Error("Artifact JSON is invalid or contains duplicate keys");
  }
}
function pin(v, raw) {
  return v && v.sha256 === sha256(raw) && v.bytes === raw.length;
}
function regular(file, limit, privateInput = false) {
  // Check every path component, not just the final entry. No symlink traversal.
  const absolute = path.resolve(file);
  let current = path.parse(absolute).root;
  for (const part of absolute.slice(current.length).split(path.sep)) {
    current = path.join(current, part);
    need(
      !fs.lstatSync(current).isSymbolicLink(),
      "Symlink inputs are forbidden",
    );
  }
  const fd = fs.openSync(
    absolute,
    fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW,
  );
  try {
    const s = fs.fstatSync(fd);
    need(
      s.isFile() && s.size > 0 && s.size <= limit,
      "Artifact is not a bounded regular file",
    );
    need(
      !privateInput || (s.mode & 0o777) === 0o600,
      "Private classified inputs require mode 0600",
    );
    const raw = Buffer.alloc(s.size);
    let offset = 0;
    while (offset < raw.length) {
      const n = fs.readSync(fd, raw, offset, raw.length - offset, null);
      need(n > 0, "Artifact changed while reading");
      offset += n;
    }
    const extra = Buffer.alloc(1);
    need(
      fs.readSync(fd, extra, 0, 1, null) === 0,
      "Artifact grew while reading",
    );
    return raw;
  } finally {
    fs.closeSync(fd);
  }
}
function safeLocal(root, relative) {
  need(
    typeof relative === "string" &&
      relative.length > 0 &&
      !relative.includes("\\") &&
      !path.isAbsolute(relative) &&
      relative.split("/").every((p) => p && p !== "." && p !== ".."),
    "Invalid explicit artifact path",
  );
  return path.join(root, relative);
}
function privateWrite(file, value) {
  fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
  fs.writeFileSync(file, encode(value), { mode: 0o600 });
  fs.chmodSync(file, 0o600);
}
export function releaseContext(env) {
  need(
    matches(versionPattern, env.TAG ?? "") &&
      env.GITHUB_REF === `refs/tags/${env.TAG}` &&
      matches(/^[a-f0-9]{40}$/, env.GITHUB_SHA ?? "") &&
      matches(/^\d+$/, env.GITHUB_RUN_ID ?? "") &&
      matches(/^\d+$/, env.GITHUB_RUN_ATTEMPT ?? "") &&
      env.GITHUB_REPOSITORY === repository,
    "Release requires the exact repository, tag, revision and workflow run",
  );
  return {
    repository,
    version: env.TAG,
    revision: env.GITHUB_SHA,
    run_id: env.GITHUB_RUN_ID,
    run_attempt: env.GITHUB_RUN_ATTEMPT,
  };
}
export function validateArtifactDestination(value) {
  need(
    Array.isArray(value?.Stacks) && value.Stacks.length === 1,
    "Expected one actual publisher stack",
  );
  const s = value.Stacks[0];
  need(
    s.StackName === stackName &&
      matches(
        new RegExp(
          `^arn:aws:cloudformation:${region}:${account}:stack/${stackName}/[a-zA-Z0-9-]+$`,
        ),
        s.StackId ?? "",
      ) &&
      ["CREATE_COMPLETE", "UPDATE_COMPLETE"].includes(s.StackStatus),
    "Publisher stack identity, region or stable status differs",
  );
  need(
    Array.isArray(s.Outputs) &&
      new Set(s.Outputs.map((o) => o.OutputKey)).size === s.Outputs.length,
    "Publisher stack outputs invalid",
  );
  const out = Object.fromEntries(
    s.Outputs.map((o) => [o.OutputKey, o.OutputValue]),
  );
  need(
    matches(
      /^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/,
      out.ArtifactBucketName ?? "",
    ) &&
      matches(
        /^[a-z0-9]+\.cloudfront\.net$/,
        out.ArtifactDistributionDomainName ?? "",
      ) &&
      matches(/^[A-Z0-9]{8,32}$/, out.ArtifactDistributionId ?? ""),
    "Publisher stack lacks valid artifact outputs; update the retained vendor stack before any push",
  );
  return {
    bucket: out.ArtifactBucketName,
    domain: out.ArtifactDistributionDomainName,
    distribution: out.ArtifactDistributionId,
    stack: s.StackId,
  };
}
// Bounded AWS CLI, with diagnostic codes only: never echo raw credential-bearing
// stderr. Injection is at this transport boundary for offline orchestration tests.
export function awsCLI(args, { profile } = {}) {
  let completed = false;
  try {
    const raw = execFileSync(
      "timeout",
      [
        "-k",
        "5s",
        "45s",
        "aws",
        ...args,
        "--region",
        region,
        "--output",
        "json",
        "--no-cli-pager",
        ...(profile ? ["--profile", profile] : []),
      ],
      {
        encoding: "utf8",
        timeout: 51000,
        maxBuffer: 2 << 20,
        env: {
          ...process.env,
          AWS_MAX_ATTEMPTS: "1",
          AWS_CLI_AUTO_PROMPT: "off",
          AWS_IGNORE_CONFIGURED_ENDPOINT_URLS: "true",
        },
        stdio: ["ignore", "pipe", "pipe"],
      },
    );
    completed = true;
    return JSON.parse(raw);
  } catch (error) {
    const code = String(error.stderr ?? "").match(
      /An error occurred \(([A-Za-z0-9]+)\)/,
    )?.[1];
    // A missing response (transport interruption/timeout) is ambiguous, never
    // absence. Explicit denied/validation errors are not retried as lost writes.
    const ambiguous =
      [
        "InternalError",
        "ServiceUnavailable",
        "SlowDown",
        "RequestTimeout",
      ].includes(code) ||
      matches(/^5\d\d$/, code) ||
      (!code &&
        (completed ||
          error.status === 137 ||
          error.status === 124 ||
          error.code === "ETIMEDOUT" ||
          /(?:connection|timed out|timeout|endpoint|SSL)/i.test(
            String(error.stderr ?? ""),
          )));
    throw Object.assign(
      new Error(
        `AWS ${args[0]} ${args[1]} failed (${code ?? (ambiguous ? "transport" : "invalid-response")})`,
      ),
      { awsCode: code, ambiguous },
    );
  }
}
export function artifactPreflight(mode, env, profile, aws = awsCLI) {
  need(
    mode === "release" || mode === "qualification",
    "Unknown publication mode",
  );
  if (mode === "release") {
    releaseContext(env);
    need(!profile, "Tagged release must not select a profile");
  } else
    need(
      profile === "multi-agent-reviewer-prod-sso",
      "Qualification requires the explicit existing vendor SSO profile",
    );
  // An explicit region on every command wins over local AWS configuration.
  const identity = aws(["sts", "get-caller-identity"], { profile });
  need(
    identity.Account === account,
    "Publication requires vendor account 555566667777",
  );
  if (mode === "release")
    need(
      identity.Arn ===
        `arn:aws:sts::${account}:assumed-role/MarECRPublicPublisher/mar-release-${env.GITHUB_RUN_ID}`,
      "Publication requires the exact tagged publisher role session",
    );
  else
    need(
      matches(
        new RegExp(
          `^arn:aws:sts::${account}:assumed-role/AWSReservedSSO_[A-Za-z0-9_]+/[^/]+$`,
        ),
        identity.Arn ?? "",
      ),
      "Qualification requires the existing vendor SSO session, not the tagged publisher role",
    );
  const destination = validateArtifactDestination(
    aws(["cloudformation", "describe-stacks", "--stack-name", stackName], {
      profile,
    }),
  );
  return { identity, destination };
}
function validateRelease(files) {
  const manifest = json(files["manifest.json"]),
    release = json(files["release.json"]),
    side = json(files["compatibility.json"]);
  need(
    exact(manifest, [
      "version",
      "release_id",
      "installer_interface",
      "artifacts",
    ]) &&
      manifest.installer_interface === 5 &&
      matches(hashPattern, manifest.release_id ?? "") &&
      matches(versionPattern, manifest.version ?? "") &&
      manifest.version === release.version &&
      exact(manifest.artifacts, ["release", "worker"]),
    "Original packager manifest identity invalid",
  );
  for (const [kind, name] of [
    ["release", "release.json"],
    ["worker", "worker"],
  ])
    need(
      exact(manifest.artifacts[kind], ["file", "sha256", "bytes"]) &&
        manifest.artifacts[kind].file === name &&
        pin(manifest.artifacts[kind], files[name]),
      "Original packager manifest byte pin differs",
    );
  need(
    release.native_worker_sha256 === sha256(files.worker) &&
      release.native_tools?.schema === 1 &&
      exact(release.native_tools.providers, [
        "antigravity",
        "claude",
        "codex",
        "grok",
        "muse",
      ]) &&
      matches(/^sha256:[a-f0-9]{64}$/, release.native_recipe ?? "") &&
      exact(release.prepared_images, [
        "antigravity",
        "claude",
        "codex",
        "grok",
        "muse",
      ]) &&
      Object.values(release.prepared_images).every((v) =>
        matches(/^sha256:[a-f0-9]{64}$/, v),
      ),
    "Original native preparation pins invalid",
  );
  need(
    side.protocol === protocol &&
      side.bundle_id === manifest.release_id &&
      side.release_sha256 === sha256(files["release.json"]) &&
      side.worker_sha256 === sha256(files.worker) &&
      matches(/^sha256:[a-f0-9]{64}$/, side.controller_digest ?? "") &&
      release.images?.management?.endsWith("@" + side.controller_digest),
    "Original sidecar pins differ",
  );
  need(
    files["checksums.txt"].toString("utf8") ===
      `${sha256(files["release.json"])}  release.json\n`,
    "Original release checksum differs",
  );
  return { manifest, release, side };
}
// Runs OFFLINE in the package job after the Go packager. Preserve original bytes
// plus a cohort binding the entire allowlist to this source/run. This is not a
// second Bundle.ID implementation.
export function prepareArtifactPackage({
  browser,
  checksums,
  notices,
  out,
  env = process.env,
}) {
  const source = releaseContext(env),
    files = {};
  for (const [name, limit] of Object.entries(releaseFiles))
    files[name] = regular(
      name.startsWith("third-party/")
        ? path.join(notices, path.basename(name))
        : name === "checksums.txt"
          ? checksums
          : path.join(browser, name),
      limit,
    );
  const { manifest } = validateRelease(files);
  need(
    manifest.version === source.version,
    "Package version differs from tagged source",
  );
  const cohort = {
    schema: "mar-public-release-cohort/1",
    ...source,
    bundle_id: manifest.release_id,
    files: Object.fromEntries(
      Object.entries(files).map(([n, raw]) => [
        n,
        { sha256: sha256(raw), bytes: raw.length },
      ]),
    ),
  };
  fs.mkdirSync(out, { mode: 0o700 });
  for (const [name, raw] of Object.entries(files)) {
    const file = path.join(out, name);
    fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
    fs.writeFileSync(file, raw, { flag: "wx", mode: 0o600 });
  }
  fs.writeFileSync(path.join(out, "cohort.json"), encode(cohort), {
    flag: "wx",
    mode: 0o600,
  });
  return cohort;
}
function loadPackage(directory, env, mode) {
  const files = Object.fromEntries(
    Object.entries(releaseFiles).map(([name, limit]) => [
      name,
      regular(path.join(directory, name), limit),
    ]),
  );
  const { manifest, release, side } = validateRelease(files),
    cohortRaw = regular(path.join(directory, "cohort.json"), 2 << 20),
    cohort = json(cohortRaw);
  need(
    exact(cohort, [
      "schema",
      "repository",
      "version",
      "revision",
      "run_id",
      "run_attempt",
      "bundle_id",
      "files",
    ]) &&
      cohort.schema === "mar-public-release-cohort/1" &&
      cohort.repository === repository &&
      matches(/^[a-f0-9]{40}$/, cohort.revision ?? "") &&
      matches(/^\d+$/, cohort.run_id ?? "") &&
      matches(/^\d+$/, cohort.run_attempt ?? "") &&
      cohort.version === manifest.version &&
      cohort.bundle_id === manifest.release_id &&
      exact(cohort.files, Object.keys(releaseFiles)),
    "Original package cohort invalid",
  );
  for (const [name, raw] of Object.entries(files))
    need(
      exact(cohort.files[name], ["sha256", "bytes"]) &&
        pin(cohort.files[name], raw),
      "Original package cohort file pin differs",
    );
  if (mode === "release") {
    const c = releaseContext(env);
    for (const k of ["repository", "version", "revision", "run_id"])
      need(
        cohort[k] === c[k],
        "Original package source differs from tagged workflow",
      );
  }
  return {
    files,
    manifest,
    release,
    side,
    cohort,
    cohortRaw,
  };
}
const schemaToken = (v) => matches(hashPattern, v);
const timestamp = (v) =>
  typeof v === "string" &&
  matches(/^[0-9TZ:.+\-]{20,40}$/, v) &&
  /(?:Z|[+\-]\d\d:\d\d)$/.test(v) &&
  Number.isFinite(Date.parse(v));
function boundRef(v, limit) {
  need(
    exact(v, ["url", "sha256", "bytes"]) &&
      matches(hashPattern, v.sha256 ?? "") &&
      Number.isSafeInteger(v.bytes) &&
      v.bytes > 0 &&
      v.bytes <= limit,
    "Public evidence byte reference invalid",
  );
  let u;
  try {
    u = new URL(v.url);
  } catch {
    throw new Error("Public evidence URL invalid");
  }
  need(
    u.href === v.url &&
      u.protocol === "https:" &&
      matches(/^[a-z0-9]+\.cloudfront\.net$/, u.hostname) &&
      !u.port &&
      !u.username &&
      !u.password &&
      !u.search &&
      !u.hash &&
      matches(
        /^\/qualification\/[a-f0-9]{64}\/[a-f0-9]{64}\/(?:(?:aurora|dynamodb|efs|s3|configuration)-(?:summary|evidence)|compatibility)\.json$/,
        u.pathname,
      ) &&
      u.pathname.split("/")[3] === v.sha256,
    "Public evidence URL must name exact content-addressed CDN bytes",
  );
  return u.hostname;
}
const restoreRef = (r) => ({
  url: r.evidence_url,
  sha256: r.evidence_sha256,
  bytes: r.evidence_bytes,
});
function validateProjection(value, classification, pkg) {
  const common = [
    "protocol",
    "component",
    "bundle_id",
    "release_sha256",
    "worker_sha256",
    "source_schema",
  ];
  need(
    value?.protocol === protocol &&
      value.bundle_id === pkg.manifest.release_id &&
      value.release_sha256 === sha256(pkg.files["release.json"]) &&
      value.worker_sha256 === sha256(pkg.files.worker) &&
      schemaToken(value.source_schema) &&
      value.source_schema === pkg.side.target_schema,
    "Public projection differs from original target/source schema",
  );
  if (classification === "public-qualification-summary") {
    need(
      exact(value, [
        ...common,
        "schema",
        "classification",
        "source_bundle_id",
        "completed",
        "counts",
        "checks",
        "private_evidence_commitments",
      ]) &&
        value.schema === "mar-qualification-public-summary/1" &&
        value.classification === classification &&
        matches(hashPattern, value.source_bundle_id ?? "") &&
        components.includes(value.component) &&
        timestamp(value.completed),
      "Unknown public summary fields",
    );
    const counts = [
      "native_resources",
      "private_artifacts",
      "source_records",
      "restored_records",
      "ssm_versions",
      "secret_versions",
    ];
    need(
      value.counts &&
        typeof value.counts === "object" &&
        !Array.isArray(value.counts) &&
        Object.entries(value.counts).every(
          ([k, v]) =>
            counts.includes(k) && Number.isInteger(v) && v >= 0 && v <= 1e9,
        ),
      "Public aggregate counts invalid",
    );
    const checks = [
      "native_identity_and_completion",
      "independent_encrypted_copy",
      "actual_content_reconciled",
      "canonical_canaries_reconciled",
      "exact_release_worker_source_schema",
    ];
    need(
      exact(value.checks, checks) &&
        Object.values(value.checks).every((v) => v === true),
      "Public summary checks incomplete",
    );
    need(
      Array.isArray(value.private_evidence_commitments) &&
        value.private_evidence_commitments.length > 0 &&
        value.private_evidence_commitments.every(
          (c) =>
            exact(c, ["sha256", "bytes"]) &&
            matches(hashPattern, c.sha256 ?? "") &&
            Number.isSafeInteger(c.bytes) &&
            c.bytes > 0,
        ) &&
        new Set(value.private_evidence_commitments.map((c) => c.sha256))
          .size === value.private_evidence_commitments.length,
      "Only entire private-evidence commitments may be public",
    );
    return `${value.component}-summary.json`;
  }
  if (classification === "public-evidence-manifest") {
    need(
      exact(value, [
        ...common,
        "real_aws",
        "all_versions",
        "failed_objects",
        "fixture_reads",
        "completed",
        "artifacts",
      ]) &&
        components.includes(value.component) &&
        value.real_aws === true &&
        value.all_versions === (value.component === "s3") &&
        value.failed_objects === 0 &&
        value.fixture_reads === true &&
        timestamp(value.completed) &&
        Array.isArray(value.artifacts) &&
        value.artifacts.length === 1,
      "Public evidence manifest fields invalid",
    );
    boundRef(value.artifacts[0], 8 << 20);
    need(
      new URL(value.artifacts[0].url).pathname.endsWith(
        `/${value.component}-summary.json`,
      ),
      "Evidence must reference its component summary",
    );
    return `${value.component}-evidence.json`;
  }
  need(
    classification === "public-compatibility" &&
      exact(value, [
        "protocol",
        "bundle_id",
        "release_sha256",
        "worker_sha256",
        "controller_digest",
        "sources",
        "source_schema",
        "target_schema",
        "additive_only",
        "restore",
        "withdrawn",
        "notes",
      ]) &&
      value.controller_digest === pkg.side.controller_digest &&
      Array.isArray(value.sources) &&
      value.sources.length === 1 &&
      matches(hashPattern, value.sources[0] ?? "") &&
      value.source_schema === value.target_schema &&
      value.additive_only === true &&
      value.withdrawn === false &&
      typeof value.notes === "string" &&
      value.notes.length <= 65536 &&
      !/(?:arn:|https?:|secret|token|password|\b\d{12}\b)/i.test(value.notes),
    "Public compatibility fields invalid",
  );
  need(
    Array.isArray(value.restore) &&
      value.restore.length === 5 &&
      new Set(value.restore.map((r) => r.component)).size === 5,
    "Public compatibility requires all five components",
  );
  for (const r of value.restore) {
    need(
      exact(r, [
        "component",
        "protocol",
        "schema",
        "evidence_sha256",
        "evidence_bytes",
        "evidence_url",
        "qualified_at",
        "real_aws",
        "all_versions",
        "failed_objects",
        "fixture_reads",
      ]) &&
        components.includes(r.component) &&
        r.protocol === protocol &&
        r.schema === value.source_schema &&
        timestamp(r.qualified_at) &&
        r.real_aws === true &&
        r.all_versions === (r.component === "s3") &&
        r.failed_objects === 0 &&
        r.fixture_reads === true,
      "Public restore qualification invalid",
    );
    boundRef(restoreRef(r), 4 << 20);
    need(
      new URL(r.evidence_url).pathname.endsWith(
        `/${r.component}-evidence.json`,
      ),
      "Restore must reference its component evidence",
    );
  }
  return "compatibility.json";
}
function qualificationFiles(root, manifestFile, pkg) {
  const doc = json(regular(manifestFile, 2 << 20, true));
  need(
    exact(doc, ["schema", "artifacts"]) &&
      doc.schema === "mar-qualification-publication/1" &&
      Array.isArray(doc.artifacts) &&
      doc.artifacts.length > 0 &&
      doc.artifacts.length <= 11,
    "Expected classified explicit publication manifest",
  );
  const result = [],
    seen = new Set();
  for (const e of doc.artifacts) {
    need(
      exact(e, ["classification", "artifact", "sha256", "bytes", "url"]) &&
        e.url === null,
      "Expected unpublished classified artifact entry",
    );
    const limit =
      e.classification === "public-evidence-manifest"
        ? 4 << 20
        : e.classification === "public-compatibility"
          ? 2 << 20
          : 8 << 20;
    const raw = regular(safeLocal(root, e.artifact), limit, true);
    need(pin(e, raw), "Classified artifact bytes changed");
    const value = json(raw),
      name = validateProjection(value, e.classification, pkg);
    need(!seen.has(e.sha256), "Duplicate classified artifact");
    seen.add(e.sha256);
    result.push({ name, raw, classification: e.classification, value });
  }
  return { doc, result };
}
function destinationRef(ref, destination, pkg, limit) {
  boundRef(ref, limit);
  const u = new URL(ref.url);
  need(
    u.hostname === destination.domain &&
      u.pathname.startsWith(`/qualification/${pkg.manifest.release_id}/`),
    "Evidence ref differs from actual publisher destination",
  );
}
async function verifyCompatibilitySources(side, pkg, destination, read) {
  const fetch = async (ref, classification, limit) => {
    destinationRef(ref, destination, pkg, limit);
    const raw = await read(ref.url, ref, { captureLimit: limit });
    need(
      Buffer.isBuffer(raw) && pin(ref, raw),
      "Public evidence capture differs from pinned bytes",
    );
    const value = json(raw);
    validateProjection(value, classification, pkg);
    return value;
  };
  for (const r of side.restore) {
    const evidence = await fetch(
      restoreRef(r),
      "public-evidence-manifest",
      4 << 20,
    );
    need(
      evidence.component === r.component &&
        evidence.completed === r.qualified_at,
      "Public evidence differs from restore qualification",
    );
    const summary = await fetch(
      evidence.artifacts[0],
      "public-qualification-summary",
      8 << 20,
    );
    need(
      summary.component === r.component &&
        summary.completed === evidence.completed &&
        summary.source_bundle_id === side.sources[0],
      "Public summary differs from qualified synthetic source/component",
    );
  }
}
// Native https ignores proxy environment, sends no credentials, never follows
// redirects and hashes raw bytes. An absolute total deadline covers slow bodies.
export function readPublic(
  url,
  expected,
  { get = https.get, captureLimit = 0 } = {},
) {
  // JSON capture is opt-in and bounded; large worker readbacks remain streaming.
  need(
    !captureLimit ||
      (Number.isSafeInteger(expected.bytes) &&
        expected.bytes > 0 &&
        expected.bytes <= captureLimit &&
        captureLimit <= 8 << 20),
    "Public JSON capture exceeds byte bound",
  );
  return new Promise((resolve, reject) => {
    const req = get(
      url,
      { headers: { "Accept-Encoding": "identity" }, agent: false },
      (res) => {
        if (
          res.statusCode !== 200 ||
          res.headers["content-encoding"] !== undefined ||
          res.headers["content-length"] !== String(expected.bytes)
        ) {
          res.destroy();
          reject(
            new Error(
              "Public readback requires HTTP 200, identity bytes and exact Content-Length",
            ),
          );
          return;
        }
        const hash = createHash("sha256"),
          chunks = [];
        let bytes = 0;
        res.on("data", (chunk) => {
          bytes += chunk.length;
          if (bytes > expected.bytes)
            res.destroy(new Error("Public readback exceeded byte bound"));
          else {
            hash.update(chunk);
            if (captureLimit) chunks.push(chunk);
          }
        });
        res.on("error", reject);
        res.on("end", () => {
          try {
            need(
              bytes === expected.bytes &&
                hash.digest("hex") === expected.sha256,
              "Public raw hash or length differs",
            );
            resolve(captureLimit ? Buffer.concat(chunks, bytes) : undefined);
          } catch (e) {
            reject(e);
          }
        });
      },
    );
    const timer = setTimeout(
      () => req.destroy(new Error("Public readback exceeded total deadline")),
      30000,
    );
    req.on("error", reject);
    req.on("close", () => clearTimeout(timer));
  });
}
const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function publishOne(item, destination, context) {
  const { aws, profile, work, receipt, save, read, sleep } = context;
  const sha = sha256(item.raw),
    bytes = item.raw.length,
    base64 = Buffer.from(sha, "hex").toString("base64");
  const local = path.join(work, `${receipt.objects.length}-${sha}.upload`);
  fs.writeFileSync(local, item.raw, { flag: "wx", mode: 0o600 });
  const row = {
    key: item.key,
    sha256: sha,
    bytes,
    attempts: [],
    status: "pending",
  };
  receipt.objects.push(row);
  save();
  const common = [
    "--bucket",
    destination.bucket,
    "--key",
    item.key,
    "--expected-bucket-owner",
    account,
  ];
  let put;
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      put = aws(
        [
          "s3api",
          "put-object",
          ...common,
          "--body",
          local,
          "--if-none-match",
          "*",
          "--server-side-encryption",
          "AES256",
          "--checksum-algorithm",
          "SHA256",
          "--checksum-sha256",
          base64,
          "--cache-control",
          "public, max-age=31536000, immutable",
          "--content-type",
          item.name.endsWith(".json")
            ? "application/json"
            : "application/octet-stream",
        ],
        { profile },
      );
      row.attempts.push("put-accepted");
      save();
      break;
    } catch (error) {
      const code = error.awsCode;
      row.attempts.push(code ?? (error.ambiguous ? "transport" : "error"));
      save();
      if (code === "PreconditionFailed" || code === "412") break;
      if (
        (code === "ConditionalRequestConflict" ||
          code === "409" ||
          error.ambiguous) &&
        attempt < 2
      ) {
        await sleep(1000 * (attempt + 1));
        continue;
      }
      if (
        error.ambiguous ||
        code === "ConditionalRequestConflict" ||
        code === "409"
      )
        break; // reconciliation must still prove bytes
      throw error;
    }
  }
  if (put)
    need(
      put.ChecksumType !== "COMPOSITE" &&
        put.ChecksumSHA256 === base64 &&
        typeof put.VersionId === "string" &&
        put.VersionId.length > 0 &&
        put.ServerSideEncryption === "AES256",
      "PUT response lacks full checksum/version/encryption proof",
    );
  // Each attempt owns a fresh output path: a failed CLI may have written bytes,
  // but no later successful response may accidentally validate those stale bytes.
  for (let attempt = 0; attempt < 3; attempt++) {
    const output = `${local}.readback-${attempt}`;
    let got;
    try {
      // Range bounds disk use even for a hostile, larger existing object.
      got = aws(
        [
          "s3api",
          "get-object",
          ...common,
          "--range",
          `bytes=0-${bytes}`,
          "--checksum-mode",
          "ENABLED",
          output,
        ],
        { profile },
      );
    } catch (error) {
      row.read_attempts ??= [];
      row.read_attempts.push(
        error.awsCode ?? (error.ambiguous ? "transport" : "error"),
      );
      save();
      if (!error.ambiguous || attempt === 2) throw error;
      await sleep(1000 * (attempt + 1));
      continue;
    }
    // Integrity/permission failures are permanent; only ambiguous transport
    // failures above retry. Raw bytes, encryption and actual version are mandatory.
    const raw = regular(output, bytes);
    need(
      pin({ sha256: sha, bytes }, raw) &&
        got.ContentLength === bytes &&
        got.ServerSideEncryption === "AES256" &&
        typeof got.VersionId === "string" &&
        got.VersionId.length > 0 &&
        got.ChecksumType !== "COMPOSITE" &&
        (!got.ChecksumSHA256 || got.ChecksumSHA256 === base64) &&
        (!got.ContentRange ||
          got.ContentRange === `bytes 0-${bytes - 1}/${bytes}`),
      "Authoritative S3 object differs from original bytes",
    );
    row.version_id = got.VersionId;
    break;
  }
  row.status = "s3-verified";
  save();
  const ref = {
    url: `https://${destination.domain}/${item.key}`,
    sha256: sha,
    bytes,
  };
  for (let attempt = 0; attempt < 4; attempt++) {
    try {
      await read(ref.url, ref);
      break;
    } catch (error) {
      row.public_attempts = attempt + 1;
      save();
      if (attempt === 3) throw error;
      await sleep(1000 * (attempt + 1));
    }
  }
  row.status = "public-verified";
  receipt.files[sha] = ref;
  save();
  return ref;
}
export async function publishArtifacts(
  options,
  { aws = awsCLI, read = readPublic, sleep = pause } = {},
) {
  const {
    mode,
    package: directory,
    manifest,
    root,
    profile,
    receipts,
    env = process.env,
  } = options;
  need(
    mode === "release" || mode === "qualification",
    "Unknown publication mode",
  );
  need(
    typeof receipts === "string" && receipts.length > 0,
    "Private receipt directory is mandatory",
  );
  fs.mkdirSync(receipts, { recursive: true, mode: 0o700 });
  const attempt = fs.mkdtempSync(path.join(receipts, "attempt-"));
  fs.chmodSync(attempt, 0o700);
  const receipt = {
    schema: "mar-publication-receipt/1",
    mode,
    status: "failed",
    invocation:
      mode === "release"
        ? {
            ref: env.GITHUB_REF,
            revision: env.GITHUB_SHA,
            run_id: env.GITHUB_RUN_ID,
            run_attempt: env.GITHUB_RUN_ATTEMPT,
          }
        : { profile },
    artifact_hosts: [],
    files: {},
    published: {},
    objects: [],
  };
  const save = () => {
    privateWrite(path.join(attempt, "receipt.json"), receipt);
    privateWrite(path.join(attempt, "publications.json"), receipt.files);
    privateWrite(path.join(attempt, "release-refs.json"), {
      artifact_hosts: receipt.artifact_hosts,
      published: receipt.published,
    });
  };
  save();
  try {
    // All local byte/schema/source checks precede STS/DescribeStacks; all
    // identity/output checks precede any object call.
    if (mode === "release") {
      releaseContext(env);
      need(
        !manifest && !root && !profile,
        "Release does not accept qualification inputs",
      );
    } else
      need(
        profile === "multi-agent-reviewer-prod-sso" && manifest && root,
        "Qualification requires explicit vendor profile/root/classified manifest",
      );
    const pkg = loadPackage(directory, env, mode);
    const qualification =
      mode === "qualification" ? qualificationFiles(root, manifest, pkg) : null;
    const { identity, destination } = artifactPreflight(
      mode,
      env,
      profile,
      aws,
    );
    receipt.identity = identity;
    receipt.destination = destination;
    receipt.source = pkg.cohort;
    receipt.artifact_hosts = [destination.domain];
    save();
    const work = path.join(attempt, "bytes");
    fs.mkdirSync(work, { mode: 0o700 });
    const context = { aws, profile, work, receipt, save, read, sleep };
    let items;
    if (mode === "release")
      items = [
        {
          name: "cohort.json",
          raw: pkg.cohortRaw,
          key: `releases/${pkg.manifest.version}/cohort.json`,
        },
        ...Object.entries(pkg.files).map(([name, raw]) => ({
          name,
          raw,
          key: `releases/${pkg.manifest.version}/${pkg.manifest.release_id}/${sha256(raw)}/${name}`,
        })),
      ];
    else {
      // Existing evidence refs must point to this actual output domain/target,
      // never an arbitrary external host or another bundle's qualification.
      for (const { value } of qualification.result) {
        const refs = value.artifacts ?? value.restore?.map(restoreRef) ?? [];
        for (const ref of refs) {
          destinationRef(
            ref,
            destination,
            pkg,
            value.artifacts ? 8 << 20 : 4 << 20,
          );
        }
      }
      // All five published evidence/summary chains must bind the one synthetic
      // source before any qualified sidecar (or other input in this batch) is put.
      for (const { value, classification } of qualification.result)
        if (classification === "public-compatibility")
          await verifyCompatibilitySources(value, pkg, destination, read);
      items = qualification.result.map(({ name, raw }) => ({
        name,
        raw,
        key: `qualification/${pkg.manifest.release_id}/${sha256(raw)}/${name}`,
      }));
    }
    for (const item of items) {
      const ref = await publishOne(item, destination, context);
      if (item.name === "release.json") receipt.published.release = ref;
      if (item.name === "worker") receipt.published.worker = ref;
      save();
    }
    receipt.status = "complete";
    save();
    if (qualification)
      privateWrite(path.join(attempt, "classified-publications.json"), {
        ...qualification.doc,
        artifacts: qualification.doc.artifacts.map((e) => ({
          ...e,
          url: receipt.files[e.sha256].url,
        })),
      });
    return { directory: attempt, receipt };
  } catch (error) {
    receipt.error = error.message;
    save();
    throw Object.assign(error, { receiptDirectory: attempt });
  }
}
async function main() {
  const { values } = parseArgs({
    options: {
      prepare: { type: "boolean" },
      mode: { type: "string" },
      package: { type: "string" },
      browser: { type: "string" },
      checksums: { type: "string" },
      notices: { type: "string" },
      out: { type: "string" },
      manifest: { type: "string" },
      root: { type: "string" },
      profile: { type: "string" },
      receipts: { type: "string" },
    },
  });
  if (values.prepare) {
    need(
      !values.mode &&
        !values.package &&
        !values.manifest &&
        !values.root &&
        !values.profile &&
        !values.receipts &&
        values.browser &&
        values.checksums &&
        values.notices &&
        values.out,
      "Use --prepare --browser --checksums --notices --out",
    );
    prepareArtifactPackage(values);
  } else {
    need(
      !values.browser &&
        !values.checksums &&
        !values.notices &&
        !values.out &&
        values.package,
      "Use --mode release|qualification --package --receipts (qualification: --profile --root --manifest)",
    );
    await publishArtifacts(values);
  }
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href)
  main().catch((error) => {
    console.error(`Public artifact publication refused: ${error.message}`);
    process.exitCode = 1;
  });
