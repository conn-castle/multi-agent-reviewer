import {
  installationDownloads,
  installationLicenseStore,
} from "../../../../../../lib/installation-downloads-aws";
import { handleInstallationStatus } from "../../../../../../lib/installation-status";
import { safely } from "../../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET(
  request: Request,
  context: { params: Promise<{ id: string }> },
) {
  return safely("installation_status", async () => {
    const { id } = await context.params;
    return handleInstallationStatus(
      request,
      installationLicenseStore(),
      installationDownloads(),
      id,
    );
  });
}
