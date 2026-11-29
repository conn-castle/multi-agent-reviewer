import { requestAuthenticationReady } from "../../../../../../lib/request-authentication";
import { accountStore } from "../../../../../../lib/account-store";
import { licensing } from "../../../../../../lib/licensing-aws";
import { json, safely } from "../../../../../../lib/license-http";

export const dynamic = "force-dynamic";

export async function GET(
  _request: Request,
  { params }: { params: Promise<{ id: string }> },
) {
  return safely("installation_cleanup", async () => {
    if (!(await requestAuthenticationReady()))
      throw new Error("Website authentication is unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        error: "sign_in_required",
        message: "Sign in to clean up your saved setup.",
      });
    const { id } = await params;
    if (
      !/^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i.test(
        id,
      )
    )
      return json(404, { message: "This setup does not exist." });
    const account = await accountStore().ownerAccount(owner);
    return json(200, await (await licensing()).setupForCleanup(account, id));
  });
}
