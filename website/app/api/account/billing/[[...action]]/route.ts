import { AccountError } from "../../../../../lib/account";
import { accountStore } from "../../../../../lib/account-store";
import { safely } from "../../../../../lib/license-http";
import { requestAuthenticationReady } from "../../../../../lib/request-authentication";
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
    if (!(await requestAuthenticationReady())) {
      throw new Error("Website authentication is unavailable.");
    }
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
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
