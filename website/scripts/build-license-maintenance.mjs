import { build } from "esbuild";
import {
  lstatSync,
  mkdirSync,
  mkdtempSync,
  realpathSync,
  rmSync,
} from "node:fs";
import { tmpdir } from "node:os";
import {
  basename,
  dirname,
  isAbsolute,
  join,
  relative,
  resolve,
  sep,
} from "node:path";
import { fileURLToPath } from "node:url";

const outsideRepoMessage =
  "Specify a packaging output directory outside the repository (e.g. under os.tmpdir()).";

function canonicalizeOutputPath(targetPath) {
  const missingSegments = [];
  let current = resolve(targetPath);

  while (true) {
    let exists = false;
    try {
      lstatSync(current);
      exists = true;
    } catch (error) {
      if (error && error.code === "ENOENT") {
        const parent = dirname(current);
        if (parent === current) {
          throw error;
        }
        missingSegments.push(basename(current));
        current = parent;
        continue;
      }
      throw error;
    }

    if (exists) {
      let realAncestor;
      try {
        realAncestor = realpathSync(current);
      } catch (error) {
        if (error && (error.code === "ENOENT" || error.code === "ELOOP")) {
          throw new Error(
            `${outsideRepoMessage} (unresolvable path at ${current})`,
          );
        }
        throw error;
      }
      return resolve(realAncestor, ...missingSegments.reverse());
    }
  }
}

const explicit = process.argv.length > 2;
const arg = process.argv[2];
let output = arg;
let cleanup = false;

if (explicit) {
  if (!arg) {
    throw new Error(outsideRepoMessage);
  }
  const realRepoRoot = realpathSync(
    fileURLToPath(new URL("../../", import.meta.url)),
  );
  const canonicalTarget = canonicalizeOutputPath(arg);
  const rel = relative(realRepoRoot, canonicalTarget);
  const outsideRepo =
    isAbsolute(rel) || rel === ".." || rel.startsWith(".." + sep);
  if (!outsideRepo) {
    throw new Error(outsideRepoMessage);
  }
  output = canonicalTarget;
  mkdirSync(output, { recursive: true });
} else {
  output = mkdtempSync(join(tmpdir(), "mar-license-maintenance-"));
  cleanup = true;
}

try {
  await build({
    entryPoints: [
      fileURLToPath(new URL("license-maintenance.ts", import.meta.url)),
    ],
    bundle: true,
    platform: "node",
    target: "node24",
    format: "cjs",
    outfile: resolve(output, "index.cjs"),
    logLevel: "warning",
  });
} finally {
  if (cleanup) {
    rmSync(output, { recursive: true, force: true });
  }
}
