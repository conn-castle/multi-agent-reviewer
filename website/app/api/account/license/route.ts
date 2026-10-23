import { accountStore } from "../../../../lib/account-store";
import { requestAuthenticationReady } from "../../../../lib/request-authentication";
import { licensing } from "../../../../lib/licensing-aws";
import { json, safely } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET() {
  return safely("account_license", async () => {
    if (!(await requestAuthenticationReady()))
      throw new Error("Website authentication is unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        error: "sign_in_required",
        message: "Sign in to see your account's licensing.",
      });
    const account = await accountStore().ownerAccount(owner);
    return json(200, {
      trial: await (await licensing()).accountTrial(account.id),
    });
  });
}
