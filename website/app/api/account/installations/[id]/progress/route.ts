import {
  installationDownloads,
  installationLicenseStore,
} from "../../../../../../lib/installation-downloads-aws";
import {
  handleInstallationStatus,
  installationStatusBoundary,
} from "../../../../../../lib/installation-status";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET(
  request: Request,
  context: { params: Promise<{ id: string }> },
) {
  return installationStatusBoundary(async () => {
    const { id } = await context.params;
    return handleInstallationStatus(
      request,
      installationLicenseStore(),
      installationDownloads(),
      id,
    );
  });
}
