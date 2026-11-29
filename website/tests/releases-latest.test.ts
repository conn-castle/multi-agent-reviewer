import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { test } from "node:test";
import { GET } from "../app/api/releases/latest/route.ts";

const bundleA = "a".repeat(64);
const bundleB = "b".repeat(64);
const sha = "c".repeat(64);

function catalog(entries: unknown[]) {
  return JSON.stringify({
    protocol: "mar-lifecycle/2",
    entries,
  });
}

function entry(version: string, bundleId: string, withdrawn = false) {
  return {
    version,
    bundle_id: bundleId,
    release: {
      url: `https://dfixture.cloudfront.net/releases/${version}/${bundleId}/${sha}/release.json`,
      sha256: sha,
      bytes: 100,
    },
    worker: {
      url: `https://dfixture.cloudfront.net/releases/${version}/${bundleId}/${sha}/worker`,
      sha256: sha,
      bytes: 200,
    },
    withdrawn,
  };
}

test("GET /api/releases/latest omits force-dynamic so CDN caching is preserved", () => {
  const source = readFileSync(
    fileURLToPath(
      new URL("../app/api/releases/latest/route.ts", import.meta.url),
    ),
    "utf8",
  );
  assert.doesNotMatch(source, /force-dynamic/);
});

test("GET /api/releases/latest returns cached latest non-withdrawn release or null", async () => {
  const original = process.env.MAR_UPGRADE_CATALOG;
  try {
    for (const raw of [undefined, "", catalog([])]) {
      if (raw === undefined) delete process.env.MAR_UPGRADE_CATALOG;
      else process.env.MAR_UPGRADE_CATALOG = raw;
      const response = await GET();
      assert.equal(response.status, 200);
      assert.equal(
        response.headers.get("cache-control"),
        "public, max-age=300, s-maxage=300",
      );
      assert.match(
        response.headers.get("content-type") ?? "",
        /application\/json/i,
      );
      assert.deepEqual(await response.json(), {
        protocol: "mar-lifecycle/2",
        latest: null,
      });
    }

    process.env.MAR_UPGRADE_CATALOG = catalog([
      entry("v2.0.0", bundleA, false),
      entry("v1.0.0", bundleB, false),
    ]);
    const active = await GET();
    assert.equal(active.status, 200);
    assert.equal(
      active.headers.get("cache-control"),
      "public, max-age=300, s-maxage=300",
    );
    assert.deepEqual(await active.json(), {
      protocol: "mar-lifecycle/2",
      latest: { version: "v2.0.0", bundle_id: bundleA },
    });

    process.env.MAR_UPGRADE_CATALOG = catalog([
      entry("v2.0.0", bundleA, true),
      entry("v1.0.0", bundleB, false),
    ]);
    const fallback = await GET();
    assert.equal(fallback.status, 200);
    assert.deepEqual(await fallback.json(), {
      protocol: "mar-lifecycle/2",
      latest: { version: "v1.0.0", bundle_id: bundleB },
    });

    process.env.MAR_UPGRADE_CATALOG = catalog([
      entry("v2.0.0", bundleA, true),
      entry("v1.0.0", bundleB, true),
    ]);
    const allWithdrawn = await GET();
    assert.equal(allWithdrawn.status, 200);
    assert.equal(
      allWithdrawn.headers.get("cache-control"),
      "public, max-age=300, s-maxage=300",
    );
    assert.deepEqual(await allWithdrawn.json(), {
      protocol: "mar-lifecycle/2",
      latest: null,
    });
  } finally {
    if (original === undefined) delete process.env.MAR_UPGRADE_CATALOG;
    else process.env.MAR_UPGRADE_CATALOG = original;
  }
});

test("GET /api/releases/latest returns 503 no-store on invalid catalog configurations", async () => {
  const original = process.env.MAR_UPGRADE_CATALOG;
  try {
    for (const raw of [
      "{invalid-json",
      "null",
      "[]",
      JSON.stringify({ protocol: "mar-lifecycle/1", entries: [] }),
      JSON.stringify({ protocol: "mar-lifecycle/2", entries: {} }),
      catalog(["not-an-object"]),
      catalog([{ version: "v1.0.0", bundle_id: bundleA, withdrawn: "yes" }]),
      catalog([{ version: "", bundle_id: bundleA, withdrawn: false }]),
      catalog([{ version: "v1.0.0", bundle_id: "not-hex", withdrawn: false }]),
    ]) {
      process.env.MAR_UPGRADE_CATALOG = raw;
      const response = await GET();
      assert.equal(response.status, 503, raw);
      assert.equal(response.headers.get("cache-control"), "no-store");
      assert.deepEqual(await response.json(), {
        error: "Release catalog configuration is invalid",
      });
    }
  } finally {
    if (original === undefined) delete process.env.MAR_UPGRADE_CATALOG;
    else process.env.MAR_UPGRADE_CATALOG = original;
  }
});
