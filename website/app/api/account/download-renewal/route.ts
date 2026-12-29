import { apiOwner } from "../../../../lib/api-auth";
import { accountStore } from "../../../../lib/account-store";
import { downloadRenewals } from "../../../../lib/licensing-aws";
import { handleDownloadRenewal } from "../../../../lib/download-renewal";
import { safely } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export function GET(request: Request) {
  return safely("download_renewal_approval", async () => {
    const owner = await apiOwner("Sign in to your MAR account.");
    if (owner instanceof Response) return owner;
    return handleDownloadRenewal(
      request,
      await downloadRenewals(),
      await accountStore().ownerAccount(owner),
    );
  });
}
export const POST = GET;
