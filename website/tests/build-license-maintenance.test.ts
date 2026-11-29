import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  rmSync,
  statSync,
  symlinkSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";

const repoRoot = fileURLToPath(new URL("../../", import.meta.url));
const script = fileURLToPath(
  new URL("../scripts/build-license-maintenance.mjs", import.meta.url),
);

const tempDirs: string[] = [];
after(() => {
  for (const dir of tempDirs) {
    rmSync(dir, { recursive: true, force: true });
  }
});

function makeProbeDir(): string {
  const dir = mkdtempSync(join(tmpdir(), "build-license-maintenance-test-"));
  tempDirs.push(dir);
  return dir;
}

function runScript(args: string[], env?: Record<string, string>) {
  return spawnSync(process.execPath, [script, ...args], {
    cwd: repoRoot,
    encoding: "utf8",
    env: env ? { ...process.env, ...env } : process.env,
    timeout: 15000,
  });
}

test("build-license-maintenance zero-arg mode cleans up its temp directory", () => {
  const isolatedTmp = makeProbeDir();
  const result = runScript([], { TMPDIR: isolatedTmp });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(readdirSync(isolatedTmp), []);
});

test("build-license-maintenance writes index.cjs to an external directory via symlinked external parent and nonexistent children", () => {
  const probe = makeProbeDir();
  const realTarget = join(probe, "real-parent");
  const symlinkedParent = join(probe, "linked-parent");
  mkdirSync(realTarget);
  symlinkSync(realTarget, symlinkedParent);

  const outputArg = join(symlinkedParent, "nested", "out");
  const result = runScript([outputArg]);
  assert.equal(result.status, 0, result.stderr);

  const bundlePath = join(realTarget, "nested", "out", "index.cjs");
  assert.equal(existsSync(bundlePath), true);
  assert.ok(statSync(bundlePath).size > 0);
});

test("build-license-maintenance rejects repo-local paths without creating files", () => {
  for (const arg of ["", ".", "website/out", ".agent-layer/tmp/out"]) {
    const result = runScript([arg]);
    assert.notEqual(result.status, 0, `expected failure for ${arg}`);
    assert.match(
      result.stderr,
      /Specify a packaging output directory outside the repository/,
    );
  }
  assert.equal(existsSync(join(repoRoot, "website/out")), false);
  assert.equal(existsSync(join(repoRoot, "index.cjs")), false);
});

test("build-license-maintenance rejects direct symlink into repository", () => {
  const probe = makeProbeDir();
  const directLink = join(probe, "direct-to-website");
  symlinkSync(join(repoRoot, "website"), directLink);

  const result = runScript([directLink]);
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr,
    /Specify a packaging output directory outside the repository/,
  );
  assert.equal(existsSync(join(repoRoot, "website", "index.cjs")), false);
});

test("build-license-maintenance rejects symlink to repository root with nonexistent child directory", () => {
  const probe = makeProbeDir();
  const rootLink = join(probe, "repo-root-link");
  symlinkSync(repoRoot, rootLink);

  const nonexistentChild = `.probe-nonexistent-${process.pid}`;
  const result = runScript([join(rootLink, nonexistentChild, "nested")]);
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr,
    /Specify a packaging output directory outside the repository/,
  );
  assert.equal(existsSync(join(repoRoot, nonexistentChild)), false);
});

test("build-license-maintenance rejects dangling symlinks and symlink loops without creating repo artifacts", () => {
  const probe = makeProbeDir();
  const danglingTarget = `.probe-dangling-${process.pid}`;
  const danglingLink = join(probe, "dangling-to-repo");
  symlinkSync(join(repoRoot, danglingTarget), danglingLink);

  for (const candidate of [danglingLink, join(danglingLink, "child")]) {
    const result = runScript([candidate]);
    assert.notEqual(result.status, 0);
    assert.match(
      result.stderr,
      /Specify a packaging output directory outside the repository/,
    );
    assert.equal(existsSync(join(repoRoot, danglingTarget)), false);
  }

  const loopA = join(probe, "loop-a");
  const loopB = join(probe, "loop-b");
  symlinkSync(loopB, loopA);
  symlinkSync(loopA, loopB);
  const loopResult = runScript([loopA]);
  assert.notEqual(loopResult.status, 0);
  assert.match(
    loopResult.stderr,
    /Specify a packaging output directory outside the repository/,
  );
});
