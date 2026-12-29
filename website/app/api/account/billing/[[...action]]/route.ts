import { accountStore } from "../../../../../lib/account-store";
import { safely } from "../../../../../lib/license-http";
import { apiOwner } from "../../../../../lib/api-auth";
import { recordAccountAcquisition } from "../../../../../lib/server-analytics";
import { stripeBillingService } from "../../../../../lib/stripe-aws";
import {
  handleAccountBilling,
  validateBillingRouteBoundary,
} from "../../../../../lib/stripe-http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

async function handle(request: Request) {
  return safely("account_billing", async () => {
    validateBillingRouteBoundary(request);
    const owner = await apiOwner("Sign in to manage billing.", "request_id");
    if (owner instanceof Response) return owner;
    const store = accountStore();
    const [service, account] = await Promise.all([
      stripeBillingService(),
      store.ownerAccount(owner),
    ]);
    return handleAccountBilling(request, service, account, () =>
      recordAccountAcquisition(
        store,
        account.id,
        request.headers.get("cookie"),
      ),
    );
  });
}

export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as PATCH,
  handle as DELETE,
};
