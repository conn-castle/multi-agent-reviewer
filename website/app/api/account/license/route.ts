import { accountStore } from "../../../../lib/account-store";
import { apiOwner } from "../../../../lib/api-auth";
import { licensing } from "../../../../lib/licensing-aws";
import { json } from "../../../../lib/http";
import { safely } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function GET() {
  return safely("account_license", async () => {
    const owner = await apiOwner("Sign in to see your account's licensing.");
    if (owner instanceof Response) return owner;
    const account = await accountStore().ownerAccount(owner);
    return json(200, {
      trial: await (await licensing()).accountTrial(account.id),
    });
  });
}
