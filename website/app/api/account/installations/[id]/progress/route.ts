import {
  installationDownloads,
  installationLicenseStore,
} from "../../../../../../lib/installation-downloads-aws";
import { handleInstallationStatus } from "../../../../../../lib/installation-status";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET(
  request: Request,
  context: { params: Promise<{ id: string }> },
) {
  return handleInstallationStatus(request, async () => ({
    id: (await context.params).id,
    store: installationLicenseStore(),
    deps: installationDownloads(),
  }));
}
