import type { Metadata } from "next";
import Guide from "./Guide";

export const metadata: Metadata = {
  title: "MAR documentation",
  description:
    "Set up Multi-Agent Reviewer in AWS, run GitHub pull request reviews, and troubleshoot your installation.",
};

export default function Documentation() {
  return (
    <Guide
      path="/docs"
      title="MAR documentation"
      description="Set up Multi-Agent Reviewer in your AWS account and run reviews on your GitHub pull requests."
    >
      <h2>Common questions</h2>
      <dl>
        <dt>Will MAR run if I run out of GitHub Actions minutes?</dt>
        <dd>
          Yes. MAR uses a GitHub App to receive PR events and runs the review in
          AWS. It uses no GitHub Actions minutes. If GitHub blocks your Actions
          jobs, required CI checks can still hold up a merge.{" "}
          <a href="/docs/reviews#github-actions">MAR and GitHub Actions</a>
        </dd>
        <dt>How do I review the current PR commit again?</dt>
        <dd>
          In your MAR dashboard, choose <strong>Reviews</strong> →{" "}
          <strong>Review a pull request</strong> → <strong>Start review</strong>
          . In GitHub, <strong>Resume review</strong> is available on eligible
          failed or licensing-paused MAR checks.{" "}
          <a href="/docs/reviews#start-a-fresh-review">
            Fresh starts and recovery
          </a>
        </dd>
        <dt>Can I review my personal repos and my organization’s repos?</dt>
        <dd>
          Yes. Set up two MAR installations using two AWS account IDs. Each
          connects to one GitHub account. You can manage both from one MAR
          website account and use the same GitHub administrator.{" "}
          <a href="/docs/aws-setup#personal-and-organization-repositories">
            Set up both GitHub accounts
          </a>
        </dd>
      </dl>
      <h2>Install and run your first review</h2>
      <ol>
        <li>
          <a href="/docs/aws-setup">Prepare a dedicated AWS account</a>. Use the
          display name <code>{"mar-{github-account}"}</code>.
        </li>
        <li>
          <a href="/docs/install">Install MAR and connect GitHub</a>.
        </li>
        <li>
          <a href="/docs/reviews#first-review">
            Connect providers and run a review
          </a>
          .
        </li>
      </ol>
      <h2>Already installing or running MAR?</h2>
      <ul>
        <li>
          <a href="/docs/aws-installation-link">
            Understand the long AWS installation link
          </a>
          .
        </li>
        <li>
          <a href="/docs/troubleshooting">
            Resume a setup or diagnose a failed installation
          </a>
          .
        </li>
        <li>
          <a href="/docs/manage">
            Manage access, updates, billing, account removal, and uninstalling
          </a>
          .
        </li>
      </ul>
      <p>
        See <a href="/#pricing">pricing and licensing</a>,{" "}
        <a href="/terms">Terms of Service</a>, and{" "}
        <a href="/privacy">Privacy Policy</a> for commercial terms and data
        custody.
      </p>
    </Guide>
  );
}
