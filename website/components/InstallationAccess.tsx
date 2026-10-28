"use client";

import { useEffect, useState } from "react";
import { isDashboardURL } from "../lib/installation-details";
import type { Installation } from "./Installations";
import { awsRegions, awsStackOutputsURL } from "../lib/installation-selection";

export default function InstallationAccess({
  installation,
}: {
  installation: Installation;
}) {
  const [region, setRegion] = useState(installation.selection?.region ?? "");
  const dashboard = isDashboardURL(installation.details?.dashboard_url)
    ? installation.details!.dashboard_url
    : null;
  useEffect(() => {
    if (dashboard) window.location.replace(dashboard);
  }, [dashboard]);
  if (dashboard)
    return (
      <p role="status">
        Opening your AWS dashboard… <a href={dashboard}>Open dashboard</a>
      </p>
    );
  return (
    <section className="setup installation-setup">
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <span className="mini-label">Your installation</span>
      <h1>Recover your dashboard link.</h1>
      <p className="lead">
        This installation has not reported its dashboard address yet. Open its
        AWS Outputs to recover the link. After updating MAR, reconnect your MAR
        account in the dashboard to enable direct access here.
      </p>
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
        <p>
          In AWS CloudFormation, select <strong>MultiAgentReviewer</strong>,
          open <strong>Outputs</strong> and follow{" "}
          <strong>ManagementUrl</strong>. Sign in with your GitHub administrator
          account.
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
            Open dashboard link in AWS Outputs ↗
          </a>
        )}
      </div>
    </section>
  );
}
