import { accountStore } from "../../../../../lib/account-store";
import { apiOwner } from "../../../../../lib/api-auth";
import { licensing } from "../../../../../lib/licensing-aws";
import { json } from "../../../../../lib/http";
import {
  handleInstallationAccount,
  installationAction,
  safely,
} from "../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("manage_installation", async () => {
    const action = installationAction(request);
    if (!action)
      return json(404, {
        error: "not_found",
        message: "This installation action does not exist.",
      });
    const owner = await apiOwner("Sign in to manage installations.");
    if (owner instanceof Response) return owner;
    const service = await licensing(),
      account = await accountStore().ownerAccount(owner);
    return handleInstallationAccount(request, action, service, account);
  });
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
