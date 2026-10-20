"use client";

import { useEffect, useRef, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
import { awsSSOConsoleURL, parseAWSSSO } from "../lib/aws-sso";
import InstallationContinue, {
  type ContinuingInstallation,
} from "./InstallationContinue";
import InstallationWizard, {
  OnboardingHeader,
  type WizardStep,
} from "./InstallationWizard";
import { readLaunch, saveLaunch, savedApproval } from "../lib/setup-handoff";
import { awsRegions } from "../lib/installation-selection";

type Profile = { id: number; login: string };
type Workspace = {
  account: { revision: number; use: "commercial" | "noncommercial" | null };
};
class ExistingInstallation extends Error {
  constructor(
    readonly id: string,
    message: string,
  ) {
    super(message);
  }
}
async function request(path: string, value?: unknown) {
  const response = await fetch(path, {
    method: value === undefined ? "GET" : "POST",
    credentials: "same-origin",
    cache: "no-store",
    ...(value === undefined
      ? {}
      : {
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(value),
        }),
  });
  if (path === "/api/account/install" && response.status === 409) {
    const error = await response
      .clone()
      .json()
      .catch(() => null);
    if (
      error?.error === "installation_exists" &&
      typeof error.installation_id === "string" &&
      /^[a-f\d-]{36}$/i.test(error.installation_id)
    )
      throw new ExistingInstallation(error.installation_id, error.message);
  }
  return readJSONResponse(
    response,
    "Installation could not be prepared. Refresh this page and retry.",
    (value) => {
      if (path === "/api/account/install")
        return (
          typeof value.installation_id === "string" &&
          /^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i.test(
            value.installation_id,
          ) &&
          typeof value.token === "string" &&
          /^[A-Za-z0-9_-]{43}$/.test(value.token) &&
          typeof value.template_url === "string" &&
          /^[a-f0-9]{64}$/.test(value.release_id) &&
          /^[a-f0-9]{64}$/.test(value.worker_sha256) &&
          /^[a-f0-9]{64}$/.test(value.bundle_sha256)
        );
      if (path === "/api/account/installations")
        return Array.isArray(value.installations);
      if (path.endsWith("/administrator"))
        return (
          Number.isSafeInteger(value.id) &&
          value.id > 0 &&
          typeof value.login === "string"
        );
      return value.account && Number.isSafeInteger(value.account.revision);
    },
  );
}
function secret() {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  return btoa(String.fromCharCode(...bytes))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}
export default function InstallationIntro({
  initialPurpose = "",
  installationId,
  continueSetup = false,
}: {
  initialPurpose?: string;
  installationId?: string;
  continueSetup?: boolean;
}) {
  const [workspace, setWorkspace] = useState<Workspace | null>(null),
    [signIn, setSignIn] = useState(false),
    [error, setError] = useState(""),
    [lookupError, setLookupError] = useState(""),
    [installError, setInstallError] = useState(""),
    [existingId, setExistingId] = useState(""),
    [pending, setPending] = useState<"lookup" | "install" | null>(null);
  const [purpose, setPurpose] = useState(initialPurpose),
    [declared, setDeclared] = useState(false);
  const [login, setLogin] = useState(""),
    [profile, setProfile] = useState<Profile | null>(null),
    [confirmed, setConfirmed] = useState(false),
    [region, setRegion] = useState("us-east-1"),
    [awsSignIn, setAWSSignIn] = useState("console"),
    [ssoPortal, setSSOPortal] = useState(""),
    [awsAccountId, setAWSAccountId] = useState(""),
    [accountTouched, setAccountTouched] = useState(false),
    [installerInterface, setInstallerInterface] = useState(4);
  const [savedInstallation, setSavedInstallation] =
      useState<ContinuingInstallation | null>(null),
    [continuing, setContinuing] = useState(continueSetup),
    [handoffURL, setHandoffURL] = useState(""),
    [wizardStep, setWizardStep] = useState<0 | WizardStep>(0),
    [popupBlocked, setPopupBlocked] = useState(false),
    [approvalExpired, setApprovalExpired] = useState(false);
  const busy = pending !== null;
  const returnParameters = new URLSearchParams();
  if (installationId) returnParameters.set("installation", installationId);
  else if (["commercial", "noncommercial"].includes(initialPurpose))
    returnParameters.set("purpose", initialPurpose);
  if (continueSetup) returnParameters.set("step", "continue");
  const signInReturn =
    "/install" + (returnParameters.size ? `?${returnParameters}` : "");
  useEffect(() => {
    let current = true;
    fetch("/api/account", { credentials: "same-origin", cache: "no-store" })
      .then(async (response) => {
        if (response.status === 401) {
          if (current) setSignIn(true);
          return;
        }
        const value = await response.json();
        if (
          !response.ok ||
          !value.account ||
          !Number.isSafeInteger(value.account.revision)
        )
          throw new Error(
            "Your MAR account could not be loaded. Refresh to retry.",
          );
        if (installationId) {
          const saved = await request("/api/account/installations");
          const installation = saved.installations.find(
            (item: { id: string }) => item.id === installationId,
          );
          if (
            !installation ||
            (!continueSetup && installation.status !== "unlinked") ||
            (!continueSetup &&
              !["commercial", "noncommercial"].includes(installation.use))
          )
            throw new Error(
              "This installation could not be opened from this link.",
            );
          if (current) {
            setSavedInstallation(installation);
            if (installation.selection) {
              setProfile(installation.selection.administrator);
              setLogin(installation.selection.administrator.login);
              setRegion(installation.selection.region);
              setAWSAccountId(installation.selection.awsAccountId ?? "");
            }
            setInstallerInterface(installation.installer_interface ?? 1);
            setPurpose(installation.use);
            setDeclared(true);
            // Only the tab that launched AWS holds its setup token; others use
            // the existing continuation and recovery page.
            const launch = readLaunch(installation.id);
            if (
              continueSetup &&
              launch &&
              (installation.installer_interface ?? 1) >= 4 &&
              ["unlinked", "pending"].includes(installation.status)
            ) {
              setAWSAccountId(launch.accountId);
              setRegion(launch.region);
              setLogin(launch.admin);
              setAWSSignIn(launch.mode);
              // Reopen the same approval after reload; never issue another grant.
              const approval = savedApproval(installation.id, launch);
              if (approval && "url" in approval) {
                setHandoffURL(approval.url);
                setPopupBlocked(Boolean(launch.blocked));
                // The validated SSO approval names the portal the guide shows.
                if (launch.mode === "sso")
                  setSSOPortal(new URL(approval.url).origin);
              } else setApprovalExpired(Boolean(approval));
              setWizardStep(launch.step);
            }
          }
        }
        if (current) setWorkspace(value);
      })
      .catch((error) => {
        if (current) setError(error.message);
      });
    return () => {
      current = false;
    };
  }, [installationId, continueSetup]);
  async function lookup(event: React.FormEvent) {
    event.preventDefault();
    if (busy) return;
    setPending("lookup");
    setLookupError("");
    setProfile(null);
    setConfirmed(false);
    try {
      const value = await request("/api/account/install/administrator", {
        login: login.trim().replace(/^@/, ""),
      });
      if (
        !Number.isSafeInteger(value.id) ||
        value.id <= 0 ||
        typeof value.login !== "string"
      )
        throw new Error("GitHub returned an invalid profile.");
      setProfile(value);
    } catch (error) {
      setLookupError(
        error instanceof Error ? error.message : "GitHub lookup failed.",
      );
    } finally {
      setPending(null);
    }
  }
  const ready =
    workspace &&
    profile &&
    confirmed &&
    purpose &&
    (purpose !== "noncommercial" || declared);
  const accountInput = useRef<HTMLInputElement>(null);
  const account = awsAccountId.trim();
  // Live feedback: characters a 12-digit ID can never contain show at once; an
  // incomplete ID shows once the field is left. Empty fields wait for Continue.
  const accountError =
    account &&
    !/^\d{12}$/.test(account) &&
    (accountTouched || /\D|\d{13}/.test(account))
      ? "Enter the 12-digit AWS account ID."
      : "";
  // Validate before reserving an installation or issuing download access.
  function destination() {
    const sso =
      awsSignIn === "sso" ? parseAWSSSO(ssoPortal, awsAccountId) : null;
    if (
      (!installationId || installerInterface >= 4 || awsAccountId.trim()) &&
      !/^\d{12}$/.test(awsAccountId.trim())
    )
      throw new Error("Enter the 12-digit AWS account ID.");
    return sso;
  }
  function review() {
    if (busy || !ready) return;
    setInstallError("");
    setExistingId("");
    setAccountTouched(true);
    if (account && !/^\d{12}$/.test(account)) {
      accountInput.current?.focus();
      return;
    }
    try {
      destination();
      setWizardStep(2);
    } catch (error) {
      setInstallError(
        error instanceof Error ? error.message : "Check your AWS details.",
      );
    }
  }
  async function install() {
    if (busy || !ready || !profile) return;
    setPending("install");
    setInstallError("");
    setExistingId("");
    let awsTab: Window | null = null;
    try {
      const sso = destination();
      // Reserve the tab during the click, before awaiting the server. A blocked
      // popup is handled by the explicit link on the continuation page.
      awsTab = window.open("about:blank", "_blank");
      if (awsTab) awsTab.opener = null;
      const release = await request("/api/account/install", {
        use: purpose,
        confirmed: true,
        ...(installationId ? { installation_id: installationId } : {}),
        admin_id: profile.id,
        region,
        ...(awsAccountId.trim() ? { aws_account_id: awsAccountId.trim() } : {}),
      });
      // Saved installations keep their original template contract on retry.
      let stackName: string;
      const legacy: Record<string, string> = {};
      switch (release.installer_interface ?? 1) {
        case 1:
          stackName = "MarBrowserSetup";
          legacy.param_AdminLogin = profile.login;
          break;
        case 2:
        case 3:
        case 4:
          stackName = "MultiAgentReviewerSetup";
          break;
        default:
          throw new Error(
            "The installation interface is unsupported. Refresh and retry.",
          );
      }
      const setupToken = secret();
      const parameters = new URLSearchParams({
        templateURL: release.template_url,
        stackName,
        param_DownloadToken: release.token,
        param_InstallationID: release.installation_id,
        param_ReleaseID: release.release_id,
        param_WorkerSHA256: release.worker_sha256,
        param_BundleSHA256: release.bundle_sha256,
        param_AdminID: String(profile.id),
        param_SetupToken: setupToken,
        ...(release.installer_interface === 4
          ? { param_ExpectedAWSAccount: awsAccountId.trim() }
          : {}),
        ...legacy,
      });
      // The server stores validated display selections; setup/download tokens
      // remain scoped authorizations and never enter installation display data.
      const target = `https://${region}.console.aws.amazon.com/cloudformation/home?region=${region}#/stacks/create/review?${parameters}`;
      const handoff = sso ? awsSSOConsoleURL(sso, target) : target;
      setHandoffURL(handoff);
      setSavedInstallation({
        id: release.installation_id,
        status: "unlinked",
        installer_interface: release.installer_interface ?? 1,
        created_at: savedInstallation?.created_at ?? release.created_at,
        selection: release.selection ?? savedInstallation?.selection,
      });
      if ((release.installer_interface ?? 1) >= 4) {
        // This tab alone keeps the setup token that opens the encrypted
        // handoff MAR relays when AWS finishes; see lib/setup-handoff.ts.
        saveLaunch(release.installation_id, {
          release: release.release_id,
          region,
          token: setupToken,
          step: 3,
          accountId: awsAccountId.trim(),
          admin: profile.login,
          mode: awsSignIn === "sso" ? "sso" : "console",
          approval: handoff,
          approvedAt: Date.now(),
          blocked: !awsTab || awsTab.closed,
        });
        setPopupBlocked(!awsTab || awsTab.closed);
        setWizardStep(3);
      } else {
        // Pinned older releases keep the existing continuation page.
        setWizardStep(0);
        setContinuing(true);
      }
      history.replaceState(
        null,
        "",
        `/install?installation=${release.installation_id}&step=continue`,
      );
      if (awsTab && !awsTab.closed) awsTab.location.replace(handoff);
    } catch (error) {
      awsTab?.close();
      if (error instanceof ExistingInstallation) setExistingId(error.id);
      setInstallError(
        error instanceof Error
          ? error.message
          : "Installation could not be started.",
      );
    } finally {
      setPending(null);
    }
  }
  const failure = installError && (
    <div className="install-request-error" role="alert">
      <p>{installError}</p>
      {existingId && (
        <>
          <a
            className="button"
            href={`/install?installation=${existingId}&step=continue`}
          >
            Continue existing installation
          </a>
          <p>
            <a href={`/install?installation=${existingId}`}>
              Review repair and recovery options
            </a>
          </p>
        </>
      )}
    </div>
  );
  if (wizardStep && workspace)
    return (
      <InstallationWizard
        step={wizardStep}
        onEdit={() => setWizardStep(0)}
        onOpenAWS={install}
        pending={pending === "install"}
        error={failure}
        handoffURL={handoffURL}
        popupBlocked={popupBlocked}
        approvalExpired={approvalExpired}
        onReopen={() => {
          setPopupBlocked(false);
          const launch = savedInstallation && readLaunch(savedInstallation.id);
          if (launch)
            saveLaunch(savedInstallation!.id, { ...launch, blocked: false });
        }}
        installation={savedInstallation ?? undefined}
        context={{
          accountId: awsAccountId.trim(),
          region,
          admin: profile?.login ?? login,
          mode: awsSignIn === "sso" ? "sso" : "console",
          portalHost:
            awsSignIn === "sso"
              ? (() => {
                  try {
                    return new URL(ssoPortal.trim()).host;
                  } catch {
                    return undefined;
                  }
                })()
              : undefined,
        }}
      />
    );
  if (continuing && savedInstallation && workspace)
    return (
      <InstallationContinue
        installation={savedInstallation}
        handoffURL={handoffURL}
      />
    );
  return (
    <section className="setup installation-setup">
      <OnboardingHeader />
      <h1>Make a home for your reviewers.</h1>
      <p className="lead">
        Approve installation in your AWS account. Then connect GitHub and your
        reviewer subscriptions in your private dashboard.
      </p>
      {error && (
        <div className="notice" role="alert">
          <p>{error}</p>
          <p>
            Choose the setup you want to continue from your{" "}
            <a href="/account#installations">saved installations</a>.
          </p>
          <div className="installation-console-actions">
            <a className="button" href="/account#installations">
              View installations
            </a>
          </div>
        </div>
      )}
      {signIn ? (
        <div className="notice">
          <h2>Sign in to get started</h2>
          <p>
            Use your existing MAR account to authorize a private installation
            download. We record the account, release and download-request time;
            this does not start your trial.
          </p>
          <a
            className="button"
            href={`/sign-in?${new URLSearchParams({ redirect_url: signInReturn })}`}
          >
            Sign in and continue
          </a>
        </div>
      ) : !workspace ? (
        !error && <p role="status">Loading your account…</p>
      ) : (
        <div className="install-grid">
          <div className="requirements">
            {installationId ? (
              <>
                <p className="notice">
                  Retrying your saved{" "}
                  {purpose === "commercial" ? "commercial" : "non-commercial"}{" "}
                  installation. Its identity and use declaration are retained.{" "}
                  <a href="/account#installations">Manage installations</a>
                </p>
                <p className="install-aws-note">
                  Before retrying, check the setup stack in AWS CloudFormation.
                  If MultiAgentReviewerSetup (MarBrowserSetup for an older
                  installation) is ROLLBACK_COMPLETE, delete only that failed
                  setup stack, then continue below. Keep a successful setup
                  stack and use its setup-link renewal steps instead. Existing
                  application and storage stacks are retained.
                </p>
                {installerInterface >= 3 && (
                  <p>
                    Open ContinueSetup in your retained AWS stack for progress,
                    Resume and fresh download renewal. Do not use Continue to
                    AWS to recreate an existing control stack. If 24-hour setup
                    access expired, the AWS-authorized workflow renewal below
                    restores access even before downloads are cached; reopen
                    ContinueSetup after the renewal task runs, even if bootstrap
                    then pauses for download renewal.
                  </p>
                )}
                {installerInterface >= 3 ? (
                  <details id="setup-link-renewal">
                    <summary>Renew an expired setup link in AWS</summary>
                    <p>
                      Keep the retained setup stack, administrator and release.
                      Confirm no installation workflow execution is running,
                      then open the stack&apos;s Workflow output and start the
                      existing MultiAgentReviewerInstaller workflow with this
                      non-secret input:
                    </p>
                    <pre>
                      <code>
                        {JSON.stringify(
                          {
                            env: [
                              {
                                Name: "MAR_CFN_REQUEST_ID",
                                Value: "setup-link-renewal",
                                Type: "PLAINTEXT",
                              },
                            ],
                          },
                          null,
                          2,
                        )}
                      </code>
                    </pre>
                    <p>
                      Reopen ContinueSetup after the Prepare task runs,
                      including if the execution then pauses for download
                      renewal. This restores setup access for 24 hours even
                      before a release is cached. Renew download access
                      separately if needed; no stack recreation or configuration
                      change is required.
                    </p>
                  </details>
                ) : (
                  <details id="setup-link-renewal">
                    <summary>Renew an expired setup link in AWS</summary>
                    <p>
                      Use these steps only after the initial AWS setup stack is
                      CREATE_COMPLETE or UPDATE_COMPLETE. Interfaces 1 and 2
                      also require a cached release. A retained cache alone does
                      not prove the stack succeeded. Confirm no installation
                      workflow execution is running. Keep the existing stack,
                      its original administrator and release.
                    </p>
                    <p>
                      If initial setup failed, even after caching the release,
                      inspect the workflow and build logs and correct the
                      failure. If the setup stack is ROLLBACK_COMPLETE, delete
                      only that rolled-back setup stack, then choose Retry
                      installation on your saved installation in MAR for fresh
                      download authorization. Keep a successful setup stack and
                      the separate application and storage stacks.
                    </p>
                    <p>
                      For a successful setup stack, open its Workflow output,
                      select MultiAgentReviewerInstaller in Step Functions
                      (MarBrowserInstaller for an earlier installation), and
                      choose Start execution with this non-secret input:
                    </p>
                    <pre
                      style={{
                        whiteSpace: "pre-wrap",
                        overflowWrap: "anywhere",
                      }}
                    >
                      <code>
                        {JSON.stringify(
                          {
                            env: [
                              {
                                Name: "MAR_CFN_REQUEST_ID",
                                Value: "setup-link-renewal",
                                Type: "PLAINTEXT",
                              },
                            ],
                          },
                          null,
                          2,
                        )}
                      </code>
                    </pre>
                    <p>
                      After the execution succeeds, reopen ContinueSetup in your
                      existing stack&apos;s Outputs. This renews setup access
                      for another 24 hours using the release cached in your AWS
                      account. It preserves GitHub, credentials and setup
                      progress. For a successful setup stack, renew access here
                      instead of using Continue to AWS to create another stack.
                    </p>
                  </details>
                )}
              </>
            ) : (
              <fieldset className="installation-use">
                <legend>How will you use this installation?</legend>
                <label className="choice">
                  <input
                    type="radio"
                    name="purpose"
                    value="noncommercial"
                    checked={purpose === "noncommercial"}
                    onChange={() => {
                      setPurpose("noncommercial");
                      setDeclared(false);
                    }}
                  />
                  <span className="choice-content">
                    <strong>Non-commercial use</strong>
                    <span className="detail">
                      Only for non-commercial projects.
                    </span>
                  </span>
                  <span className="choice-price">Free</span>
                </label>
                <label className="choice">
                  <input
                    type="radio"
                    name="purpose"
                    value="commercial"
                    checked={purpose === "commercial"}
                    onChange={() => {
                      setPurpose("commercial");
                      setDeclared(false);
                    }}
                  />
                  <span className="choice-content">
                    <strong>Commercial use</strong>
                    <span className="detail">
                      Includes installations with a mix of commercial and
                      personal projects.
                    </span>
                  </span>
                  <span className="choice-price">
                    $5 / GitHub account / month
                  </span>
                </label>
                {purpose === "noncommercial" && (
                  <label className="confirm">
                    <input
                      type="checkbox"
                      checked={declared}
                      onChange={(event) => setDeclared(event.target.checked)}
                    />
                    <span>
                      I confirm this installation will be used only for
                      non-commercial purposes.
                    </span>
                  </label>
                )}
                {purpose === "commercial" && (
                  <p className="quiet-note">
                    14-day trial from your first commercial review, then a paid
                    license is required. No card required to try MAR. Each
                    GitHub account is licensed once across your commercial
                    installations.
                  </p>
                )}
              </fieldset>
            )}
            <section
              className="install-section"
              aria-labelledby="installation-admin-title"
            >
              <h2 id="installation-admin-title">
                {installationId
                  ? "Confirm your original installation administrator"
                  : "Choose your installation administrator"}
              </h2>
              {installationId && (
                <p>
                  Use the GitHub account originally approved in AWS. Check the
                  GitHub administrator user ID (AdminID) in your setup
                  stack&apos;s Parameters tab and compare it with the account ID
                  shown below. AWS rejects a different account to protect
                  existing setup.
                </p>
              )}
              <p>
                This GitHub account will own the dashboard. You can sign into
                the MAR website using Google or email; GitHub verifies dashboard
                administration separately.
              </p>
              <form onSubmit={lookup}>
                <label htmlFor="installation-admin">GitHub username</label>
                <div className="install-lookup-row">
                  <input
                    id="installation-admin"
                    disabled={busy}
                    value={login}
                    maxLength={39}
                    autoComplete="off"
                    aria-invalid={lookupError ? true : undefined}
                    aria-describedby={
                      lookupError ? "installation-lookup-error" : undefined
                    }
                    required
                    onChange={(event) => {
                      setLogin(event.target.value);
                      setLookupError("");
                      setProfile(null);
                      setConfirmed(false);
                    }}
                  />
                  <button
                    className="button"
                    disabled={busy || !login.trim()}
                    aria-busy={pending === "lookup"}
                  >
                    {pending === "lookup" ? "Looking up…" : "Look up account"}
                  </button>
                </div>
                {lookupError && (
                  <p
                    className="install-request-error"
                    id="installation-lookup-error"
                    role="alert"
                  >
                    {lookupError}
                  </p>
                )}
              </form>
              {profile && (
                <div className="notice install-admin-confirmation">
                  <p>
                    <a
                      href={`https://github.com/${profile.login}`}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      @{profile.login}
                    </a>
                  </p>
                  {installationId && (
                    <p>
                      GitHub account ID: <code>{profile.id}</code>
                    </p>
                  )}
                  <label className="confirm">
                    <input
                      type="checkbox"
                      checked={confirmed}
                      onChange={(event) => setConfirmed(event.target.checked)}
                    />
                    <span>
                      {installationId
                        ? "This is the GitHub account originally approved for this AWS setup."
                        : "This is the GitHub account that will administer my installation."}
                    </span>
                  </label>
                </div>
              )}
            </section>
            <section
              className="install-section"
              aria-labelledby="installation-aws-title"
            >
              <h2 id="installation-aws-title">Review your AWS destination</h2>
              <div className="install-field">
                <label htmlFor="installation-aws-sign-in">
                  AWS sign-in method
                </label>
                <select
                  id="installation-aws-sign-in"
                  value={awsSignIn}
                  disabled={busy}
                  onChange={(event) => {
                    setAWSSignIn(event.target.value);
                    setInstallError("");
                  }}
                >
                  <option value="console">AWS console</option>
                  <option value="sso">AWS IAM Identity Center (SSO)</option>
                </select>
              </div>
              {awsSignIn === "sso" && (
                <>
                  <div className="install-field" style={{ maxWidth: "none" }}>
                    <label htmlFor="installation-sso-portal">
                      AWS SSO portal URL
                    </label>
                    <input
                      id="installation-sso-portal"
                      type="url"
                      autoComplete="off"
                      maxLength={2048}
                      placeholder="https://your-company.awsapps.com/start"
                      value={ssoPortal}
                      disabled={busy}
                      onChange={(event) => {
                        setSSOPortal(event.target.value);
                        setInstallError("");
                      }}
                    />
                  </div>
                  <p className="install-aws-note">
                    Sign in through your AWS portal and choose a role with
                    installation permissions. AWS then opens this installation
                    in the account below. Your portal URL stays in this browser.
                  </p>
                </>
              )}
              <div className="install-field-row">
                <div className="install-field">
                  <label htmlFor="installation-aws-account">
                    AWS account ID
                  </label>
                  <input
                    id="installation-aws-account"
                    ref={accountInput}
                    inputMode="numeric"
                    autoComplete="off"
                    placeholder="123456789012"
                    value={awsAccountId}
                    disabled={busy}
                    aria-invalid={accountError ? true : undefined}
                    aria-describedby={
                      accountError
                        ? "installation-aws-account-error"
                        : undefined
                    }
                    onBlur={() => setAccountTouched(true)}
                    onChange={(event) => {
                      setAWSAccountId(event.target.value);
                      setInstallError("");
                    }}
                  />
                  {/* The invisible copy reserves the message's wrapping height;
                      the always-present alert receives the text, so it is
                      announced and live validation never moves the form. */}
                  <p className="install-request-error install-field-error">
                    <span aria-hidden="true">
                      Enter the 12-digit AWS account ID.
                    </span>
                    <span id="installation-aws-account-error" role="alert">
                      {accountError}
                    </span>
                  </p>
                </div>
                <div className="install-field">
                  <label htmlFor="installation-region">AWS region</label>
                  <select
                    id="installation-region"
                    value={region}
                    onChange={(event) => setRegion(event.target.value)}
                  >
                    {awsRegions.map((value) => (
                      <option key={value}>{value}</option>
                    ))}
                  </select>
                </div>
              </div>
              <p className="install-aws-note">
                MAR supports one installation per AWS account across all
                regions. If you already started setup in this account, continue
                or repair that saved installation. You can manage separate AWS
                accounts from the same MAR account.
              </p>
              <p className="install-aws-note">
                In AWS, check the signed-in account, review the resources and
                permissions, and approve the stack. We never request your AWS
                access keys or a role in your account.
              </p>
              {/* Expiry and recovery mechanics apply to a saved retry. */}
              {installationId &&
                (installerInterface >= 3 ? (
                  <>
                    <p className="install-aws-note">
                      CloudFormation success means installation controls are
                      ready. Open ContinueSetup in the AWS stack Outputs for
                      automatic progress, scheduled retry timing and Resume. MAR
                      is installed only after the dashboard verifies completion.
                    </p>
                    <p className="install-aws-note">
                      Download authorization expires after{" "}
                      <strong>8 hours</strong>. If it expires, open
                      ContinueSetup and choose Renew download access. Confirm
                      the fresh temporary grant using your normal MAR sign-in;
                      AWS receives it privately and resumes the same
                      installation.
                    </p>
                    <p className="install-aws-note">
                      Setup access expires after <strong>24 hours</strong> from
                      control creation. Renew it through the AWS workflow when
                      no execution is running. Download renewal does not extend
                      setup access. Keep the existing stack, administrator,
                      release and completed configuration.
                    </p>
                  </>
                ) : (
                  <>
                    <p className="install-aws-note">
                      Download authorization expires <strong>8 hours</strong>{" "}
                      after Continue to AWS. If it expires before AWS downloads
                      the release, check whether a setup stack already exists.
                      If it is ROLLBACK_COMPLETE, delete only that rolled-back
                      setup stack (MultiAgentReviewerSetup, or MarBrowserSetup
                      for an older installation) first. Then open your{" "}
                      <a href="/account#installations">saved installation</a>{" "}
                      and choose Retry installation for fresh download
                      authorization. Keep a successful setup stack and the
                      separate application and storage stacks.
                    </p>
                    <p className="install-aws-note">
                      Initial GitHub setup authorization expires{" "}
                      <strong>24 hours</strong> after AWS creates it during
                      setup, before ContinueSetup becomes available. If it
                      expires after AWS setup completes, return to your saved
                      installation in MAR for setup-link renewal steps. For a
                      successful setup stack, use those steps instead of
                      creating another stack with Continue to AWS.
                    </p>
                  </>
                ))}

              <p className="install-aws-note">
                AWS usage is billed separately.{" "}
                <a href="#installation-costs">See AWS costs and requirements</a>
                .
              </p>
              <button
                className="button"
                disabled={busy || !ready}
                onClick={review}
              >
                Continue
              </button>
              {failure}
            </section>
          </div>
          <aside className="summary">
            <span className="mini-label">Your MAR plan</span>
            <h2>
              {purpose === "commercial"
                ? "Commercial"
                : purpose === "noncommercial"
                  ? "Non-commercial"
                  : "Choose installation use"}
            </h2>
            <div className="price">
              {purpose === "commercial"
                ? "$5 / GitHub account / month"
                : purpose === "noncommercial"
                  ? "Free"
                  : ""}
            </div>
            <p>
              {purpose === "commercial"
                ? "14-day trial, no card required. Installation does not start the clock."
                : purpose === "noncommercial"
                  ? "Full product, for non-commercial use only."
                  : "One MAR account can manage both commercial and non-commercial installations."}
            </p>
            <hr />
            <h3 id="installation-costs">AWS costs are separate</h3>
            <p>
              Installation uses temporary AWS build compute to import verified
              images and deploy MAR. Reviews and retained storage also incur AWS
              charges.
            </p>
            <p>
              MAR needs at least 10 available unreserved Lambda concurrency
              slots in the region. Background work can queue, and other account
              functions share this capacity. A quota increase is optional for
              better throughput. Insufficient capacity stops installation with
              an actionable error.
            </p>
            <h3>Next: Connect accounts</h3>
            <p>
              Create your customer-owned GitHub App, choose its repositories,
              then connect the providers used by your reviewers, normalization
              and combination agents.
            </p>
          </aside>
        </div>
      )}
    </section>
  );
}
