import { accountStore } from "../../../../lib/account-store";
import { requestAuthenticationReady } from "../../../../lib/request-authentication";
import { licensing } from "../../../../lib/licensing-aws";
import { handleConnect, json, safely } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("browser_connection", async () => {
    if (!(await requestAuthenticationReady()))
      throw new Error("Website authentication is unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        error: "sign_in_required",
        message: "Sign in to your MAR account to approve this connection.",
      });
    return handleConnect(
      request,
      await licensing(),
      (await accountStore().workspace(owner)).account,
    );
  });
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
