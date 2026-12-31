"use client";

import { useEffect, useState } from "react";
import { isDashboardURL } from "../lib/installation-details";
import type { Installation } from "./Installations";
import { awsRegions, awsStackOutputsURL } from "../lib/installation-selection";

export default function InstallationAccess({
  installation,
  recovery = false,
}: {
  installation: Installation;
  recovery?: boolean;
}) {
  const [region, setRegion] = useState(installation.selection?.region ?? "");
  const dashboard = isDashboardURL(installation.details?.dashboard_url)
    ? installation.details!.dashboard_url
    : null;
  const lifecycle = installation.details?.lifecycle_url;
  const shouldRedirect =
    !recovery && installation.status === "connected" && Boolean(dashboard);
  useEffect(() => {
    if (shouldRedirect && dashboard) window.location.replace(dashboard);
  }, [shouldRedirect, dashboard]);
  if (shouldRedirect && dashboard)
    return (
      <p role="status">
        Opening your AWS dashboard…{" "}
        <a href={dashboard} target="_blank" rel="noopener noreferrer">
          Open dashboard
          <span className="sr-only"> (opens in a new tab)</span>
        </a>
      </p>
    );
  const title =
    installation.status === "disconnected"
      ? "Manage or remove this installation."
      : dashboard
        ? "Repair or remove this installation."
        : "Recover your dashboard link.";
  const lead =
    installation.status === "disconnected"
      ? "This installation is disconnected from your MAR account. Reconnect from its AWS dashboard if it is still running, or remove it from MAR if you already uninstalled it from AWS."
      : dashboard
        ? installation.cleanup_available
          ? "Open the existing AWS dashboard if MAR is still deployed, or clean up this unfinished setup if you already uninstalled it from AWS."
          : "Open the existing AWS dashboard if MAR is still deployed, or disconnect and remove this saved entry if you already uninstalled it from AWS."
        : "This installation has not reported its dashboard address yet.";
  return (
    <section className="setup installation-setup">
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <span className="mini-label">Your installation</span>
      <h1>{title}</h1>
      <p className="lead">{lead}</p>
      <div className="installation-access">
        <h2>
          {installation.selection
            ? `AWS account ${installation.selection.awsAccountId}`
            : installation.label}
        </h2>
        {installation.selection && (
          <p className="muted">
            {installation.selection.region} · Set up by @
            {installation.selection.administrator.login}
          </p>
        )}
        {installation.status === "disconnected" && (
          <p>
            This installation is disconnected from your MAR account. Choose{" "}
            <strong>Connect MAR account</strong> in its dashboard to reconnect.
          </p>
        )}
        {installation.status === "connection_incomplete" && (
          <p>
            The connection to MAR hasn’t finished. Open its dashboard and choose{" "}
            <strong>Connect MAR account</strong> to try again.
          </p>
        )}
        {dashboard && (
          <a
            className="button"
            href={dashboard}
            target="_blank"
            rel="noopener noreferrer"
          >
            <span>
              Open AWS dashboard <span aria-hidden="true">↗</span>
            </span>
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        )}
        <div className="install-section">
          <h2>Recover dashboard access</h2>
          <p>
            In GitHub Settings, open your private MAR GitHub App and follow its{" "}
            <strong>Homepage URL</strong>, or use a saved dashboard bookmark.
          </p>
          {isDashboardURL(lifecycle) && (
            <p>
              You can also choose{" "}
              <a href={lifecycle} target="_blank" rel="noopener noreferrer">
                Open update <span aria-hidden="true">↗</span>
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
              , sign in with GitHub, then choose{" "}
              <strong>More options → Open review dashboard</strong>.
            </p>
          )}
          <p>
            In the dashboard, sign in with GitHub, reconnect your MAR account if
            prompted, then reload MAR.
          </p>
          <h3>Last resort: AWS CloudFormation</h3>
          <p>
            In the original AWS account and region, open CloudFormation and
            follow <strong>MultiAgentReviewer → Outputs → ManagementUrl</strong>
            .
          </p>
          {!installation.selection && (
            <div className="install-field">
              <label htmlFor="management-region">
                Where did you install MAR?
              </label>
              <select
                id="management-region"
                value={region}
                onChange={(event) => setRegion(event.target.value)}
              >
                <option value="" disabled>
                  Choose your AWS region
                </option>
                {awsRegions.map((value) => (
                  <option key={value}>{value}</option>
                ))}
              </select>
            </div>
          )}
          {region && (
            <a
              className="button"
              href={awsStackOutputsURL(region, "MultiAgentReviewer")}
              target="_blank"
              rel="noopener noreferrer"
            >
              <span>
                Open dashboard link in AWS Outputs{" "}
                <span aria-hidden="true">↗</span>
              </span>
              <span className="sr-only"> (opens in a new tab)</span>
            </a>
          )}
        </div>
        <div className="install-section">
          <h2>Uninstalled MAR from AWS?</h2>
          <p>
            {installation.status === "disconnected" ? (
              <>
                If you already removed MAR’s AWS resources, open{" "}
                <strong>Installations</strong> and choose{" "}
                <strong>Remove</strong> to release this AWS account ID for a
                fresh install.
              </>
            ) : installation.cleanup_available ? (
              <>
                If you already removed MAR’s AWS resources or want to abandon
                this unfinished setup, open <strong>Clean up setup</strong> to
                release this AWS account ID for a fresh install.
              </>
            ) : (
              <>
                If you already removed MAR’s AWS resources, open{" "}
                <strong>Installations</strong>, choose{" "}
                <strong>Disconnect</strong>, and then choose{" "}
                <strong>Remove</strong> to release this AWS account ID for a
                fresh install.
              </>
            )}
          </p>
          <p>
            {installation.cleanup_available && (
              <>
                <a
                  className="button secondary"
                  href={`/install?installation=${encodeURIComponent(installation.id)}&step=cleanup`}
                >
                  Clean up setup
                </a>{" "}
              </>
            )}
            <a className="button secondary" href="/account#installations">
              Manage in Installations
            </a>{" "}
            <a href="/docs/troubleshooting#continue-or-repair">
              Troubleshooting guide
            </a>
          </p>
        </div>
      </div>
    </section>
  );
}
