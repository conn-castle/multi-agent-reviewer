import { recordAccountAcquisition } from "../../../../lib/server-analytics";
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
    const service = await licensing();
    const store = accountStore();
    const { account } = await store.workspace(owner);
    const response = await handleConnect(request, service, account);
    if (
      response.ok &&
      request.method === "POST" &&
      new URL(request.url).pathname === "/api/connect"
    )
      await recordAccountAcquisition(
        store,
        account.id,
        request.headers.get("cookie"),
      );
    return response;
  });
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
