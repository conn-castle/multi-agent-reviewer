import { build } from "esbuild";
import { mkdirSync } from "node:fs";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
const output = process.argv[2];
if (!output)
  throw new Error(
    "Specify a packaging output directory under .agent-layer/tmp.",
  );
const scratch = fileURLToPath(
  new URL("../../.agent-layer/tmp/", import.meta.url),
);
if (!resolve(output).startsWith(scratch))
  throw new Error("Packaging output must stay in repository scratch.");
mkdirSync(output, { recursive: true });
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
