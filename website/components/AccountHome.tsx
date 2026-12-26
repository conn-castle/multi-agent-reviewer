"use client";

import { useState } from "react";
import {
  displayStatus,
  hasDashboard,
  type CommercialStatus,
  installationIdentity,
  InstallationLinks,
  type Installation,
} from "./Installations";

export default function AccountHome({
  installations,
  commercialStatus,
}: {
  commercialStatus: CommercialStatus;
  installations: Installation[];
}) {
  const [selectedId, setSelectedId] = useState(installations[0]?.id ?? "");
  const installation =
    installations.find((item) => item.id === selectedId) ?? installations[0];
  const unlinked = installation?.status === "unlinked";
  const installed =
    !!installation && (!unlinked || installation.aws_stage === "aws_complete");
  const action =
    installed && !unlinked ? "Continue in AWS" : "Continue installation";
  const connectionStatus = !installation
    ? "Not started"
    : unlinked
      ? installed
        ? "AWS setup complete · MAR connection unconfirmed"
        : "Awaiting AWS setup"
      : installation.status === "pending"
        ? "Connection pending"
        : installation.status === "disconnected"
          ? "MAR account disconnected"
          : "Connection incomplete";

  const choice =
    installations.length > 1 ? (
      <label className="setup-installation-choice">
        Installation
        <select
          value={installation.id}
          onChange={(event) => {
            setSelectedId(event.target.value);
          }}
        >
          {installations.map((item) => (
            <option key={item.id} value={item.id}>
              {installationIdentity(item)}
            </option>
          ))}
        </select>
      </label>
    ) : (
      installation && (
        <p className="setup-installation-name">
          {installationIdentity(installation)}
        </p>
      )
    );
  if (installation?.status === "connected") {
    const status = displayStatus(installation, commercialStatus);
    const linkLabel = hasDashboard(installation)
      ? "Open workspace"
      : "Open installation guide";
    return (
      <>
        <div className="page-heading">
          <h1>Home</h1>
        </div>
        <section className="setup-card" aria-labelledby="workspace-title">
          <div className="setup-intro">
            <span className="setup-eyebrow">MAR account connected</span>
            <h2 id="workspace-title">Your workspace</h2>
            <p>
              Manage repositories, review providers and review history in your
              AWS dashboard.
            </p>
            {choice}
            {status.status === "blocked" && (
              <div className="notice danger">
                <div>
                  <strong>{status.label}</strong>Commercial reviews are paused.{" "}
                  <a href="#billing">Check billing</a>
                </div>
              </div>
            )}
          </div>
          <div className="setup-next">
            <a className="home-existing-link" href="#installations">
              Manage installations
            </a>
            <div className="installation-actions">
              <InstallationLinks
                item={installation}
                className="primary"
                label={linkLabel}
                aria-label={linkLabel}
              />
            </div>
          </div>
        </section>
      </>
    );
  }
  return (
    <>
      <div className="page-heading">
        <div>
          <h1>Home</h1>
          <p>Your path to running MAR in your own AWS account.</p>
        </div>
      </div>
      <section className="setup-card" aria-labelledby="setup-title">
        <div className="setup-intro">
          <span className="setup-eyebrow">
            {installation ? "Continue setup" : "Welcome to MAR"}
          </span>
          <h2 id="setup-title">
            {installation
              ? "Pick up where you left off"
              : "Get ready for your first review"}
          </h2>
          <p>
            Install MAR, connect GitHub and your review providers, then choose a
            pull request to review. Your code and credentials stay in your AWS
            account.
          </p>
          {choice}
          {installation && (
            <span className="pill neutral">{connectionStatus}</span>
          )}
        </div>
        <ol className="setup-steps" aria-label="Setup steps">
          <li
            className={installed ? "done" : undefined}
            aria-current={!installed ? "step" : undefined}
          >
            <span className="setup-number" aria-hidden="true">
              {installed ? "✓" : "1"}
            </span>
            <div>
              <h3>Install in AWS</h3>
              <p>Launch the guided installer in your AWS account.</p>
              {installation && (
                <span className="setup-step-state">
                  {installed ? "Installed in AWS" : "Installation started here"}
                </span>
              )}
            </div>
          </li>
          <li aria-current={installed ? "step" : undefined}>
            <span className="setup-number" aria-hidden="true">
              2
            </span>
            <div>
              <h3>Connect accounts</h3>
              <p>
                Connect GitHub, your review providers and this MAR account from
                the AWS dashboard.
              </p>
              {installed && (
                <span className="setup-step-state">
                  {installation.status === "disconnected"
                    ? "Disconnected · reconnect in AWS"
                    : "Not finished in AWS yet"}
                </span>
              )}
            </div>
          </li>
          <li>
            <span className="setup-number" aria-hidden="true">
              3
            </span>
            <div>
              <h3>Try a review</h3>
              <p>
                Choose a pull request and see MAR’s reviewers work together.
              </p>
            </div>
          </li>
        </ol>
        <div className="setup-next">
          <div>
            <h3>
              {!installation
                ? "Start with your AWS installation"
                : !installed
                  ? "Continue your installation"
                  : "Finish connecting your installation"}
            </h3>
            <p>
              {!installation
                ? "You’ll choose how you use MAR and approve the installation in AWS."
                : !installed
                  ? "Your installation is saved. If you’ve already opened AWS, continue there using the stack’s ContinueSetup link."
                  : unlinked
                    ? "Open the installation guide to check your MAR account connection in AWS."
                    : installation.status === "pending"
                      ? "Your connection is awaiting private key delivery. Return to the AWS dashboard to check it and finish setup."
                      : "Open this installation’s AWS dashboard and choose Connect or Reconnect to link this MAR account."}
            </p>
          </div>
          {installation ? (
            <div className="installation-actions">
              <InstallationLinks
                item={installation}
                className={installed ? "primary" : "button primary"}
                label={action}
                aria-label={action}
              />
            </div>
          ) : (
            <a className="button primary" href="/install">
              Install in AWS<span aria-hidden="true"> →</span>
            </a>
          )}
        </div>
        {unlinked && (
          <section
            className="setup-aws-guide"
            id="home-aws-guide"
            aria-label="Continue in your AWS dashboard"
          >
            <h3>Open your AWS dashboard</h3>
            <p>
              Use your saved dashboard link, or open the{" "}
              <strong>MultiAgentReviewerSetup</strong> stack in AWS
              CloudFormation, choose <strong>Outputs</strong>, then{" "}
              <strong>ContinueSetup</strong>. Use the AWS account and region
              where you started installation.
            </p>
            <p>
              Finish GitHub setup, sign in as the installation administrator,
              and connect your review providers and MAR account. If setup
              stopped, follow the recovery action shown in that dashboard.
            </p>
            <a href="#installations">View installation connections</a>
          </section>
        )}
      </section>

      <section className="home-existing" aria-labelledby="existing-title">
        <div>
          <h2 id="existing-title">Already running MAR?</h2>
          <p>
            Open its AWS dashboard and choose{" "}
            <strong>Connect MAR account</strong>. Sign in here with this account
            and approve the connection.{" "}
            <a className="home-existing-link" href="#installations">
              Manage installations <span aria-hidden="true">→</span>
            </a>
          </p>
        </div>
      </section>
      <p className="home-note">
        Pull request reviews run in your AWS installation and post results
        directly to GitHub. Manage review history, repositories, and provider
        settings from each installation’s AWS dashboard.
      </p>
    </>
  );
}
