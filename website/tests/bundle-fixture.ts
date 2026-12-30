import { mkdtempSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { build, type ImportKind } from "esbuild";

const require = createRequire(import.meta.url);
const root = fileURLToPath(new URL("..", import.meta.url));

export async function bundleModule(
  entry: string | { contents: string },
  fixtures: [RegExp | null, string | ((kind: ImportKind) => string)][] = [],
) {
  const directory = mkdtempSync(join(tmpdir(), "website-test-"));
  const outfile = join(directory, "bundle.mjs");
  try {
    await build({
      ...(typeof entry === "string"
        ? { entryPoints: [join(root, entry)] }
        : { stdin: { ...entry, resolveDir: root } }),
      outfile,
      bundle: true,
      platform: "node",
      format: "esm",
      jsx: "automatic",
      plugins: [
        {
          name: "website-fixtures",
          setup(builder) {
            for (const [filter, source] of fixtures) {
              if (!filter) continue;
              builder.onResolve({ filter }, ({ kind }) => {
                const contents =
                  typeof source === "string" ? source : source(kind);
                return {
                  path:
                    filter.source + (typeof source === "string" ? "" : kind),
                  namespace: "fixture",
                  pluginData: contents,
                };
              });
            }
            builder.onLoad(
              { filter: /.*/, namespace: "fixture" },
              ({ pluginData }) => ({
                contents: pluginData,
                resolveDir: root,
              }),
            );
            builder.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
              path: require.resolve(path),
              external: true,
            }));
          },
        },
      ],
    });
    return await import(pathToFileURL(outfile).href);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}
