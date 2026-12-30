import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { requestAuthenticationReady } from "../../lib/request-authentication";
import AuthUnavailable from "../../components/AuthUnavailable";
import ConnectApproval from "../../components/ConnectApproval";
import "../account/account.css";

export const metadata: Metadata = {
  title: "Connect your installation",
  robots: { index: false, follow: false },
  referrer: "no-referrer",
};
export const dynamic = "force-dynamic";
export default async function ConnectPage({
  searchParams,
}: {
  searchParams: Promise<{ code?: string }>;
}) {
  if (!(await requestAuthenticationReady())) return <AuthUnavailable />;
  const { auth, currentUser } = await import("@clerk/nextjs/server");
  const session = await auth();
  const { code } = await searchParams;
  if (!session.userId)
    redirect(
      `/sign-in?${new URLSearchParams({ redirect_url: `/connect${code && /^[a-f\d]{32}$/.test(code) ? `?code=${code}` : ""}` })}`,
    );
  const user = await currentUser();
  if (!user)
    throw new Error("The authenticated MAR account could not be loaded.");
  return (
    <ConnectApproval
      email={
        user.primaryEmailAddress?.emailAddress ??
        user.fullName ??
        "Your MAR account"
      }
    />
  );
}
