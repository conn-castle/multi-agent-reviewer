// Public release list, newest first. Each entry pins release.json and the
// worker by URL, SHA-256 and size; an empty list offers no update.
export const dynamic = "force-dynamic";
export async function GET() {
  const raw = process.env.MAR_UPGRADE_CATALOG;
  if (!raw)
    return Response.json(
      { protocol: "mar-lifecycle/2", entries: [] },
      { headers: { "Cache-Control": "no-store" } },
    );
  try {
    const catalog = JSON.parse(raw);
    if (
      catalog.protocol !== "mar-lifecycle/2" ||
      !Array.isArray(catalog.entries)
    )
      throw new Error("invalid catalog");
    return Response.json(catalog, { headers: { "Cache-Control": "no-store" } });
  } catch {
    return Response.json(
      { error: "Release catalog configuration is invalid" },
      { status: 503 },
    );
  }
}
