import { apiOwner } from "../../../../lib/api-auth";
import { accountStore } from "../../../../lib/account-store";
import { downloadRenewals } from "../../../../lib/licensing-aws";
import { handleDownloadRenewal } from "../../../../lib/download-renewal";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export function GET(request: Request) {
  return handleDownloadRenewal(
    request,
    async () => {
      const owner = await apiOwner("Sign in to your MAR account.");
      if (owner instanceof Response) return owner;
      return {
        service: await downloadRenewals(),
        account: await accountStore().ownerAccount(owner),
      };
    },
    "download_renewal_approval",
  );
}
export const POST = GET;
