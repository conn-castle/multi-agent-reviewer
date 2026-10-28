import { build } from "esbuild";
import { readFile, writeFile, mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
const root = fileURLToPath(new URL("../../", import.meta.url));
const output = root + "internal/management/assets/";
const result = await build({
  entryPoints: [root + "website/components/dashboard/app.tsx"],
  bundle: true,
  write: false,
  jsx: "automatic",
  target: "es2023",
  minify: true,
  define: { "process.env.NODE_ENV": '"production"' },
});
const js = result.outputFiles[0].contents;
const css = Buffer.concat([
  await readFile(root + "website/components/dashboard/dashboard.css"),
  Buffer.from("\n"),
  await readFile(root + "website/components/dashboard/walkthrough.css"),
]);
if (process.argv.includes("--check")) {
  for (const [name, expected] of [
    ["dashboard.js", js],
    ["dashboard.css", css],
  ]) {
    let actual;
    try {
      actual = await readFile(output + name);
    } catch {
      throw new Error(
        `${name} is missing; run node website/scripts/build-dashboard.mjs`,
      );
    }
    if (!actual.equals(Buffer.from(expected)))
      throw new Error(
        `${name} is stale; run node website/scripts/build-dashboard.mjs`,
      );
  }
} else {
  await mkdir(output, { recursive: true });
  await writeFile(output + "dashboard.js", js);
  await writeFile(output + "dashboard.css", css);
}
