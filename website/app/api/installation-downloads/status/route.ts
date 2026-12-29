import {
  installationDownloads,
  installationLicenseStore,
} from "../../../../lib/installation-downloads-aws";
import {
  handleInstallationStatus,
  installationStatusBoundary,
} from "../../../../lib/installation-status";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return installationStatusBoundary(async () =>
    handleInstallationStatus(
      request,
      installationLicenseStore(),
      installationDownloads(),
    ),
  );
}
