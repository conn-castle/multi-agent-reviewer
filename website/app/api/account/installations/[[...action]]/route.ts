import { accountStore } from "../../../../../lib/account-store";
import { apiOwner } from "../../../../../lib/api-auth";
import { licensing } from "../../../../../lib/licensing-aws";
import {
  handleInstallationAccount,
  json,
  safely,
} from "../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("manage_installation", async () => {
    const path = new URL(request.url).pathname;
    if (
      ![
        "GET /api/account/installations",
        "POST /api/account/installations/disconnect",
        "POST /api/account/installations/use",
        "POST /api/account/installations/remove",
      ].includes(`${request.method} ${path}`)
    )
      return json(404, {
        error: "not_found",
        message: "This installation action does not exist.",
      });
    const owner = await apiOwner("Sign in to manage installations.");
    if (owner instanceof Response) return owner;
    const service = await licensing(),
      account = await accountStore().ownerAccount(owner);
    return handleInstallationAccount(request, service, account);
  });
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
