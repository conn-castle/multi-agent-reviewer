import assert from "node:assert/strict";
import { test } from "node:test";
import { GET as list, dynamic } from "../app/api/releases/route.ts";
import * as latest from "../app/api/releases/latest/route.ts";
import { parseCatalog } from "../lib/release-catalog-document.ts";
import {
  catalog,
  catalogEntry,
  catalogEnv,
  catalogStore,
  v1,
  v2,
} from "./catalog-fixture.ts";

test("only the full catalog forces dynamic rendering", () => {
  assert.equal(dynamic, "force-dynamic");
  assert.equal("dynamic" in latest, false);
});

test("release routes read the stored catalog on every request and serve no private field", async (t) => {
  const store = catalogStore(t);
  const withdrawn = { ...v2, withdrawn: true };
  const history = [
    "v1.10.0",
    "v1.9.0",
    "v1.9.0-rc.1",
    "v1.9.0-alpha.10",
    "v1.9.0-alpha.9",
  ].map((version, index) => catalogEntry(version, `${index}`.repeat(64)));
  for (const [entries, expected] of [
    [[], null],
    [[v2, v1], v2],
    [history, history[0]],
    [[withdrawn, v1], v1],
    [[withdrawn, { ...v1, withdrawn: true }], null],
  ] as const) {
    store.object = catalog(...entries);
    store.reads = 0;
    const newest = await latest.GET();
    assert.equal(newest.status, 200);
    assert.equal(newest.headers.get("content-type"), "application/json");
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
    assert.equal(all.headers.get("content-type"), "application/json");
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
  const { template_url, ...unpaired } = v1;
  const starter = (name: string) =>
    catalog({ ...v1, template_url: template_url.replace(v1.version, name) });
  const artifact = (kind: "release" | "worker", change: object) =>
    catalog({ ...v1, [kind]: { ...v1[kind], ...change } });
  const unavailable = async (object: string | null) => {
    store.object = object;
    for (const GET of [list, latest.GET]) {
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
    catalog(v1) + " ".repeat(2 * 1024 ** 2),
    catalog("not-an-object"),
    catalog(unpaired),
    catalog({ ...v1, note: "unknown field" }),
    catalog({ ...v1, withdrawn: "yes" }),
    catalog({ ...v1, version: "" }),
    catalog({ ...v1, bundle_id: "not-hex" }),
    catalog(v1, catalogEntry(v1.version, v2.bundle_id)),
    catalog(v2, catalogEntry(v1.version, v2.bundle_id)),
    catalog(v2, { ...v1, withdrawn: true, worker: null }),
    // Newest first, even when the newer release is withdrawn.
    catalog(v1, { ...v2, withdrawn: true }),
    catalog(catalogEntry(`${v1.version}-rc.1`, v2.bundle_id), v1),
    // Well-formed, but not the publisher's own distribution or starter bucket.
    catalog(v1).replaceAll("dfixture.", "dother."),
    catalog(v1).replace("https://starter.s3", "https://other.s3"),
    catalog(v1).replaceAll("https://d", "https://a:b@d"),
    artifact("worker", { url: v1.release.url }),
    artifact("worker", { url: `${v1.worker.url}?x` }),
    artifact("worker", { sha256: [v1.worker.sha256] }),
    artifact("worker", { bytes: 128 * 1024 ** 2 + 1 }),
    artifact("release", { bytes: 2 * 1024 ** 2 + 1 }),
    artifact("release", { bytes: 0.5 }),
    catalog({ ...v1, template_url: "https://s3.amazonaws.com/x" }),
    starter(".."),
    starter("v".repeat(980)),
  ])
    await unavailable(object);
  for (const [name, value] of Object.entries(catalogEnv)) {
    delete process.env[name];
    await unavailable(catalog(v1));
    process.env[name] = value;
  }
});

test("the catalog validator requires a usable approved starter bucket", () => {
  for (const starterBucket of [undefined, "s3://starter"])
    assert.throws(
      () =>
        parseCatalog(Buffer.from(catalog()), {
          host: catalogEnv.MAR_ARTIFACT_HOST,
          starterBucket: starterBucket as string,
        }),
      /invalid starter bucket/,
    );
});
