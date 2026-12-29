import { recordAccountAcquisition } from "../../../../lib/server-analytics";
import { accountStore } from "../../../../lib/account-store";
import { apiOwner } from "../../../../lib/api-auth";
import { licensing } from "../../../../lib/licensing-aws";
import { handleConnect, safely } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("browser_connection", async () => {
    const owner = await apiOwner(
      "Sign in to your MAR account to approve this connection.",
    );
    if (owner instanceof Response) return owner;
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
