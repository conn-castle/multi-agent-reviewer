"use client";

import { useEffect, useRef, useState } from "react";
import { fetchJSON, readJSONResponse } from "../lib/client-response";
import { awsSSOConsoleURL, parseAWSSSO } from "../lib/aws-sso";
import type { Installation as ContinuingInstallation } from "./Installations";
import InstallationAccess from "./InstallationAccess";
import InstallationWizard, { type WizardStep } from "./InstallationWizard";
import { isUUIDv4 } from "../lib/identifiers";
import { readLaunch, saveLaunch, savedApproval } from "../lib/setup-handoff";
import {
  awsRegions,
  isInstallationSelection,
} from "../lib/installation-selection";

type Profile = { id: number; login: string };
type Workspace = {
  account: { revision: number };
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
  const response = await fetchJSON(path, value);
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
          isUUIDv4(value.installation_id) &&
          typeof value.token === "string" &&
          /^[A-Za-z0-9_-]{43}$/.test(value.token) &&
          value.installer_interface === 5 &&
          Number.isSafeInteger(value.revision) &&
          value.revision >= 0 &&
          typeof value.created_at === "string" &&
          Number.isFinite(Date.parse(value.created_at)) &&
          isInstallationSelection(value.selection) &&
          typeof value.template_url === "string" &&
          /^[a-f0-9]{64}$/.test(value.release_id) &&
          /^[a-f0-9]{64}$/.test(value.worker_sha256) &&
          /^[a-f0-9]{64}$/.test(value.release_sha256)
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
  signedOut = false,
  initialPurpose = "",
  installationId,
  continueSetup = false,
}: {
  signedOut?: boolean;
  initialPurpose?: string;
  installationId?: string;
  continueSetup?: boolean;
}) {
  const [workspace, setWorkspace] = useState<Workspace | null>(null),
    [signIn, setSignIn] = useState(signedOut),
    [error, setError] = useState(""),
    [lookupError, setLookupError] = useState(""),
    [installError, setInstallError] = useState(""),
    [existingId, setExistingId] = useState(""),
    [pending, setPending] = useState<"lookup" | "install" | null>(null);
  const [purpose, setPurpose] = useState(initialPurpose),
    [declared, setDeclared] = useState(false);
  const [retryConfirmed, setRetryConfirmed] = useState(false);
  const [login, setLogin] = useState(""),
    [profile, setProfile] = useState<Profile | null>(null),
    [confirmed, setConfirmed] = useState(false),
    [region, setRegion] = useState("us-east-1"),
    [awsSignIn, setAWSSignIn] = useState("console"),
    [ssoPortal, setSSOPortal] = useState(""),
    [awsAccountId, setAWSAccountId] = useState(""),
    [accountTouched, setAccountTouched] = useState(false);
  const [savedInstallation, setSavedInstallation] =
      useState<ContinuingInstallation | null>(null),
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
    if (signedOut) return;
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
            (!continueSetup &&
              installation.status === "unlinked" &&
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
            setPurpose(installation.use);
            setDeclared(true);
            // Only the tab that launched AWS holds its setup token; others use
            // the existing continuation and recovery page.
            const launch = readLaunch(installation.id);
            if (continueSetup) setWizardStep(3);
            if (continueSetup && launch) {
              setAWSAccountId(launch.accountId);
              setRegion(launch.region);
              setLogin(launch.admin);
              setAWSSignIn(launch.mode);
              // Reopen the same approval after reload; never issue another grant.
              const approval = savedApproval(installation.id, launch);
              if (approval && "url" in approval) {
                setHandoffURL(approval.url);
                setPopupBlocked(Boolean(launch.blocked));
              } else setApprovalExpired(Boolean(approval));
              if (
                launch.mode === "sso" &&
                typeof launch.portalUrl === "string"
              ) {
                try {
                  setSSOPortal(
                    parseAWSSSO(launch.portalUrl, launch.accountId).portal,
                  );
                } catch {
                  setSSOPortal("");
                }
              } else {
                setSSOPortal("");
              }
              setWizardStep(launch.step);
            } else {
              setSSOPortal("");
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
  }, [installationId, continueSetup, signedOut]);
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
    (purpose !== "noncommercial" || declared) &&
    (!installationId || retryConfirmed);
  const accountInput = useRef<HTMLInputElement>(null);
  const account = awsAccountId.trim();
  // Live feedback: characters a 12-digit ID can never contain show at once; an
  // incomplete ID shows once the field is left. Empty fields wait for Continue.
  const accountError =
    !/^\d{12}$/.test(account) && (accountTouched || /\D|\d{13}/.test(account))
      ? "Enter the 12-digit AWS account ID."
      : "";
  // Validate before reserving an installation or issuing download access.
  function destination() {
    const sso =
      awsSignIn === "sso" ? parseAWSSSO(ssoPortal, awsAccountId) : null;
    if (!/^\d{12}$/.test(awsAccountId.trim()))
      throw new Error("Enter the 12-digit AWS account ID.");
    return sso;
  }
  function review() {
    if (busy || !ready) return;
    setInstallError("");
    setExistingId("");
    setAccountTouched(true);
    if (!/^\d{12}$/.test(account)) {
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
      if (awsTab) {
        awsTab.opener = null;
        const page = awsTab.document;
        page.title = "Preparing AWS setup · MAR";
        // Without a viewport, phones lay this page out 980px wide.
        const viewport = page.createElement("meta");
        viewport.name = "viewport";
        viewport.content = "width=device-width,initial-scale=1";
        page.head.append(viewport);
        const heading = page.createElement("h1");
        heading.style.cssText =
          "display:flex;align-items:center;gap:14px;margin:0 0 16px;font-size:clamp(26px,6vw,34px);line-height:1.25";
        const spinner = page.createElement("span");
        spinner.setAttribute("aria-hidden", "true");
        spinner.style.cssText =
          "flex:none;width:22px;height:22px;box-sizing:border-box;border:2px solid #dfd4c1;border-top-color:#923f30;border-radius:50%";
        if (!awsTab.matchMedia("(prefers-reduced-motion: reduce)").matches)
          spinner.animate(
            [{ transform: "rotate(0deg)" }, { transform: "rotate(360deg)" }],
            { duration: 1000, iterations: Infinity },
          );
        heading.append(spinner, "Preparing your AWS setup…");
        const note = page.createElement("p");
        note.style.cssText = "margin:0";
        note.textContent =
          "MAR is saving your setup. AWS sign-in will open here shortly. Your installation stays open in the original tab.";
        page.body.style.cssText =
          "margin:0;padding:15vh clamp(20px,10vw,96px);background:#faf9f6;color:#292d26;font:18px/1.6 system-ui,sans-serif;max-width:720px;overflow-wrap:anywhere";
        page.body.append(heading, note);
      }
      const release = await request("/api/account/install", {
        use: purpose,
        confirmed: true,
        ...(installationId ? { installation_id: installationId } : {}),
        admin_id: profile.id,
        region,
        ...(awsAccountId.trim() ? { aws_account_id: awsAccountId.trim() } : {}),
      });
      const setupToken = secret();
      const parameters = new URLSearchParams({
        templateURL: release.template_url,
        stackName: "MultiAgentReviewerSetup",
        param_DownloadToken: release.token,
        param_InstallationID: release.installation_id,
        param_ReleaseID: release.release_id,
        param_WorkerSHA256: release.worker_sha256,
        param_ReleaseSHA256: release.release_sha256,
        param_AdminID: String(profile.id),
        param_SetupToken: setupToken,
        param_ExpectedAWSAccount: awsAccountId.trim(),
      });
      // The server stores validated display selections; setup/download tokens
      // remain scoped authorizations and never enter installation display data.
      const target = `https://${region}.console.aws.amazon.com/cloudformation/home?region=${region}#/stacks/create/review?${parameters}`;
      setHandoffURL(target);
      setSavedInstallation({
        id: release.installation_id,
        status: "unlinked",
        label: "",
        use: purpose as "commercial" | "noncommercial",
        revision: release.revision,
        aws_stage: null,
        created_at: release.created_at,
        selection: release.selection,
        cleanup_available: true,
      });
      {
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
          ...(sso ? { portalUrl: sso.portal } : {}),
          approval: target,
          approvedAt: Date.now(),
          blocked: !awsTab || awsTab.closed,
        });
        setPopupBlocked(!awsTab || awsTab.closed);
        setWizardStep(3);
      }
      history.replaceState(
        null,
        "",
        `/install?installation=${release.installation_id}&step=continue`,
      );
      if (awsTab && !awsTab.closed) awsTab.location.replace(target);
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
  if (
    workspace &&
    savedInstallation &&
    ((continueSetup &&
      (!savedInstallation.selection ||
        ["connected", "disconnected", "connection_incomplete"].includes(
          savedInstallation.status,
        ))) ||
      (!continueSetup &&
        (!savedInstallation.selection ||
          savedInstallation.status !== "unlinked")))
  )
    return (
      <InstallationAccess
        installation={savedInstallation}
        recovery={!continueSetup}
      />
    );
  if (wizardStep && workspace) {
    const validatedSSO =
      awsSignIn === "sso"
        ? (() => {
            try {
              return parseAWSSSO(ssoPortal, awsAccountId);
            } catch {
              return null;
            }
          })()
        : null;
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
          mode:
            continueSetup &&
            savedInstallation &&
            !readLaunch(savedInstallation.id)
              ? null
              : awsSignIn === "sso"
                ? "sso"
                : "console",
          portalHost: validatedSSO
            ? new URL(validatedSSO.portal).host
            : undefined,
          portalURL: validatedSSO ? awsSSOConsoleURL(validatedSSO) : undefined,
        }}
      />
    );
  }
  return (
    <section className="setup installation-setup">
      <a className="back" href={signIn ? "/" : "/account#installations"}>
        {signIn ? "← Back to home" : "← Your installations"}
      </a>
      <h1>Create an installation.</h1>
      <p className="lead">
        MAR runs in your AWS account. Choose where to install it, then we’ll
        walk you through AWS approval and connecting GitHub.
      </p>
      <p>
        {signIn ? (
          <a href="/docs/aws-setup">
            Choose and prepare your AWS account{" "}
            <span aria-hidden="true">→</span>
          </a>
        ) : (
          <a href="/docs/aws-setup" target="_blank" rel="noopener">
            Choose and prepare your AWS account{" "}
            <span aria-hidden="true">↗</span>
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        )}
      </p>
      {error && (
        <div className="notice" role="alert">
          <h2>We couldn’t open this setup</h2>
          <p>{error}</p>
          <a className="button" href="/account#installations">
            Your installations
          </a>
        </div>
      )}
      {signIn ? (
        <div className="install-signed-out-flow">
          <section
            className="install-prereqs"
            aria-labelledby="install-prereqs-title"
          >
            <div className="install-prereqs-header">
              <h2 id="install-prereqs-title">What you’ll need</h2>
              <span className="install-time-badge">About 15–30 min</span>
            </div>
            <ul className="install-prereq-list">
              <li>
                <strong>A dedicated AWS account</strong> — its 12-digit ID, a
                deployment Region, and permission to create CloudFormation
                stacks and IAM roles.
              </li>
              <li>
                <strong>A GitHub administrator</strong> — able to approve a
                private GitHub App on your personal account or organization.
              </li>
              <li>
                <strong>Your AI reviewer subscriptions</strong> — connect Codex,
                Claude, Antigravity, Grok, or Muse inside your AWS dashboard
                after setup.
              </li>
              <li>
                <strong>No card required</strong> — non-commercial use is free,
                and your 14-day commercial trial starts on your first real
                review.
              </li>
            </ul>
          </section>
          <div className="install-sign-in">
            <h2>First, sign in to MAR.</h2>
            <p>
              Your account keeps your setup progress, so you can leave and come
              back. Installation does not start your trial.
            </p>
            <a
              className="button"
              href={`/sign-in?${new URLSearchParams({ redirect_url: signInReturn })}`}
            >
              Sign in and continue <span aria-hidden="true">→</span>
            </a>
          </div>
        </div>
      ) : !workspace ? (
        !error && <p role="status">Loading your account…</p>
      ) : (
        !error && (
          <div className="install-grid">
            <div className="requirements">
              {installationId && (
                <div className="notice">
                  <h2>Retry this saved setup</h2>
                  <p>
                    Use this only if you haven’t created the AWS stack, or you
                    removed a failed setup stack. If setup is already running,{" "}
                    <a
                      href={`/install?installation=${installationId}&step=continue`}
                    >
                      return to its progress
                    </a>
                    .
                  </p>
                  <label className="confirm">
                    <input
                      type="checkbox"
                      checked={retryConfirmed}
                      onChange={(event) =>
                        setRetryConfirmed(event.target.checked)
                      }
                    />
                    <span>
                      I checked AWS: there is no running or successful
                      MultiAgentReviewerSetup stack.
                    </span>
                  </label>
                </div>
              )}
              <fieldset className="installation-use">
                <legend>How will you use MAR?</legend>
                {(
                  [
                    [
                      "noncommercial",
                      "Non-commercial use",
                      "Personal, hobby, charity, school, public research, or government use (PolyForm Noncommercial 1.0.0).",
                      "Free",
                    ],
                    [
                      "commercial",
                      "Commercial use",
                      "Commercial use outside PolyForm Noncommercial 1.0.0, including mixed commercial and non-commercial repos.",
                      "$5 / GitHub account / month",
                    ],
                  ] as const
                ).map(([value, label, detail, price]) => (
                  <label className="choice" key={value}>
                    <input
                      type="radio"
                      name="purpose"
                      value={value}
                      checked={purpose === value}
                      disabled={Boolean(installationId)}
                      onChange={() => {
                        setPurpose(value);
                        setDeclared(false);
                      }}
                    />
                    <span className="choice-content">
                      <strong>{label}</strong>
                      <span className="detail">{detail}</span>
                    </span>
                    <span className="choice-price">{price}</span>
                  </label>
                ))}
                {purpose === "noncommercial" && (
                  <label className="confirm">
                    <input
                      type="checkbox"
                      checked={declared}
                      onChange={(event) => setDeclared(event.target.checked)}
                    />
                    <span>
                      This installation will only be used for purposes permitted
                      by the{" "}
                      <a
                        href="https://github.com/conn-castle/multi-agent-reviewer/blob/main/LICENSE"
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        PolyForm Noncommercial License 1.0.0
                      </a>
                      .
                    </span>
                  </label>
                )}
              </fieldset>
              <section
                className="install-section"
                aria-labelledby="install-admin-title"
              >
                <h2 id="install-admin-title">Who will set up GitHub?</h2>
                <p>
                  This person will create MAR’s GitHub App and manage the
                  dashboard in AWS. Use a personal GitHub username.
                </p>
                <form onSubmit={lookup}>
                  <label htmlFor="installation-admin">GitHub username</label>
                  <div className="install-lookup-row">
                    <input
                      id="installation-admin"
                      value={login}
                      autoComplete="off"
                      autoCapitalize="none"
                      spellCheck={false}
                      disabled={busy || Boolean(installationId)}
                      placeholder="e.g. octocat"
                      onChange={(event) => {
                        setLogin(event.target.value);
                        setProfile(null);
                        setConfirmed(false);
                        setLookupError("");
                      }}
                    />
                    <button
                      className="button secondary"
                      disabled={busy || !login.trim()}
                      aria-busy={pending === "lookup"}
                    >
                      {pending === "lookup" ? "Looking up…" : "Look up account"}
                    </button>
                  </div>
                  {lookupError && (
                    <p className="install-request-error" role="alert">
                      {lookupError}
                    </p>
                  )}
                </form>
                {profile && (
                  <div className="install-admin-confirmation">
                    <a
                      href={`https://github.com/${profile.login}`}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      @{profile.login}
                      <span className="sr-only"> (opens in a new tab)</span>
                    </a>
                    <label className="confirm">
                      <input
                        type="checkbox"
                        checked={confirmed}
                        onChange={(event) => setConfirmed(event.target.checked)}
                      />
                      <span>
                        This is the GitHub account that will set up MAR.
                      </span>
                    </label>
                  </div>
                )}
              </section>
              <section
                className="install-section"
                aria-labelledby="install-aws-title"
              >
                <h2 id="install-aws-title">Where will MAR run?</h2>
                <p>
                  Use an AWS account where you can create CloudFormation stacks
                  and IAM roles. MAR never asks for your AWS access keys.
                </p>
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
                      placeholder="12-digit AWS account ID"
                      value={awsAccountId}
                      disabled={busy || Boolean(installationId)}
                      aria-invalid={Boolean(accountError)}
                      aria-describedby="installation-aws-account-help installation-aws-account-error"
                      onBlur={() => setAccountTouched(true)}
                      onChange={(event) => {
                        setAWSAccountId(event.target.value);
                        setInstallError("");
                      }}
                    />
                    <p
                      id="installation-aws-account-help"
                      className="quiet-note"
                    >
                      Find the 12-digit ID in the AWS account menu.
                    </p>
                    <p
                      id="installation-aws-account-error"
                      className="install-request-error install-field-error"
                      role="alert"
                    >
                      {accountError}
                    </p>
                  </div>
                  <div className="install-field">
                    <label htmlFor="installation-region">AWS region</label>
                    <select
                      id="installation-region"
                      value={region}
                      disabled={busy || Boolean(installationId)}
                      onChange={(event) => setRegion(event.target.value)}
                    >
                      {awsRegions.map((value) => (
                        <option key={value}>{value}</option>
                      ))}
                    </select>
                  </div>
                </div>
                <fieldset className="install-signin-methods">
                  <legend>How do you sign in to AWS?</legend>
                  <p className="quiet-note install-signin-help">
                    Not sure? If your company gives you an{" "}
                    <code>*.awsapps.com/start</code> sign-in page, choose AWS
                    access portal (SSO).
                  </p>
                  <div className="install-signin-grid">
                    <label
                      className={`signin-card${awsSignIn === "console" ? " selected" : ""}`}
                    >
                      <input
                        type="radio"
                        name="awsSignIn"
                        value="console"
                        checked={awsSignIn === "console"}
                        disabled={busy}
                        onChange={() => setAWSSignIn("console")}
                      />
                      <span className="signin-card-body">
                        <strong>AWS console (IAM user or root)</strong>
                        <span>
                          Sign in directly at the standard AWS console with an
                          IAM user or root credentials.
                        </span>
                      </span>
                    </label>
                    <label
                      className={`signin-card${awsSignIn === "sso" ? " selected" : ""}`}
                    >
                      <input
                        type="radio"
                        name="awsSignIn"
                        value="sso"
                        checked={awsSignIn === "sso"}
                        disabled={busy}
                        onChange={() => setAWSSignIn("sso")}
                      />
                      <span className="signin-card-body">
                        <strong>AWS access portal (SSO)</strong>
                        <span>
                          Sign in through AWS IAM Identity Center and pick your
                          account and deployment role.
                        </span>
                      </span>
                    </label>
                  </div>
                </fieldset>
                {awsSignIn === "sso" && (
                  <div className="install-field install-sso-portal-field">
                    <label htmlFor="installation-sso-portal">
                      AWS access portal URL
                    </label>
                    <input
                      id="installation-sso-portal"
                      type="url"
                      autoComplete="off"
                      placeholder="https://your-company.awsapps.com/start"
                      value={ssoPortal}
                      disabled={busy}
                      onChange={(event) => setSSOPortal(event.target.value)}
                    />
                    <p className="quiet-note">
                      Your company’s AWS IAM Identity Center sign-in page. This
                      URL stays in your browser.
                    </p>
                  </div>
                )}
                <p className="install-aws-note">
                  One MAR installation per AWS account. You can add other AWS
                  accounts from the same MAR account.
                </p>
                <button
                  className="button"
                  disabled={busy || !ready}
                  aria-describedby={
                    !ready && !busy ? "install-continue-reason" : undefined
                  }
                  onClick={review}
                >
                  Continue <span aria-hidden="true">→</span>
                </button>
                {!ready && !busy && (
                  <p id="install-continue-reason" className="disabled-hint">
                    {installationId && !retryConfirmed
                      ? "Confirm above that no setup stack is currently running in AWS."
                      : !purpose
                        ? "Choose commercial or non-commercial use above to continue."
                        : purpose === "noncommercial" && !declared
                          ? "Confirm the non-commercial declaration above to continue."
                          : !profile
                            ? "Look up your GitHub administrator account above to continue."
                            : "Confirm the GitHub administrator checkbox above to continue."}
                  </p>
                )}
                {failure}
                <p className="quiet-note">
                  Next, review the AWS instructions. Nothing is created in AWS
                  until you approve it there.
                </p>
              </section>
            </div>
            <aside className="summary" aria-label="Installation plan">
              <span className="mini-label">Your installation</span>
              <h2>
                {purpose === "commercial"
                  ? "Built for your work."
                  : purpose === "noncommercial"
                    ? "Built for your projects."
                    : "Your code. Your cloud."}
              </h2>
              <p className="price">
                {purpose === "commercial"
                  ? "$5 / GitHub account / month"
                  : purpose === "noncommercial"
                    ? "Free for non-commercial use"
                    : "Choose how you’ll use MAR"}
              </p>
              <p>
                {purpose === "commercial"
                  ? "14-day trial, no card required. Your first commercial review starts the clock."
                  : "Your code and reviewer credentials stay in your AWS account."}
              </p>
              <hr />
              <h3 id="installation-costs">AWS costs are separate</h3>
              <p>
                You pay AWS for installation, reviews and storage. MAR needs at
                least 10 available unreserved Lambda concurrency slots in the
                selected region.
              </p>
              <h3>You can come back later</h3>
              <p>
                Once you open AWS, this setup is saved under{" "}
                <a href="/account#installations">Your installations</a>.
                Continue from there if you close this tab.
              </p>
              <a
                href="/docs/install#approve-aws-setup"
                target="_blank"
                rel="noopener"
              >
                Installation help <span aria-hidden="true">↗</span>
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            </aside>
          </div>
        )
      )}
    </section>
  );
}
