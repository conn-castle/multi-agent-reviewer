"use client";

import { useState } from "react";
import type { Installation } from "./Installations";

export default function AccountHome({
  installations,
}: {
  installations: Installation[];
}) {
  const [selectedId, setSelectedId] = useState(installations[0]?.id ?? "");
  const [showDashboard, setShowDashboard] = useState(false);
  const installation =
    installations.find((item) => item.id === selectedId) ?? installations[0];
  const connected = installation?.status === "connected";
  const unlinked = installation?.status === "unlinked";
  const needsAWS = !!installation && !unlinked;
  const connectionStatus = !installation
    ? "Not started"
    : connected
      ? "MAR account connected"
      : unlinked
        ? "Awaiting AWS setup"
        : installation.status === "pending"
          ? "Connection pending"
          : installation.status === "disconnected"
            ? "MAR account disconnected"
            : "Connection incomplete";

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
          {installations.length > 1 ? (
            <label className="setup-installation-choice">
              Installation
              <select
                value={installation.id}
                onChange={(event) => {
                  setSelectedId(event.target.value);
                  setShowDashboard(false);
                }}
              >
                {installations.map((item) => (
                  <option key={item.id} value={item.id}>
                    {item.label} · {item.id.slice(0, 8)}
                  </option>
                ))}
              </select>
            </label>
          ) : (
            installation && (
              <p className="setup-installation-name">{installation.label}</p>
            )
          )}
          {installation && (
            <span className="pill neutral">{connectionStatus}</span>
          )}
        </div>
        <ol className="setup-steps" aria-label="Setup steps">
          <li aria-current={!needsAWS ? "step" : undefined}>
            <span className="setup-number" aria-hidden="true">
              1
            </span>
            <div>
              <h3>Install in AWS</h3>
              <p>Launch the guided installer in your AWS account.</p>
              {installation && (
                <span className="setup-step-state">
                  {needsAWS
                    ? "Continue in your AWS dashboard"
                    : "Installation started here"}
                </span>
              )}
            </div>
          </li>
          <li aria-current={needsAWS ? "step" : undefined}>
            <span className="setup-number" aria-hidden="true">
              2
            </span>
            <div>
              <h3>Connect accounts</h3>
              <p>
                Connect GitHub, your review providers and this MAR account from
                the AWS dashboard.
              </p>
              {needsAWS && (
                <span className="setup-step-state">
                  {connected
                    ? "MAR linked · check other connections in AWS"
                    : "Finish in AWS"}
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
                : unlinked
                  ? "Continue your installation"
                  : connected
                    ? "Check your connections in AWS"
                    : "Finish connecting your installation"}
            </h3>
            <p>
              {!installation
                ? "You’ll choose how you use MAR and approve the installation in AWS."
                : unlinked
                  ? "Your installation is saved. If you’ve already opened AWS, continue there using the stack’s ContinueSetup link."
                  : connected
                    ? "This MAR account is linked. Your AWS dashboard confirms GitHub and provider readiness; those connections are private to your installation."
                    : installation.status === "pending"
                      ? "Your connection is awaiting private key delivery. Return to the AWS dashboard to check it and finish setup."
                      : "Open this installation’s AWS dashboard and choose Connect or Reconnect to link this MAR account."}
            </p>
          </div>
          {needsAWS ? (
            <button
              className="primary"
              aria-expanded={showDashboard}
              aria-controls="home-aws-guide"
              onClick={() => setShowDashboard(!showDashboard)}
            >
              Continue in AWS
            </button>
          ) : (
            <a
              className="button primary"
              href={
                installation
                  ? `/install?installation=${encodeURIComponent(installation.id)}`
                  : "/install"
              }
            >
              {installation ? "Continue installation" : "Install in AWS"}
              <span aria-hidden="true"> →</span>
            </a>
          )}
        </div>
        {(showDashboard || unlinked) && (
          <section
            className="setup-aws-guide"
            id="home-aws-guide"
            aria-label="Continue in your AWS dashboard"
          >
            <h3>Open your AWS dashboard</h3>
            <p>
              Use your saved dashboard link, or open the{" "}
              <strong>MultiAgentReviewerSetup</strong> stack in AWS
              CloudFormation (MarBrowserSetup for an earlier installation),
              choose <strong>Outputs</strong>, then{" "}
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
            and approve the connection.
          </p>
        </div>
        <a href="#installations">
          Manage installations <span aria-hidden="true">→</span>
        </a>
      </section>
      <p className="home-note">
        The PR page is coming next. You can complete installation and account
        connections now.
      </p>
    </>
  );
}
