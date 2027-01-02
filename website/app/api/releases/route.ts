import {
  catalogUnavailable,
  releaseCatalog,
} from "../../../lib/release-catalog.ts";
import { publicCatalog } from "../../../lib/release-catalog-document.ts";

// Public release list, newest first. Each entry pins release.json and the
// worker by URL, SHA-256 and size; an empty list offers no update.
export const dynamic = "force-dynamic";
export async function GET() {
  try {
    return Response.json(publicCatalog(await releaseCatalog()), {
      headers: { "Cache-Control": "no-store" },
    });
  } catch (error) {
    return catalogUnavailable(error);
  }
}
