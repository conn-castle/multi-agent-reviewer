"use client";

import { useEffect, useRef, useState } from "react";
import InstallationProgress from "./InstallationProgress";
import {
  awsRegions,
  awsStackConsoleURL,
  setupStackName,
  type InstallationSelection,
} from "../lib/installation-selection";

export type ContinuingInstallation = {
  id: string;
  status: string;
  installer_interface?: number;
  created_at?: string | null;
  selection?: InstallationSelection | null;
};

export default function InstallationContinue({
  installation,
  handoffURL,
}: {
  installation: ContinuingInstallation;
  handoffURL?: string;
}) {
  const [region, setRegion] = useState(
    installation.selection?.region ?? "us-east-1",
  );
  const [progressKnown, setProgressKnown] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    heading.current?.focus();
  }, []);
  const selection = installation.selection;
  // Account linking begins in the AWS dashboard; later statuses point there.
  const settingUp = ["unlinked", "pending"].includes(installation.status);
  const stack = setupStackName(installation.installer_interface);
  const started =
    installation.created_at &&
    Number.isFinite(Date.parse(installation.created_at))
      ? new Date(installation.created_at).toLocaleDateString(undefined, {
          year: "numeric",
          month: "short",
          day: "numeric",
        })
      : null;
  // Region choice plus CloudFormation's stack list filtered to one stack.
  const consoleActions = (stackName: string, label: string) => (
    <div className="installation-console-actions">
      <label>
        AWS region
        <select
          value={region}
          onChange={(event) => setRegion(event.target.value)}
        >
          {awsRegions.map((value) => (
            <option key={value}>{value}</option>
          ))}
        </select>
      </label>
      <a
        className="button"
        href={awsStackConsoleURL(region, stackName)}
        target="_blank"
        rel="noopener noreferrer"
      >
        {label}
      </a>
    </div>
  );
  return (
    <section
      className="setup installation-continuation"
      aria-labelledby="continue-installation-title"
    >
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <span className="mini-label">Continue installation</span>
      <h1 id="continue-installation-title" tabIndex={-1} ref={heading}>
        {settingUp
          ? "Your next steps are in AWS."
          : "Manage this installation in AWS."}
      </h1>
      <p className="lead">
        {settingUp
          ? "Keep this page open while you approve the AWS stack and connect GitHub. You can return here from your installations at any time."
          : installation.status === "connected"
            ? "This installation is linked to your MAR account. Manage providers and review settings, or finish any remaining steps, in its AWS dashboard: open the MultiAgentReviewer stack’s Outputs and use ManagementUrl. This page never restarts deployment."
            : "Check this installation in AWS: open the MultiAgentReviewer stack’s Outputs and use ManagementUrl to manage it, reconnect your MAR account or finish any remaining steps. This page never restarts deployment."}
      </p>
      <dl className="installation-context">
        <div>
          <dt>Selected AWS account</dt>
          <dd>
            {selection?.awsAccountId ?? "Not recorded for this installation"}
          </dd>
        </div>
        <div>
          <dt>GitHub administrator</dt>
          <dd>
            {selection
              ? `@${selection.administrator.login}`
              : "Check AdminID in your AWS setup stack"}
          </dd>
        </div>
        <div>
          <dt>Started</dt>
          <dd>{started ?? "Date not recorded"}</dd>
        </div>
      </dl>
      <InstallationProgress
        installation={installation}
        onKnown={setProgressKnown}
      />
      {handoffURL && !progressKnown && (
        <div className="notice">
          <p>
            AWS opens in a new tab. If it did not open and you have not created
            the stack, reopen the same approval below. If setup has already
            started, use the existing stack and its Outputs instead.
          </p>
          <button
            className="button"
            type="button"
            onClick={() =>
              window.open(handoffURL, "_blank", "noopener,noreferrer")
            }
          >
            Open installation in AWS ↗
          </button>
        </div>
      )}
      <p className="quiet-note">
        One installation is supported per AWS account across all regions.
        Continue or repair this saved installation; creating another setup is
        not a repair.
      </p>
      {settingUp ? (
        <>
          <ol className="installation-next-steps">
            <li>
              <h2>
                {handoffURL
                  ? "Approve the setup stack"
                  : "Find your existing setup stack"}
              </h2>
              <p>
                {handoffURL ? (
                  <>
                    In AWS, review the account and permissions, then create{" "}
                    <strong>{stack}</strong>. The IAM warning is expected: MAR
                    needs roles to install resources in your account.
                  </>
                ) : (
                  <>
                    Open <strong>{stack}</strong> in the AWS account and region
                    where you began. Keep successful stacks and continue their
                    existing setup; opening this page does not restart
                    deployment.
                  </>
                )}
              </p>
            </li>
            <li>
              <h2>Wait only for the setup stack</h2>
              <p>
                Wait until <strong>{stack}</strong> shows{" "}
                <strong>CREATE_COMPLETE</strong> beside its name in the
                left-hand list. The MarAssets and MultiAgentReviewer stacks may
                not exist yet or may still be in progress; you do not need to
                wait for them. The Events tab is a history: earlier
                CREATE_IN_PROGRESS entries remain there after work finishes.
              </p>
              <div
                className="stack-completion-example"
                aria-label="Example of the completed setup stack"
              >
                <header>
                  <strong>Stacks (1)</strong>
                  <span aria-hidden="true">↻</span>
                </header>
                <div className="stack-example-filters" aria-hidden="true">
                  <span>⌕ {stack}</span>
                  <span>Active ▾</span>
                  <small>View nested</small>
                </div>
                <div className="stack-example-column">Stacks</div>
                <div className="stack-example-row selected">
                  <span className="stack-example-radio" aria-hidden="true">
                    ◉
                  </span>
                  <strong>{stack}</strong>
                  <span>✓ CREATE_COMPLETE</span>
                </div>
              </div>
              <p className="quiet-note">
                AWS CloudFormation example: the stack list filtered to the setup
                stack. Its completion means installation controls are ready, not
                that MAR is installed.
              </p>
            </li>
            <li>
              <h2>After CREATE_COMPLETE: open ContinueSetup</h2>
              <p>
                Open ContinueSetup as soon as <strong>{stack}</strong> is
                complete, while the rest of the installation continues. In the
                left-hand stack list, select <strong>{stack}</strong>. In its
                details pane, switch from Events to <strong>Outputs</strong>.
                Find the row whose key is <strong>ContinueSetup</strong> and
                open the link in its
                <strong> Value</strong> column.
              </p>
              <p>
                AWS stays on CloudFormation; it does not redirect you, and this
                page cannot open the link for you. Your protected installation
                page opens separately. It shows live progress and the action for
                each step, including a resume action if setup stops. When it
                offers GitHub setup, follow that action to connect GitHub.
              </p>
              {consoleActions(stack, "Find the setup stack in AWS ↗")}
              <p className="quiet-note">
                {selection?.awsAccountId
                  ? `Check that AWS is signed in to account ${selection.awsAccountId}.`
                  : "Use the AWS account and region where you started this installation."}{" "}
                Use ContinueSetup for detailed progress and recovery controls.
                Automatic updates on this page report installation stages; MAR
                has no AWS role or access to your resources.
              </p>
            </li>
            <li>
              <h2>Connect GitHub and finish installation</h2>
              <p>
                Create and install the GitHub App from your installation page,
                then sign in to your AWS dashboard with the approved GitHub
                administrator. Use its action to finish the AWS installation (
                <strong>Finish setup</strong>, or{" "}
                <strong>Complete installation</strong> on earlier releases).
                When AWS reports completion, follow the instructions in your
                dashboard to connect review providers and your MAR account.
              </p>
            </li>
          </ol>
          <section
            className="installation-stack-guide"
            aria-labelledby="stack-guide-title"
          >
            <h2 id="stack-guide-title">Why there are three stacks</h2>
            <dl>
              <div>
                <dt>MultiAgentReviewerSetup</dt>
                <dd>
                  The installer, protected progress and recovery controls.
                </dd>
              </div>
              <div>
                <dt>MarAssets</dt>
                <dd>
                  Private software images and deployment files kept in your AWS
                  account.
                </dd>
              </div>
              <div>
                <dt>MultiAgentReviewer</dt>
                <dd>
                  Your dashboard and webhook first, then the remaining review
                  infrastructure.
                </dd>
              </div>
            </dl>
          </section>
          <details className="installation-retry-help">
            <summary>Installation failed or access expired?</summary>
            <p>
              If AWS says MultiAgentReviewerInstallation already exists, this
              account already has installation controls. Return to its original
              setup stack and AWS region, using the MAR account where setup
              began. Keep the existing role and resources; creating another
              stack or choosing a different region does not repair the
              installation.
            </p>
            <p>
              Keep successful stacks and existing configuration. Open
              ContinueSetup for the recovery action and download renewal. Setup
              access lasts 24 hours; download access lasts 8 hours. Renewing
              downloads does not extend setup access.
            </p>
            <p>
              If the setup stack is ROLLBACK_COMPLETE, check that no work
              remains before removing only that failed setup stack. A retry
              keeps this installation’s original release and administrator.
            </p>
            <a
              className="button"
              href={`/install?installation=${installation.id}`}
            >
              Review retry and recovery options
            </a>
          </details>
        </>
      ) : (
        // Set-up installations are managed from their AWS dashboard; the
        // setup stack's 24-hour ContinueSetup link is for installation only.
        <ol className="installation-next-steps">
          <li>
            <h2>Open your AWS dashboard</h2>
            <p>
              Open <strong>MultiAgentReviewer</strong> in the AWS account and
              region where you installed MAR. In its details pane, choose{" "}
              <strong>Outputs</strong> and open the{" "}
              <strong>ManagementUrl</strong> value, then sign in with your
              approved GitHub administrator.
            </p>
            {consoleActions(
              "MultiAgentReviewer",
              "Find the MultiAgentReviewer stack in AWS ↗",
            )}
            <p className="quiet-note">
              {selection?.awsAccountId
                ? `Check that AWS is signed in to account ${selection.awsAccountId}.`
                : "Use the AWS account and region where you installed MAR."}{" "}
              MAR has no AWS role or access to your resources.
            </p>
          </li>
        </ol>
      )}
    </section>
  );
}
