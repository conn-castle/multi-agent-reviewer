import { apiOwner } from "../../../../lib/api-auth";
import { accountStore } from "../../../../lib/account-store";
import { downloadRenewals } from "../../../../lib/licensing-aws";
import {
  downloadRenewalBoundary,
  handleDownloadRenewal,
} from "../../../../lib/download-renewal";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export function GET(request: Request) {
  // Logs tell a failed sign-in or load apart from a failed renewal.
  let operation = "download_renewal_approval";
  return downloadRenewalBoundary(
    () => operation,
    async () => {
      const owner = await apiOwner("Sign in to your MAR account.");
      if (owner instanceof Response) return owner;
      const service = await downloadRenewals();
      const account = await accountStore().ownerAccount(owner);
      operation = "download_renewal";
      return handleDownloadRenewal(request, service, account);
    },
  );
}
export const POST = GET;
