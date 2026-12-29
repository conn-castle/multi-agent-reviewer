import { requestOwner } from "../../../../lib/api-auth";
import { requestAuthenticationReady } from "../../../../lib/request-authentication";
import { accountStore } from "../../../../lib/account-store";
import {
  handleAccount,
  publicGitHubAccount,
} from "../../../../lib/account-http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";
async function handle(request: Request) {
  return handleAccount(request, {
    owner: requestOwner,
    store: accountStore,
    lookup: publicGitHubAccount,
    async deleteOwner(owner) {
      if (!(await requestAuthenticationReady()))
        throw new Error("Website authentication is unavailable.");
      const { clerkClient } = await import("@clerk/nextjs/server");
      try {
        await (await clerkClient()).users.deleteUser(owner);
      } catch (error) {
        const status = (error as { status?: number } | null)?.status;
        if (status !== 404) throw error;
      }
    },
  });
}
export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as PATCH,
  handle as DELETE,
};
