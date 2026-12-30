import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { requestAuthenticationReady } from "../../lib/request-authentication";
import AuthUnavailable from "../../components/AuthUnavailable";
import AccountWorkspace, {
  type InitialAccountState,
} from "../../components/AccountWorkspace";
import { loadAccountPage } from "../../lib/account-page";
import { licenseFailureDetails } from "../../lib/license-errors";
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
      return await loadAccountPage(owner);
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
