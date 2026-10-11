"use client";

import { useEffect, useState } from "react";
import { useRouter } from "next/navigation";

export default function InstallationIntro() {
  const [purpose, setPurpose] = useState<string | null>(null);
  const [error, setError] = useState("");
  const router = useRouter();
  useEffect(() => {
    try {
      const saved = sessionStorage.getItem("mar-use");
      if (saved !== "commercial" && saved !== "noncommercial") {
        router.replace("/get-started");
        return;
      }
      setPurpose(saved);
    } catch {
      setError(
        "Your browser could not read your selection. Allow storage for this website, then choose your use again.",
      );
    }
  }, [router]);
  if (error)
    return (
      <section className="setup">
        <h1>Choose your use again</h1>
        <p role="alert">{error}</p>
        <a href="/get-started">Choose how you use MAR</a>
      </section>
    );
  if (!purpose)
    return (
      <section className="setup">
        <p role="status">Loading your selection…</p>
      </section>
    );
  const commercial = purpose === "commercial";
  return (
    <section className="setup">
      <a className="back" href="/get-started">
        ← Back to use selection
      </a>
      <div className="step-label">
        <span>1</span> Install in AWS
      </div>
      <h1>Make a home for your reviewers.</h1>
      <p className="lead">
        MAR runs in your AWS account. The browser installer will let you confirm
        where to install it and approve the required permissions.
      </p>
      <div className="install-grid">
        <div className="requirements">
          <h3>Before you begin</h3>
          <div className="requirement">
            <strong>An AWS account you can deploy into</strong>
            <p>
              You need permission to create the resources and roles MAR uses.
              You&apos;ll choose the account and region in AWS.
            </p>
          </div>
          <div className="requirement">
            <strong>Access to your GitHub repositories</strong>
            <p>
              After installation, connect GitHub and choose which repositories
              MAR may access.
            </p>
          </div>
          <div className="requirement">
            <strong>Your reviewer subscriptions</strong>
            <p>
              Connect accounts after installation. Codex is also needed to
              combine the findings into one review.
            </p>
          </div>
        </div>
        <aside className="summary" aria-label="Selected plan">
          <span className="mini-label">Your MAR plan</span>
          <h3 style={{ marginTop: "12px" }}>
            {commercial ? "Commercial" : "Non-commercial"}
          </h3>
          <div className="price">
            {commercial ? "$5 / GitHub account / month" : "Free"}
          </div>
          <p>
            {commercial
              ? "14-day trial. No card required. The clock starts with your first real review."
              : "Full product, including all supported reviewers. For non-commercial use only."}
          </p>
          <hr />
          <strong className="small">AWS costs are separate</strong>
          <p>
            Deployment and reviews use billable AWS resources. Keeping an
            installation also incurs storage costs.
          </p>
          <p>
            Review the resources, permissions, and expected costs before
            approving installation.
          </p>
        </aside>
      </div>
      <div className="notice">
        <strong>Browser installation is coming next.</strong>
        <p>
          The website is ready for account sign-in; the AWS installation flow is
          still being built. No AWS resources have been created, and your trial
          has not started.
        </p>
        <p>
          For the current command-line installation, see the{" "}
          <a
            href="https://github.com/conn-castle/multi-agent-reviewer/blob/main/docs/installation.md"
            target="_blank"
            rel="noopener noreferrer"
          >
            installation guide
          </a>
          .
        </p>
      </div>
      <div className="actions">
        <a className="button" href="/account">
          Sign in to your website account <span aria-hidden="true">→</span>
        </a>
      </div>
      <p className="trust">
        Approve permissions directly in AWS. MAR&apos;s website does not ask for
        your AWS access keys.
      </p>
    </section>
  );
}
