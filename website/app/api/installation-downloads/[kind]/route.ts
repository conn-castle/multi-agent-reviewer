import { installationDownloads } from "../../../../lib/installation-downloads-aws";
import { handleInstallationDownload } from "../../../../lib/installation-downloads";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
const handle = async (request: Request) =>
  handleInstallationDownload(request, installationDownloads());
export { handle as GET, handle as POST };
