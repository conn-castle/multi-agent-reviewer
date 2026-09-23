#!/usr/bin/env node
// Release package privacy gate. before_push proves no release package exists
// publicly before images are pushed; after_push proves each pushed package is
// private. Every result is one JSON line on stderr: msg is a stable event
// name, reason separates the problem, and GitHub Actions identifiers
// correlate the line with its run. gh output is parsed, never echoed.
import { spawnSync } from "node:child_process";
import { pathToFileURL } from "node:url";
import { parseArgs } from "node:util";
import { targets as releaseTargets } from "./package-release.mjs";

const stages = ["before_push", "after_push"];
const usage = "Usage: node scripts/package-release-privacy.mjs before_push|after_push [--target <release target>]";

function runGh(args) {
  return spawnSync("gh", args, { encoding: "utf8" });
}

// The HTTP status gh reports in the API error body it prints on stdout.
function httpStatus(stdout) {
  let body;
  try { body = JSON.parse(stdout); } catch { return undefined; }
  const status = String(body?.status ?? "");
  return /^\d{3}$/.test(status) ? Number(status) : undefined;
}

// Returns true when every target passed. /orgs/ lookups return 404 for a
// user namespace, which would read as absent, so only organizations qualify.
export function checkPackages({ stage, owner, repo, ownerType, targets = releaseTargets, gh = runGh, log }) {
  if (ownerType !== "Organization") {
    log("ERROR", { stage, owner, reason: "owner_not_organization", detail: "Release packages must be owned by an organization" });
    return false;
  }
  for (const target of targets) {
    const result = gh(["api", `/orgs/${owner}/packages/container/${encodeURIComponent(`${repo}/${target}`)}`]);
    if (result.error || result.status === null) {
      log("ERROR", { stage, target, reason: "package_lookup_failed", gh_error: result.error?.code ?? result.signal ?? "unknown",
        detail: "gh could not be run" });
      return false;
    }
    if (result.status !== 0) {
      const status = httpStatus(result.stdout);
      // Before the first push a package that does not exist yet is expected.
      if (stage === "before_push" && status === 404) continue;
      log("ERROR", { stage, target, reason: "package_lookup_failed", gh_exit: result.status, http_status: status,
        detail: "Package visibility could not be read" });
      return false;
    }
    let visibility;
    try { visibility = JSON.parse(result.stdout)?.visibility; } catch { visibility = undefined; }
    if (visibility !== "private") {
      log("ERROR", { stage, target, reason: "package_public",
        visibility: /^[a-z]+$/.test(visibility ?? "") ? visibility : "unknown",
        detail: "Release packages must be private" });
      return false;
    }
  }
  log("INFO", { stage, reason: "private", checked: targets.length });
  return true;
}

export function main({ args = process.argv.slice(2), env = process.env, gh = runGh, write = line => process.stderr.write(line + "\n") } = {}) {
  const context = { run_id: env.GITHUB_RUN_ID, run_attempt: env.GITHUB_RUN_ATTEMPT, ref: env.GITHUB_REF, sha: env.GITHUB_SHA };
  const log = (level, fields) => write(JSON.stringify({ level, msg: "release_package_privacy", ...context, ...fields }));
  let values;
  let positionals;
  try {
    ({ values, positionals } = parseArgs({ args, allowPositionals: true, options: { target: { type: "string" } } }));
  } catch {
    positionals = [];
  }
  const [stage] = positionals;
  const [owner, repo, ...rest] = (env.IMAGE_NAMESPACE ?? "").split("/");
  if (positionals.length !== 1 || !stages.includes(stage) || (values?.target !== undefined && !releaseTargets.includes(values.target))) {
    log("ERROR", { reason: "usage", detail: usage });
    return 1;
  }
  if (!owner || !repo || rest.length) {
    log("ERROR", { stage, reason: "usage", detail: "IMAGE_NAMESPACE must be <owner>/<repository>" });
    return 1;
  }
  const targets = values.target ? [values.target] : releaseTargets;
  return checkPackages({ stage, owner, repo, ownerType: env.OWNER_TYPE, targets, gh, log }) ? 0 : 1;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) process.exitCode = main();
