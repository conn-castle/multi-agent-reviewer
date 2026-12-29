import { accountStore } from "../../../../../lib/account-store";
import { apiOwner } from "../../../../../lib/api-auth";
import { licensing } from "../../../../../lib/licensing-aws";
import {
  handleInstallationAccount,
  safely,
} from "../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("manage_installation", () =>
    handleInstallationAccount(request, async () => {
      const owner = await apiOwner("Sign in to manage installations.");
      if (owner instanceof Response) return owner;
      return {
        service: await licensing(),
        account: await accountStore().ownerAccount(owner),
      };
    }),
  );
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
