import type { Metadata } from "next";
import { requestAuthenticationReady } from "../../../lib/request-authentication";
import AuthUnavailable from "../../../components/AuthUnavailable";
import DownloadRenewalApproval from "../../../components/DownloadRenewalApproval";
import "../account.css";
export const dynamic = "force-dynamic";
export const metadata: Metadata = {
  title: "Renew download access",
  robots: { index: false, follow: false },
  referrer: "no-referrer",
};
export default async function Page({
  searchParams,
}: {
  searchParams: Promise<{ id?: string }>;
}) {
  if (!(await requestAuthenticationReady())) return <AuthUnavailable />;
  const { auth } = await import("@clerk/nextjs/server");
  const session = await auth();
  const { id } = await searchParams;
  if (!id || !/^[a-f\d-]{36}$/i.test(id))
    return (
      <main>
        <h1>Open the download approval link from AWS installation progress.</h1>
      </main>
    );
  if (!session.userId)
    return session.redirectToSignIn({
      returnBackUrl: `/account/download-renewal?id=${id}`,
    });
  return <DownloadRenewalApproval id={id} />;
}
