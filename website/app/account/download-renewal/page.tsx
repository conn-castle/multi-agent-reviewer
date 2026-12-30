import type { Metadata } from "next";
import { redirect } from "next/navigation";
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
      <section className="connection-approval" aria-labelledby="renewal-title">
        <p className="eyebrow">AWS installation</p>
        <h1 id="renewal-title">Renew download access</h1>
        <p role="alert">
          This link is incomplete. Open the download approval link from AWS
          installation progress.
        </p>
      </section>
    );
  if (!session.userId)
    redirect(
      `/sign-in?${new URLSearchParams({ redirect_url: `/account/download-renewal?id=${id}` })}`,
    );
  return <DownloadRenewalApproval id={id} />;
}
