import {
  catalogUnavailable,
  releaseCatalog,
} from "../../../../lib/release-catalog.ts";

export async function GET() {
  try {
    const { catalog, latest: entry } = await releaseCatalog();
    return Response.json(
      {
        protocol: catalog.protocol,
        latest: entry && {
          version: entry.version,
          bundle_id: entry.bundle_id,
        },
      },
      { headers: { "Cache-Control": "public, max-age=300, s-maxage=300" } },
    );
  } catch (error) {
    return catalogUnavailable(error);
  }
}
