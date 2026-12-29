import { requestOwner } from "../../../../../lib/api-auth";
import { accountStore } from "../../../../../lib/account-store";
import { publicGitHubAccount } from "../../../../../lib/account-http";
import {
  data,
  json,
  sameOrigin,
  withErrorPolicy,
  type ErrorPolicy,
} from "../../../../../lib/http";
import { isGitHubUsername } from "../../../../../lib/identifiers";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
const lookupErrors: ErrorPolicy = {
  rejected: () => ({}),
  log: (failure) => ({
    event: "installation_admin_lookup_failed",
    error_type: failure instanceof Error ? failure.name : "UnknownError",
  }),
  unavailable: () => ({
    message: "GitHub lookup is unavailable. Retry shortly.",
  }),
};
export function POST(request: Request) {
  return withErrorPolicy(lookupErrors, async () => {
    sameOrigin(request);
    const owner = await requestOwner();
    if (!owner)
      return json(401, {
        message: "Sign in before choosing your installation administrator.",
      });
    const input = await data(request, ["login"]);
    if (!isGitHubUsername(input.login))
      return json(400, {
        message: "Enter a GitHub username, without an email or URL.",
      });
    await accountStore().limitLookup(owner);
    const profile = await publicGitHubAccount(input.login, true);
    // This setup selection is returned to the browser, never added to the
    // account ledger, download record, analytics or application logs.
    return json(200, { id: profile.id, login: profile.login });
  });
}
