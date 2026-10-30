// Public metadata only. Publication supplies immutable artifact URLs/hashes;
// absent qualification publishes no update and grants no customer AWS authority.
export const dynamic = "force-dynamic";
export async function GET() {
  const raw = process.env.MAR_UPGRADE_CATALOG;
  if (!raw)
    return Response.json(
      { protocol: "mar-lifecycle/1", entries: [] },
      { headers: { "Cache-Control": "no-store" } },
    );
  try {
    const catalog = JSON.parse(raw);
    if (
      catalog.protocol !== "mar-lifecycle/1" ||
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
