#!/usr/bin/env node
// Build release binaries from already-published, digest-pinned images.
// This command never uploads artifacts or accesses an AWS account.
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { parseArgs } from "node:util";

const { values } = parseArgs({ options: {
  version: { type: "string" }, images: { type: "string" }, out: { type: "string" },
} });
if (!/^v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/.test(values.version ?? "") || !values.images || !values.out) {
  throw new Error("Usage: node scripts/package-release.mjs --version vX.Y.Z --images images.json --out <new-directory>");
}
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const out = path.resolve(values.out);
const targets = ["trusted", "codex", "claude", "antigravity", "grok", "webhook", "review-status", "management"];
const images = JSON.parse(fs.readFileSync(values.images, "utf8"));
if (Object.keys(images).sort().join() !== [...targets].sort().join() ||
    targets.some(target => !/^ghcr\.io\/[a-z0-9/_.-]+@sha256:[a-f0-9]{64}$/.test(images[target]))) {
  throw new Error(`images.json must contain exactly ${targets.length} digest-pinned GHCR references`);
}
fs.mkdirSync(path.dirname(out), { recursive: true });
fs.mkdirSync(out); // Refuse to overwrite an earlier release build.
const assembly = path.join(out, "assembly");
execFileSync(process.execPath, ["node_modules/aws-cdk/bin/cdk", "synth", "MarAssets", "MultiAgentReviewer", "--output", assembly,
  "--no-version-reporting", "--no-path-metadata", "--no-asset-metadata", "--lookups", "false", "--quiet"], {
  cwd: path.join(root, "infrastructure"), stdio: "inherit",
});
const bundle = {
  version: values.version, images,
  assets_template: JSON.parse(fs.readFileSync(path.join(assembly, "MarAssets.template.json"), "utf8")),
  application_template: JSON.parse(fs.readFileSync(path.join(assembly, "MultiAgentReviewer.template.json"), "utf8")),
};
const source = fs.mkdtempSync(path.join(out, "build-"));
for (const entry of ["go.mod", "go.sum", "internal", "cmd/mar"]) {
  fs.cpSync(path.join(root, entry), path.join(source, entry), { recursive: true });
}
const raw = JSON.stringify(bundle);
fs.writeFileSync(path.join(source, "internal/install/assets/release.json"), raw);
fs.writeFileSync(path.join(out, "release.json"), raw);
const checksums = [];
for (const platform of ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"]) {
  const [GOOS, GOARCH] = platform.split("/");
  const dir = path.join(out, `${GOOS}-${GOARCH}`);
  fs.mkdirSync(dir);
  execFileSync("go", ["build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", path.join(dir, "mar"), "./cmd/mar"], {
    cwd: source, env: { ...process.env, CGO_ENABLED: "0", GOOS, GOARCH }, stdio: "inherit",
  });
  const archive = `mar_${values.version}_${GOOS}_${GOARCH}.tar.gz`;
  execFileSync("tar", ["-czf", path.join(out, archive), "-C", dir, "mar"]);
  checksums.push(`${createHash("sha256").update(fs.readFileSync(path.join(out, archive))).digest("hex")}  ${archive}`);
}
checksums.push(`${createHash("sha256").update(raw).digest("hex")}  release.json`);
fs.writeFileSync(path.join(out, "checksums.txt"), checksums.join("\n") + "\n");
console.log(`Release archives and checksums: ${out}`);
