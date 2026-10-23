import { requestAuthenticationReady } from "../../../../lib/request-authentication";
import { accountStore } from "../../../../lib/account-store";
import { downloadRenewals } from "../../../../lib/licensing-aws";
import { handleDownloadRenewal } from "../../../../lib/download-renewal";
import { safely, json } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export function GET(request: Request) {
  return safely("download_renewal_approval", async () => {
    if (!(await requestAuthenticationReady()))
      throw new Error("Website authentication is unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        error: "sign_in_required",
        message: "Sign in to your MAR account.",
      });
    return handleDownloadRenewal(
      request,
      await downloadRenewals(),
      await accountStore().ownerAccount(owner),
    );
  });
}
export const POST = GET;
