const okHeaders = { "Cache-Control": "public, max-age=300, s-maxage=300" };
const errorHeaders = { "Cache-Control": "no-store" };

function invalidCatalog() {
  return Response.json(
    { error: "Release catalog configuration is invalid" },
    { status: 503, headers: errorHeaders },
  );
}

export async function GET() {
  const raw = process.env.MAR_UPGRADE_CATALOG;
  if (!raw) {
    return Response.json(
      { protocol: "mar-lifecycle/2", latest: null },
      { headers: okHeaders },
    );
  }
  let catalog: unknown;
  try {
    catalog = JSON.parse(raw);
  } catch {
    return invalidCatalog();
  }
  if (
    !catalog ||
    typeof catalog !== "object" ||
    Array.isArray(catalog) ||
    (catalog as { protocol?: unknown }).protocol !== "mar-lifecycle/2" ||
    !Array.isArray((catalog as { entries?: unknown }).entries)
  ) {
    return invalidCatalog();
  }
  let latest: { version: string; bundle_id: string } | null = null;
  for (const entry of (catalog as { entries: unknown[] }).entries) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
      return invalidCatalog();
    }
    const record = entry as Record<string, unknown>;
    if (
      record.withdrawn !== undefined &&
      typeof record.withdrawn !== "boolean"
    ) {
      return invalidCatalog();
    }
    if (record.withdrawn === true) continue;
    if (
      typeof record.version !== "string" ||
      record.version.length === 0 ||
      typeof record.bundle_id !== "string" ||
      !/^[a-f0-9]{64}$/.test(record.bundle_id)
    ) {
      return invalidCatalog();
    }
    if (!latest) {
      latest = {
        version: record.version,
        bundle_id: record.bundle_id,
      };
    }
  }
  return Response.json(
    { protocol: "mar-lifecycle/2", latest },
    { headers: okHeaders },
  );
}
