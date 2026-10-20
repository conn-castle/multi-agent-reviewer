import { installationDownloads } from "../../../../../../lib/installation-downloads-aws";
import { handleInstallationStatus } from "../../../../../../lib/installation-status";
import { LicenseStore } from "../../../../../../lib/license-store";
import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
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
      new LicenseStore(
        new DynamoDBClient({
          region: process.env.MAR_AWS_REGION,
          maxAttempts: 2,
          requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
        }),
        process.env.MAR_ACCOUNT_TABLE!,
      ),
      installationDownloads(),
      id,
    );
  });
}
