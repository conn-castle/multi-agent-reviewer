import { latestCatalogEntry } from "../../../../lib/release-catalog.ts";

const okHeaders = { "Cache-Control": "public, max-age=300, s-maxage=300" };
const errorHeaders = { "Cache-Control": "no-store" };

export async function GET() {
  try {
    const entry = latestCatalogEntry();
    return Response.json(
      {
        protocol: "mar-lifecycle/2",
        latest: entry && {
          version: entry.version,
          bundle_id: entry.bundle_id,
        },
      },
      { headers: okHeaders },
    );
  } catch {
    return Response.json(
      { error: "Release catalog configuration is invalid" },
      { status: 503, headers: errorHeaders },
    );
  }
}
