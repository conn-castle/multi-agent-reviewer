import {
  catalogUnavailable,
  releaseCatalog,
} from "../../../lib/release-catalog.ts";

// Public release list, newest first. Each entry pins release.json and the
// worker by URL, SHA-256 and size; an empty list offers no update.
export const dynamic = "force-dynamic";
export async function GET() {
  try {
    const { publicJSON } = await releaseCatalog();
    return new Response(publicJSON, {
      headers: {
        "Content-Type": "application/json",
        "Cache-Control": "no-store",
      },
    });
  } catch (error) {
    return catalogUnavailable(error);
  }
}
