import {
  catalogUnavailable,
  releaseCatalog,
} from "../../../../lib/release-catalog.ts";
import { latestEntry } from "../../../../lib/release-catalog-document.ts";

export async function GET() {
  try {
    const entry = latestEntry(await releaseCatalog());
    return Response.json(
      {
        protocol: "mar-lifecycle/2",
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
