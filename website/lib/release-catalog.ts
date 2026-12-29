// Also checked by scripts/runtime-env.mjs, so a bad value stops the deployment.
export const installationSettings = {
  MAR_ARTIFACT_BUCKET: /^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/,
  MAR_INSTALLATION_TEMPLATE_URL:
    /^https:\/\/[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\.s3(\.[a-z]{2}(-[a-z]+)+-[0-9]+)?\.amazonaws\.com\/bootstrap\/[A-Za-z0-9][A-Za-z0-9._-]*\/starter\.json$/,
};

export type CatalogArtifact = { url: string; sha256: string; bytes: number };
type CatalogEntry = {
  version: string;
  bundle_id: string;
  release: CatalogArtifact;
  worker: CatalogArtifact;
};

// The configured catalog, or null when no release is offered. Entries are only
// checked by latestCatalogEntry.
export function releaseCatalog() {
  const raw = process.env.MAR_UPGRADE_CATALOG;
  if (!raw) return null;
  const catalog = JSON.parse(raw);
  if (
    catalog?.protocol !== "mar-lifecycle/2" ||
    !Array.isArray(catalog.entries)
  )
    throw new Error("Invalid MAR_UPGRADE_CATALOG");
  return catalog;
}

// Entries are newest first. Validate the whole list even after finding a match.
export function latestCatalogEntry(): CatalogEntry | null {
  const catalog = releaseCatalog();
  if (!catalog) return null;
  let latest: CatalogEntry | null = null;
  for (const entry of catalog.entries) {
    if (
      !entry ||
      typeof entry !== "object" ||
      (entry.withdrawn !== undefined && typeof entry.withdrawn !== "boolean")
    )
      throw new Error("Invalid catalog entry");
    if (entry.withdrawn) continue;
    if (
      typeof entry.version !== "string" ||
      entry.version.length === 0 ||
      typeof entry.bundle_id !== "string" ||
      !/^[a-f0-9]{64}$/.test(entry.bundle_id)
    )
      throw new Error("Invalid catalog release identity");
    latest ??= entry;
  }
  return latest;
}
