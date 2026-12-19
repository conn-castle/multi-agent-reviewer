import type { Metadata } from "next";
import { headers } from "next/headers";
import { redirect } from "next/navigation";
import { requestAuthenticationReady } from "../../lib/request-authentication";
import ClerkShell from "../../components/ClerkShell";
import { PublicFrame } from "../../components/SiteFrame";
import InstallationWorkspace from "../../components/InstallationWorkspace";
import { accountStore } from "../../lib/account-store";
import { licensing } from "../../lib/licensing-aws";
import { recordAccountAcquisition } from "../../lib/server-analytics";
import "../account/account.css";
import "./install.css";
import InstallationCleanup from "../../components/InstallationCleanup";
import InstallationIntro from "../../components/InstallationIntro";

export const metadata: Metadata = {
  title: "Install in AWS",
  referrer: "strict-origin",
};
export const dynamic = "force-dynamic";
export default async function Install({
  searchParams,
}: {
  searchParams: Promise<{
    purpose?: string;
    installation?: string;
    step?: string;
  }>;
}) {
  const { purpose, installation, step } = await searchParams;
  const configured = await requestAuthenticationReady();
  const clerk = configured ? await import("@clerk/nextjs/server") : null;
  const owner = clerk ? (await clerk.auth()).userId : null;
  const user = owner ? await clerk!.currentUser() : null;
  if (owner && !user)
    throw new Error("The signed-in MAR account could not be loaded.");
  if (!user && step === "cleanup" && installation)
    redirect(
      `/sign-in?${new URLSearchParams({ redirect_url: `/install?${new URLSearchParams({ installation, step: "cleanup" })}` })}`,
    );
  const content =
    step === "cleanup" && installation && user ? (
      <InstallationCleanup id={installation} />
    ) : (
      <InstallationIntro
        signedOut={!user}
        installationId={installation}
        continueSetup={step === "continue"}
        initialPurpose={
          purpose === "commercial" || purpose === "noncommercial" ? purpose : ""
        }
      />
    );
  if (user) {
    // Match the account sidebar's loading/error behavior if its licensing
    // summary is unavailable. A licensing read does not block a new setup.
    let commercialRelevant = true;
    try {
      const store = accountStore();
      const workspace = await store.workspace(user.id);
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
      commercialRelevant =
        workspace.github.length > 0 ||
        trial.status !== "trial_not_started" ||
        installations.some(
          (item) => item.use === "commercial" && item.status !== "unlinked",
        );
    } catch (failure) {
      console.error(
        JSON.stringify({
          level: "error",
          event: "installation_navigation_load_failed",
          request_id: crypto.randomUUID(),
          error_name: failure instanceof Error ? failure.name : "UnknownError",
        }),
      );
    }
    return ClerkShell({
      children: (
        <InstallationWorkspace
          name={user.fullName || user.username || "Your MAR account"}
          email={user.primaryEmailAddress?.emailAddress ?? null}
          commercialRelevant={commercialRelevant}
        >
          {content}
        </InstallationWorkspace>
      ),
    });
  }
  return ClerkShell({
    children: (
      <PublicFrame authenticationReady={configured}>{content}</PublicFrame>
    ),
  });
}
