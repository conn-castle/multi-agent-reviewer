import { releaseCatalog } from "../../../lib/release-catalog.ts";

// Public release list, newest first. Each entry pins release.json and the
// worker by URL, SHA-256 and size; an empty list offers no update.
export const dynamic = "force-dynamic";
export async function GET() {
  try {
    return Response.json(
      releaseCatalog() ?? { protocol: "mar-lifecycle/2", entries: [] },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch {
    return Response.json(
      { error: "Release catalog configuration is invalid" },
      { status: 503 },
    );
  }
}
