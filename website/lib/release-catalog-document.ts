// The private releases.json document. The website and scripts/release-catalog.mjs
// both validate it here, so this module has no dependencies.
export const catalogKey = "releases.json";
// The updater refuses a larger /api/releases response (internal/lifecycle/catalog.go).
export const catalogLimit = 2 * 1024 ** 2;
export const artifactLimits = {
  release: 2 * 1024 ** 2,
  worker: 128 * 1024 ** 2,
};
export const templateURLLimit = 1024;
export const bucketName = /^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/;
export const artifactHost = /^[a-z0-9]+\.cloudfront\.net$/;

export type CatalogArtifact = { url: string; sha256: string; bytes: number };
export type CatalogEntry = {
  version: string;
  bundle_id: string;
  release: CatalogArtifact;
  worker: CatalogArtifact;
  withdrawn: boolean;
  // Private: the public S3 starter.json that installs this release.
  template_url: string;
};
// Entries are newest first. Updates step through them, so none is ever removed.
export type ReleaseCatalog = { protocol: string; entries: CatalogEntry[] };

const protocol = "mar-lifecycle/2";
const version = /^v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/;
const hash = /^[a-f0-9]{64}$/;
const starterBucket =
  /^https:\/\/([a-z0-9][a-z0-9-]{1,61}[a-z0-9])\.s3(?:\.[a-z]{2}(?:-[a-z]+)+-[0-9]+)?\.amazonaws\.com\/bootstrap\/[A-Za-z0-9][A-Za-z0-9._-]*\/starter\.json$/;

// RegExp methods coerce other types to strings.
const match = (pattern: RegExp, value: unknown) =>
  typeof value === "string" ? pattern.exec(value) : null;
const exact = (value: unknown, keys: string[]) =>
  typeof value === "object" &&
  value !== null &&
  !Array.isArray(value) &&
  Object.keys(value).sort().join() === keys.sort().join();

// approved is the publisher stack's own distribution and starter bucket, which
// the caller knows independently: customers launch the starter in their account,
// so write access to the catalog must not be enough to choose another source.
export function parseCatalog(
  raw: Uint8Array,
  approved: { host: string; starterBucket: string },
): ReleaseCatalog {
  const need = (ok: unknown, problem: string) => {
    if (!ok) throw new Error(`Invalid release catalog: ${problem}`);
  };
  need(raw.length <= catalogLimit, "larger than 2 MiB");
  let catalog: ReleaseCatalog;
  try {
    catalog = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(raw));
  } catch {
    throw new Error("Invalid release catalog: not UTF-8 JSON");
  }
  need(
    exact(catalog, ["protocol", "entries"]) &&
      catalog.protocol === protocol &&
      Array.isArray(catalog.entries),
    `not a ${protocol} document`,
  );
  const versions = new Set<string>(),
    bundles = new Set<string>();
  for (const [index, entry] of catalog.entries.entries()) {
    const at = `entry ${index + 1}`;
    need(
      exact(entry, [
        "version",
        "bundle_id",
        "release",
        "worker",
        "withdrawn",
        "template_url",
      ]),
      `${at} has missing or unknown fields`,
    );
    need(
      match(version, entry.version) && !versions.has(entry.version),
      `${at} version is malformed or repeated`,
    );
    need(
      match(hash, entry.bundle_id) && !bundles.has(entry.bundle_id),
      `${at} bundle_id is malformed or repeated`,
    );
    versions.add(entry.version);
    bundles.add(entry.bundle_id);
    need(
      typeof entry.withdrawn === "boolean",
      `${at} withdrawn is not boolean`,
    );
    for (const [kind, file] of [
      ["release", "release.json"],
      ["worker", "worker"],
    ] as const) {
      const artifact = entry[kind];
      need(
        exact(artifact, ["url", "sha256", "bytes"]) &&
          match(hash, artifact.sha256) &&
          Number.isSafeInteger(artifact.bytes) &&
          artifact.bytes > 0 &&
          artifact.bytes <= artifactLimits[kind],
        `${at} ${kind} SHA-256 or size is invalid`,
      );
      need(
        artifact.url ===
          `https://${approved.host}/releases/${entry.version}/${entry.bundle_id}/${artifact.sha256}/${file}`,
        `${at} ${kind} URL is not its published CloudFront path`,
      );
    }
    need(
      match(starterBucket, entry.template_url)?.[1] ===
        approved.starterBucket && entry.template_url.length <= templateURLLimit,
      `${at} template_url is not an approved starter.json`,
    );
  }
  need(
    new TextEncoder().encode(JSON.stringify(publicCatalog(catalog))).length <=
      catalogLimit,
    "public response larger than 2 MiB",
  );
  return catalog;
}

// The /api/releases response. Lists its fields so that no private one is served.
export function publicCatalog({ protocol, entries }: ReleaseCatalog) {
  return {
    protocol,
    entries: entries.map(
      ({ version, bundle_id, release, worker, withdrawn }) => ({
        version,
        bundle_id,
        release,
        worker,
        withdrawn,
      }),
    ),
  };
}

export function latestEntry({ entries }: ReleaseCatalog) {
  return entries.find((entry) => !entry.withdrawn) ?? null;
}
