import { apiOwner } from "../../../../../../lib/api-auth";
import { accountStore } from "../../../../../../lib/account-store";
import { licensing } from "../../../../../../lib/licensing-aws";
import { json } from "../../../../../../lib/http";
import { isUUIDv4 } from "../../../../../../lib/identifiers";
import { safely } from "../../../../../../lib/license-http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

export async function GET(
  _request: Request,
  { params }: { params: Promise<{ id: string }> },
) {
  return safely("installation_cleanup", async () => {
    const owner = await apiOwner("Sign in to clean up your saved setup.");
    if (owner instanceof Response) return owner;
    const { id } = await params;
    if (!isUUIDv4(id))
      return json(404, { message: "This setup does not exist." });
    const account = await accountStore().ownerAccount(owner);
    return json(200, await (await licensing()).setupForCleanup(account, id));
  });
}
