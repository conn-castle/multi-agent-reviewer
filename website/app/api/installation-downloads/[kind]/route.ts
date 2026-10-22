import { installationDownloads } from "../../../../lib/installation-downloads-aws";
import { handleInstallationDownload } from "../../../../lib/installation-downloads";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET(request: Request) {
  return handleInstallationDownload(request, installationDownloads());
}

export async function POST(request: Request) {
  if (new URL(request.url).pathname === "/api/installation-downloads/connect") {
    const { licensing } = await import("../../../../lib/licensing-aws");
    const { handleSetupConnection } =
      await import("../../../../lib/installation-connection");
    const { safely } = await import("../../../../lib/license-http");
    return safely("installation_connect", async () =>
      handleSetupConnection(request, await licensing()),
    );
  }
  if (new URL(request.url).pathname === "/api/installation-downloads/status") {
    const { handleInstallationStatus } =
      await import("../../../../lib/installation-status");
    const { LicenseStore } = await import("../../../../lib/license-store");
    const { DynamoDBClient } = await import("@aws-sdk/client-dynamodb");
    return handleInstallationStatus(
      request,
      new LicenseStore(
        new DynamoDBClient({
          region: process.env.MAR_AWS_REGION,
          maxAttempts: 2,
          requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
        }),
        process.env.MAR_ACCOUNT_TABLE!,
      ),
      installationDownloads(),
    );
  }
  if (new URL(request.url).pathname === "/api/installation-downloads/renewal") {
    const { downloadRenewals } = await import("../../../../lib/licensing-aws");
    const { handleDownloadRenewal } =
      await import("../../../../lib/download-renewal");
    const { safely } = await import("../../../../lib/license-http");
    return safely("download_renewal", async () =>
      handleDownloadRenewal(request, await downloadRenewals()),
    );
  }
  return handleInstallationDownload(request, installationDownloads());
}
