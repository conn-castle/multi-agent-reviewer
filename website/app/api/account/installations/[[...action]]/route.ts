import { accountStore } from "../../../../../lib/account-store";
import { authenticationConfigured } from "../../../../../lib/auth";
import { licensing } from "../../../../../lib/licensing-aws";
import {
  data,
  sameOrigin,
  json,
  safely,
} from "../../../../../lib/license-http";
import { AccountError } from "../../../../../lib/account";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
function handle(request: Request) {
  return safely("manage_installation", async () => {
    const path = new URL(request.url).pathname;
    if (!(
      (path === "/api/account/installations" && request.method === "GET") ||
      (path === "/api/account/installations/disconnect" &&
        request.method === "POST")
    ))
      return json(404, {
        error: "not_found",
        message: "This installation action does not exist.",
      });
    if (!(await authenticationConfigured()))
      throw new Error("Website authentication is unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        error: "sign_in_required",
        message: "Sign in to manage installations.",
      });
    const service = await licensing(),
      account = (await accountStore().workspace(owner)).account;
    if (path === "/api/account/installations" && request.method === "GET")
      return json(200, { installations: await service.installations(account) });
    if (
      path === "/api/account/installations/disconnect" &&
      request.method === "POST"
    ) {
      sameOrigin(request);
      const value = await data(request, ["installation_id", "confirmed"]);
      if (
        typeof value.installation_id !== "string" ||
        !/^[a-f\d-]{36}$/.test(value.installation_id) ||
        value.confirmed !== true
      )
        throw new AccountError(
          400,
          "disconnect_confirmation",
          "Confirm which installation to disconnect.",
        );
      await service.disconnect(account, value.installation_id);
      return json(200, { installations: await service.installations(account) });
    }
    return json(404, {
      error: "not_found",
      message: "This installation action does not exist.",
    });
  });
}
export {
  handle as GET,
  handle as POST,
  handle as DELETE,
  handle as PUT,
  handle as PATCH,
};
