import {
  installationDownloads,
  installationLicenseStore,
} from "../../../../lib/installation-downloads-aws";
import { handleInstallationStatus } from "../../../../lib/installation-status";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return handleInstallationStatus(request, async () => ({
    store: installationLicenseStore(),
    deps: installationDownloads(),
  }));
}
