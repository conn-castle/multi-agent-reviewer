import type { Metadata } from "next";
import { headers } from "next/headers";
import { redirect } from "next/navigation";
import { requestAuthenticationReady } from "../../lib/request-authentication";
import AuthUnavailable from "../../components/AuthUnavailable";
import AccountWorkspace, {
  type InitialAccountState,
} from "../../components/AccountWorkspace";
import { accountStore } from "../../lib/account-store";
import { licensing } from "../../lib/licensing-aws";
import { licenseFailureDetails } from "../../lib/license-errors";
import { recordAccountAcquisition } from "../../lib/server-analytics";
import "./account.css";

export const metadata: Metadata = {
  title: "Your account",
  referrer: "strict-origin",
};
export const dynamic = "force-dynamic";
export default async function AccountPage() {
  if (!(await requestAuthenticationReady()))
    return (
      <main id="main" className="shell setup">
        <h1>Your account</h1>
        <AuthUnavailable />
      </main>
    );
  const { auth, currentUser } = await import("@clerk/nextjs/server");
  const owner = (await auth()).userId;
  if (!owner) redirect("/sign-in");
  async function load(owner: string): Promise<InitialAccountState> {
    try {
      const store = accountStore();
      const workspace = await store.workspace(owner);
      const [service] = await Promise.all([
        licensing(),
        recordAccountAcquisition(
          store,
          workspace.account.id,
          (await headers()).get("cookie"),
        ),
      ]);
      const [trial, installations] = await Promise.all([
        service.accountTrial(workspace.account.id),
        service.installations(workspace.account),
      ]);
      return { workspace, trial, installations };
    } catch (failure) {
      console.error(
        JSON.stringify({
          level: "error",
          event: "account_page_load_failed",
          request_id: crypto.randomUUID(),
          ...licenseFailureDetails(failure),
        }),
      );
      return {
        error:
          "We couldn't load your saved account. Try again shortly; your account settings have been retained.",
      };
    }
  }
  const [user, initial] = await Promise.all([currentUser(), load(owner)]);
  if (!user)
    throw new Error("The authenticated website account could not be loaded.");
  return (
    <AccountWorkspace
      name={user.fullName || user.username || "Your MAR account"}
      email={user.primaryEmailAddress?.emailAddress ?? null}
      initial={initial}
    />
  );
}
