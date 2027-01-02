import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { test } from "node:test";
import { GET as list } from "../app/api/releases/route.ts";
import { GET as latest } from "../app/api/releases/latest/route.ts";
import {
  catalog,
  catalogEntry,
  catalogStore,
  starterURL,
} from "./catalog-fixture.ts";

const bundleA = "a".repeat(64);
const bundleB = "b".repeat(64);

test("GET /api/releases/latest omits force-dynamic so CDN caching is preserved", () => {
  const source = readFileSync(
    fileURLToPath(
      new URL("../app/api/releases/latest/route.ts", import.meta.url),
    ),
    "utf8",
  );
  assert.doesNotMatch(source, /force-dynamic/);
});

test("release routes read the stored catalog on every request and serve no private field", async (t) => {
  const store = catalogStore(t);
  const a = catalogEntry("v2.0.0", bundleA),
    b = catalogEntry("v1.0.0", bundleB);
  const withdrawn = { withdrawn: true };
  for (const [entries, expected] of [
    [[], null],
    [[a, b], a],
    [[{ ...a, ...withdrawn }, b], b],
    [
      [
        { ...a, ...withdrawn },
        { ...b, ...withdrawn },
      ],
      null,
    ],
  ] as const) {
    store.object = catalog(...entries);
    store.reads = 0;
    const newest = await latest();
    assert.equal(newest.status, 200);
    assert.equal(
      newest.headers.get("cache-control"),
      "public, max-age=300, s-maxage=300",
    );
    assert.deepEqual(await newest.json(), {
      protocol: "mar-lifecycle/2",
      latest: expected && {
        version: expected.version,
        bundle_id: expected.bundle_id,
      },
    });
    const all = await list();
    assert.equal(all.status, 200);
    assert.equal(all.headers.get("cache-control"), "no-store");
    assert.deepEqual(await all.json(), {
      protocol: "mar-lifecycle/2",
      entries: entries.map(({ template_url: _private, ...entry }) => entry),
    });
    assert.equal(store.reads, 2);
  }
});

test("release routes return 503 no-store for an unreadable, invalid or unconfigured catalog", async (t) => {
  const store = catalogStore(t);
  const entry = catalogEntry("v1.0.0", bundleA);
  const { template_url: _missing, ...unpaired } = entry;
  const artifact = (kind: "release" | "worker", change: object) =>
    catalog({ ...entry, [kind]: { ...entry[kind], ...change } });
  const unavailable = async (object: string | null) => {
    store.object = object;
    for (const GET of [list, latest]) {
      const response = await GET();
      assert.equal(response.status, 503, object?.slice(0, 2000));
      assert.equal(response.headers.get("cache-control"), "no-store");
      assert.deepEqual(await response.json(), {
        error: "Release catalog configuration is invalid",
      });
    }
  };
  for (const object of [
    null,
    "",
    "{invalid-json",
    "null",
    "[]",
    JSON.stringify({ protocol: "mar-lifecycle/1", entries: [] }),
    JSON.stringify({ protocol: "mar-lifecycle/2", entries: {} }),
    catalog(entry) + " ".repeat(2 * 1024 ** 2),
    catalog("not-an-object"),
    catalog(unpaired),
    catalog({ ...entry, note: "unknown field" }),
    catalog({ ...entry, withdrawn: "yes" }),
    catalog({ ...entry, version: "" }),
    catalog({ ...entry, bundle_id: "not-hex" }),
    catalog(entry, catalogEntry("v1.0.0", bundleB)),
    catalog(entry, catalogEntry("v0.9.0", bundleA)),
    // A withdrawn entry is validated too.
    catalog(entry, { ...catalogEntry("v0.9.0", bundleB, true), worker: null }),
    // Well-formed, but not the publisher's own distribution or starter bucket.
    catalog(entry).replaceAll("dfixture.", "dother."),
    catalog(entry).replace("https://starter.s3", "https://other.s3"),
    catalog(entry).replaceAll("https://d", "https://a:b@d"),
    artifact("worker", { url: entry.release.url }),
    artifact("worker", { url: `${entry.worker.url}?x` }),
    artifact("worker", { sha256: [entry.worker.sha256] }),
    artifact("worker", { bytes: 128 * 1024 ** 2 + 1 }),
    artifact("release", { bytes: 2 * 1024 ** 2 + 1 }),
    artifact("release", { bytes: 0.5 }),
    catalog({ ...entry, template_url: "https://s3.amazonaws.com/x" }),
    catalog({
      ...entry,
      template_url: entry.template_url.replace("v1.0.0", ".."),
    }),
    catalog({ ...entry, template_url: starterURL("v".repeat(980)) }),
  ])
    await unavailable(object);
  for (const name of [
    "MAR_RELEASE_CATALOG_BUCKET",
    "MAR_ARTIFACT_HOST",
    "MAR_STARTER_BUCKET",
  ]) {
    const value = process.env[name];
    delete process.env[name];
    await unavailable(catalog(entry));
    process.env[name] = value;
  }
});
