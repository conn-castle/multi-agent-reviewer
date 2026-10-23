import { requestAuthenticationReady } from "../../../../../lib/request-authentication";
import { accountStore } from "../../../../../lib/account-store";
import { publicGitHubAccount } from "../../../../../lib/account-http";
import { AccountError } from "../../../../../lib/account";
import { data, json, sameOrigin } from "../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export async function POST(request: Request) {
  try {
    sameOrigin(request);
    if (!(await requestAuthenticationReady()))
      throw new Error("Website authentication unavailable.");
    const { auth } = await import("@clerk/nextjs/server");
    const owner = (await auth()).userId;
    if (!owner)
      return json(401, {
        message: "Sign in before choosing your installation administrator.",
      });
    const input = await data(request, ["login"]);
    if (
      typeof input.login !== "string" ||
      !/^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(input.login) ||
      input.login.includes("--")
    )
      return json(400, {
        message: "Enter a GitHub username, without an email or URL.",
      });
    await accountStore().limitLookup(owner);
    const profile = await publicGitHubAccount(input.login, true);
    // This setup selection is returned to the browser, never added to the
    // account ledger, download record, analytics or application logs.
    return json(200, { id: profile.id, login: profile.login });
  } catch (error) {
    if (error instanceof AccountError)
      return json(
        error.status,
        { error: error.code, message: error.message },
        error.retryAfter ? { "Retry-After": String(error.retryAfter) } : {},
      );
    console.error(
      JSON.stringify({
        level: "error",
        event: "installation_admin_lookup_failed",
        error_type: error instanceof Error ? error.name : "UnknownError",
      }),
    );
    return json(503, {
      message: "GitHub lookup is unavailable. Retry shortly.",
    });
  }
}
