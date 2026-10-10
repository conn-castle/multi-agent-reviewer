import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { authenticationConfigured } from "../../lib/auth";
import AuthUnavailable from "../../components/AuthUnavailable";
import AccountWorkspace from "../../components/AccountWorkspace";
import "./account.css";

export const metadata: Metadata = { title: "Your account" };
export const dynamic = "force-dynamic";
export default async function AccountPage() {
  if (!(await authenticationConfigured()))
    return (
      <main id="main" className="shell setup">
        <h1>Your account</h1>
        <AuthUnavailable />
      </main>
    );
  const { auth, currentUser } = await import("@clerk/nextjs/server");
  if (!(await auth()).userId) redirect("/sign-in");
  const user = await currentUser();
  if (!user)
    throw new Error("The authenticated website account could not be loaded.");
  return (
    <AccountWorkspace
      name={user.fullName || user.username || "Your MAR account"}
      email={user.primaryEmailAddress?.emailAddress ?? null}
    />
  );
}
