"use client";

import { useState } from "react";
import type { Installation } from "./Installations";
import { awsRegions, awsStackConsoleURL } from "../lib/installation-selection";

export default function InstallationAccess({
  installation,
}: {
  installation: Installation;
}) {
  const [region, setRegion] = useState(installation.selection?.region ?? "");
  return (
    <section className="setup installation-setup">
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <span className="mini-label">Your installation</span>
      <h1>Make yourself at home.</h1>
      <p className="lead">
        Open your private MAR dashboard to manage reviewers, GitHub access and
        review settings.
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
            href={awsStackConsoleURL(region, "MultiAgentReviewer")}
            target="_blank"
            rel="noopener noreferrer"
          >
            Find dashboard in AWS ↗
          </a>
        )}
      </div>
    </section>
  );
}
