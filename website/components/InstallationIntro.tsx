"use client";

import { useEffect, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
import { awsSSOConsoleURL, parseAWSSSO } from "../lib/aws-sso";

type Profile = { id: number; login: string };
type Workspace = {
  account: { revision: number; use: "commercial" | "noncommercial" | null };
};
const regions = [
  "us-east-1",
  "us-east-2",
  "us-west-2",
  "eu-west-1",
  "eu-central-1",
  "ap-south-1",
  "ap-southeast-2",
];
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
}: {
  initialPurpose?: string;
  installationId?: string;
}) {
  const [workspace, setWorkspace] = useState<Workspace | null>(null),
    [signIn, setSignIn] = useState(false),
    [error, setError] = useState(""),
    [lookupError, setLookupError] = useState(""),
    [installError, setInstallError] = useState(""),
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
    [started, setStarted] = useState(false);
  const busy = pending !== null;
  const returnParameters = new URLSearchParams();
  if (installationId) returnParameters.set("installation", installationId);
  else if (["commercial", "noncommercial"].includes(initialPurpose))
    returnParameters.set("purpose", initialPurpose);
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
            installation.status !== "unlinked" ||
            !["commercial", "noncommercial"].includes(installation.use)
          )
            throw new Error(
              "This installation cannot be restarted here. Open your saved installations to continue from its AWS dashboard.",
            );
          if (current) {
            setPurpose(installation.use);
            setDeclared(true);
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
  }, [installationId]);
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
  async function install() {
    if (
      busy ||
      !workspace ||
      !profile ||
      !confirmed ||
      !purpose ||
      (purpose === "noncommercial" && !declared)
    )
      return;
    setPending("install");
    setInstallError("");
    try {
      // Validate before reserving an installation or issuing download access.
      const sso =
        awsSignIn === "sso" ? parseAWSSSO(ssoPortal, awsAccountId) : null;
      const release = await request("/api/account/install", {
        use: purpose,
        confirmed: true,
        ...(installationId ? { installation_id: installationId } : {}),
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
          stackName = "MultiAgentReviewerSetup";
          break;
        default:
          throw new Error(
            "The installation interface is unsupported. Refresh and retry.",
          );
      }
      const parameters = new URLSearchParams({
        templateURL: release.template_url,
        stackName,
        param_DownloadToken: release.token,
        param_InstallationID: release.installation_id,
        param_ReleaseID: release.release_id,
        param_WorkerSHA256: release.worker_sha256,
        param_BundleSHA256: release.bundle_sha256,
        param_AdminID: String(profile.id),
        param_SetupToken: secret(),
        ...legacy,
      });
      // Account/administrator/AWS selections are added in the browser. The
      // vendor download service receives none of these installation parameters.
      const target = `https://${region}.console.aws.amazon.com/cloudformation/home?region=${region}#/stacks/create/review?${parameters}`;
      setStarted(true);
      history.replaceState(
        null,
        "",
        `/install?installation=${release.installation_id}`,
      );
      window.location.assign(sso ? awsSSOConsoleURL(sso, target) : target);
    } catch (error) {
      setInstallError(
        error instanceof Error
          ? error.message
          : "Installation could not be started.",
      );
    } finally {
      setPending(null);
    }
  }
  return (
    <section className="setup installation-setup">
      <a className="back" href="/">
        ← Back to home
      </a>
      <nav className="install-steps" aria-label="Setup steps">
        <strong>1 · Install in AWS</strong>
        <span>2 · Connect accounts</span>
        <span>3 · Try a review</span>
      </nav>
      <h1>Make a home for your reviewers.</h1>
      <p className="lead">
        Approve installation in your AWS account. Then connect GitHub and your
        reviewer subscriptions in your private dashboard.
      </p>
      {error && (
        <div className="notice" role="alert">
          {error}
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
                <details id="setup-link-renewal">
                  <summary>Renew an expired setup link in AWS</summary>
                  <p>
                    Use these steps only after the initial AWS setup stack is
                    CREATE_COMPLETE or UPDATE_COMPLETE and cached the release. A
                    retained cache alone does not prove the stack succeeded.
                    Confirm no installation workflow execution is running. Keep
                    the existing stack, its original administrator and release.
                  </p>
                  <p>
                    If initial setup failed, even after caching the release,
                    inspect the workflow and build logs and correct the failure.
                    If the setup stack is ROLLBACK_COMPLETE, delete only that
                    rolled-back setup stack, then choose Retry installation on
                    your saved installation in MAR for fresh download
                    authorization. Keep a successful setup stack and the
                    separate application and storage stacks.
                  </p>
                  <p>
                    For a successful setup stack, open its Workflow output,
                    select MultiAgentReviewerInstaller in Step Functions
                    (MarBrowserInstaller for an earlier installation), and
                    choose Start execution with this non-secret input:
                  </p>
                  <pre
                    style={{ whiteSpace: "pre-wrap", overflowWrap: "anywhere" }}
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
                    existing stack&apos;s Outputs. This renews setup access for
                    another 24 hours using the release cached in your AWS
                    account. It preserves GitHub, credentials and setup
                    progress. For a successful setup stack, renew access here
                    instead of using Continue to AWS to create another stack.
                  </p>
                </details>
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
                  <div className="install-field">
                    <label htmlFor="installation-aws-account">
                      AWS account ID
                    </label>
                    <input
                      id="installation-aws-account"
                      inputMode="numeric"
                      autoComplete="off"
                      placeholder="123456789012"
                      value={awsAccountId}
                      disabled={busy}
                      onChange={(event) => {
                        setAWSAccountId(event.target.value);
                        setInstallError("");
                      }}
                    />
                  </div>
                  <p className="install-aws-note">
                    Sign in through your AWS portal and choose a role with
                    installation permissions. AWS then opens this installation
                    in the account above. Your portal URL and account ID stay in
                    this browser.
                  </p>
                </>
              )}
              <div className="install-field">
                <label htmlFor="installation-region">AWS region</label>
                <select
                  id="installation-region"
                  value={region}
                  onChange={(event) => setRegion(event.target.value)}
                >
                  {regions.map((value) => (
                    <option key={value}>{value}</option>
                  ))}
                </select>
              </div>
              <p className="install-aws-note">
                In AWS, check the signed-in account, review the resources and
                permissions, and approve the stack. We never request your AWS
                access keys or a role in your account.
              </p>
              <p className="install-aws-note">
                Download authorization expires <strong>8 hours</strong> after
                Continue to AWS. If it expires before AWS downloads the release,
                check whether a setup stack already exists. If it is
                ROLLBACK_COMPLETE, delete only that rolled-back setup stack
                (MultiAgentReviewerSetup, or MarBrowserSetup for an older
                installation) first. Then open your{" "}
                <a href="/account#installations">saved installation</a> and
                choose Retry installation for fresh download authorization. Keep
                a successful setup stack and the separate application and
                storage stacks.
              </p>
              <p className="install-aws-note">
                Initial GitHub setup authorization expires{" "}
                <strong>24 hours</strong> after AWS creates it during setup,
                before ContinueSetup becomes available. If it expires after AWS
                setup completes, return to your saved installation in MAR for
                setup-link renewal steps. For a successful setup stack, use
                those steps instead of creating another stack with Continue to
                AWS.
              </p>

              <p className="install-aws-note">
                AWS usage is billed separately.{" "}
                <a href="#installation-costs">See AWS costs and requirements</a>
                .
              </p>
              <button
                className="button"
                disabled={
                  busy ||
                  !confirmed ||
                  !purpose ||
                  (purpose === "noncommercial" && !declared)
                }
                onClick={install}
              >
                {pending === "install"
                  ? "Preparing installation…"
                  : "Continue to AWS"}
              </button>
              {installError && (
                <p className="install-request-error" role="alert">
                  {installError}
                </p>
              )}
              {started && (
                <p role="status">
                  Continue in AWS. When the initial stack completes, open its
                  Outputs tab and choose the setup link to connect GitHub.
                </p>
              )}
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
