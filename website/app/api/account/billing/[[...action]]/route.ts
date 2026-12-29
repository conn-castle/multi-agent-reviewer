import { AccountError } from "../../../../../lib/account";
import { accountStore } from "../../../../../lib/account-store";
import { serviceErrors, withErrorPolicy } from "../../../../../lib/http";
import { requestOwner } from "../../../../../lib/api-auth";
import { recordAccountAcquisition } from "../../../../../lib/server-analytics";
import { stripeBillingService } from "../../../../../lib/stripe-aws";
import {
  handleAccountBilling,
  validateBillingRouteBoundary,
} from "../../../../../lib/stripe-http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

async function handle(request: Request) {
  return withErrorPolicy(serviceErrors("account_billing"), async () => {
    const route = validateBillingRouteBoundary(request);
    const owner = await requestOwner();
    if (!owner) {
      throw new AccountError(
        401,
        "sign_in_required",
        "Sign in to manage billing.",
      );
    }
    const store = accountStore();
    const [service, account] = await Promise.all([
      stripeBillingService(),
      store.ownerAccount(owner),
    ]);
    return handleAccountBilling(route, service, account, () =>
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
