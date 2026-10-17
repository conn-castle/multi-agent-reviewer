import { installationDownloads } from "../../../../lib/installation-downloads-aws";
import { handleInstallationDownload } from "../../../../lib/installation-downloads";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function POST(request: Request) {
  return handleInstallationDownload(request, installationDownloads());
}
