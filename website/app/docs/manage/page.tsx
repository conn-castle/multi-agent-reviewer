import type { Metadata } from "next";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Manage a MAR installation",
  description:
    "Find your MAR dashboard, manage GitHub and provider access, apply updates, and protect your installation data.",
};

export default function ManageGuide() {
  return (
    <Guide
      path="/docs/manage"
      title="Manage your installation"
      description="Use your MAR website account to find installations and manage billing. Use each installation’s own dashboard for reviews, provider connections, and settings."
      sections={[
        { id: "find-your-dashboard", label: "Find your dashboard" },
        { id: "manage-access", label: "GitHub and provider access" },
        { id: "billing", label: "Billing, seats, and lifecycle" },
        { id: "updates", label: "Update an installation" },
        { id: "data", label: "Preserve installation data" },
        { id: "uninstall", label: "Uninstall MAR cleanly" },
      ]}
    >
      <h2 id="find-your-dashboard">Find your dashboard</h2>
      <p>
        Sign in to the{" "}
        <a href="/account#installations">MAR account’s Installations page</a>.
        Find the intended GitHub account, AWS account ID, and Region, then
        choose <strong>Manage</strong>. If the address is missing or the
        dashboard won’t open, choose <strong>Can’t open dashboard?</strong>
      </p>
      <p>
        In GitHub Settings, follow the <strong>Homepage URL</strong> of your
        private MAR GitHub App, or use a saved bookmark. If your installation
        shows <strong>Open update</strong>, you can also use it to sign in with
        GitHub and choose <strong>More options → Open review dashboard</strong>.
        In the dashboard, sign in with GitHub, reconnect your MAR account if
        prompted, then reload MAR.
      </p>
      <p>
        As a last resort, open CloudFormation in the original AWS account and
        Region and follow{" "}
        <strong>MultiAgentReviewer → Outputs → ManagementUrl</strong>.
      </p>
      <p>
        For an unfinished installation, continue setup from the saved entry or
        follow <strong>Outputs → ContinueSetup</strong> on{" "}
        <code>MultiAgentReviewerSetup</code> in the original AWS account and
        Region.
      </p>

      <h2 id="manage-access">Manage GitHub and provider access</h2>
      <ul>
        <li>
          To add or remove repositories, change the App installation’s
          repository selection in GitHub and refresh the dashboard’s repository
          list. Each private App serves the GitHub account that owns it.
        </li>
        <li>
          The installation owner can grant dashboard access to additional GitHub
          users. A person’s organization membership or access to a GitHub
          repository alone does not grant MAR dashboard access.
        </li>
        <li>
          Use <strong>Connections</strong> in the AWS-hosted dashboard to
          connect or reconnect AI providers. A connected status confirms a saved
          sign-in, so check the provider’s allowance if a review reports a
          limit. Each installation has its own provider connections and
          settings.
        </li>
        <li>
          Use review settings to set installation defaults and customize
          individual repositories. A repository can override reviewer
          selections, Normalize and Consolidate settings, and the automatic
          follow-up limit independently.
        </li>
      </ul>

      <h2 id="billing">Billing, seats, and account lifecycle</h2>
      <p>
        MAR is dual-licensed: non-commercial use is free under the{" "}
        <a
          href="https://github.com/conn-castle/multi-agent-reviewer/blob/main/LICENSE"
          target="_blank"
          rel="noopener noreferrer"
        >
          PolyForm Noncommercial License 1.0.0
        </a>{" "}
        (use status is declared per connected installation), and commercial use
        requires a Commercial License under the{" "}
        <a href="/terms">Terms of Service</a>. Commercial installations receive
        a 14-day no-card free trial starting on the first qualifying commercial
        review (no automatic charge when the trial ends), then cost{" "}
        <strong>$5 USD per licensed GitHub account per month</strong> with no
        minimum seat count via Stripe Checkout. Commercial seats cover GitHub
        accounts that author commercial PRs MAR reviews (human, agent, or
        automation), counted once across repositories and linked installations;
        read-only viewers and genuine GitHub Dependabot PRs do not require a
        seat.
      </p>
      <ul>
        <li>
          <strong>Add or reassign seats:</strong> In{" "}
          <a href="/account">your MAR account</a>,{" "}
          <strong>+ Add licensed seat</strong> previews a prorated quote (
          <strong>Preview seat</strong>) before charging. Removing an assigned
          GitHub account frees that already-paid seat capacity immediately for{" "}
          <code>$0</code> reassignment through the end of the current billing
          period; seat quantity reductions take effect at the next renewal with
          no partial-period refund or credit.
        </li>
        <li>
          <strong>Portal, cancellation, and recovery:</strong> Use{" "}
          <strong>Manage payment &amp; invoices</strong> for the Stripe Billing
          Portal, and <strong>Cancel renewal</strong> or{" "}
          <strong>Restore renewal</strong> to control renewal at period end.
          Failed renewals enter a <strong>14-day payment recovery</strong>{" "}
          window while keeping covered access active; afterward, new commercial
          reviews pause while running reviews finish and your AWS dashboard and
          history remain available. Resolve billing or seat limits and choose{" "}
          <strong>Resume review</strong> on paused GitHub checks.
        </li>
        <li>
          <strong>Disconnect, Remove &amp; Delete MAR account:</strong> In{" "}
          <strong>Installations</strong>, <strong>Disconnect</strong> revokes an
          installation’s MAR account key while leaving AWS resources, review
          history, GitHub selections, and trial dates intact so you can
          reconnect anytime. Once an installation is disconnected and its AWS
          resources are removed, <strong>Remove</strong> clears the saved entry
          and releases that AWS account ID for a fresh install while keeping
          your GitHub selections, billing, and original trial dates unchanged.
          Under <strong>Account settings</strong>,{" "}
          <strong>Delete MAR account</strong> permanently deletes your website
          account, saved GitHub selections, and sign-in profile after all
          connected installations are disconnected, unfinished setups are
          removed, and any active subscription is ended.
        </li>
      </ul>
      <p>
        AWS resource charges and provider subscription costs are separate from
        MAR licensing. AWS storage and backups can incur charges even when there
        are no active reviews. Your providers process the code they review. MAR
        keeps the GitHub App and provider credentials, settings, and review
        history in your AWS installation.
      </p>
      <p>
        <a href="/#pricing">Pricing and licensing</a> ·{" "}
        <a href="/terms">Terms of Service</a> ·{" "}
        <a href="/privacy">Privacy Policy</a>
      </p>

      <h2 id="updates">Update an existing installation</h2>
      <ol>
        <li>
          MAR checks for new releases daily and when the dashboard loads,
          offering the oldest non-withdrawn stepping-stone release newer than
          your installed release so updates never skip intermediate steps. On
          the MAR website’s <strong>Installations</strong> page, choose{" "}
          <strong>Open update</strong> for the installation when available. In
          the AWS-hosted dashboard, open{" "}
          <strong>Installation → Update MAR</strong> and choose{" "}
          <strong>Review update</strong>. The dashboard shows{" "}
          <strong>View update progress</strong> while an update is running or{" "}
          <strong>View update status</strong> if checks fail.
        </li>
        <li>
          To start an available update, sign in with GitHub as the installation
          owner and choose <strong>Start update</strong>. MAR prepares the
          release images, pauses new reviews, lets active work finish, backs up
          Aurora review history and <code>ManagementAuth</code> settings for 7
          days via AWS Backup (30 days when updating from v0.1.0 or earlier),
          refuses any CloudFormation change set that would remove or replace
          stateful data stores or change the installation’s web addresses,
          applies stack changes, and runs any forward-only backward-compatible
          database schema migration during <strong>Check</strong>.
        </li>
        <li>
          Follow the checks on the update page. If verification fails and the
          page offers <strong>Run checks again</strong>, resolve the named
          failure and run the checks there. A failed verification can keep
          reviews paused.
        </li>
      </ol>
      <p>
        Requests that arrive while an update pauses reviews are stored for
        replay. Use the update workflow for an existing installation.{" "}
        <a href="/docs/troubleshooting#continue-or-repair">
          Continue setup, repair, or reinstall
        </a>
      </p>

      <h2 id="data">Preserve installation data</h2>
      <p>
        Review artifacts, history, settings, provider credentials, and backups
        live in your AWS account. In <code>MarAssets</code>, MAR does not apply
        a 90-day S3 Object Lock retention default or renew object locks; its
        bucket policy blocks MAR’s own runtime roles from deleting artifacts
        while allowing your AWS account administrators to manage or delete
        objects. Temporary prefixes (<code>snapshots/</code>,{" "}
        <code>status-queue/</code>, <code>releases/</code>), update operation
        caches, CodeBuild logs (30 days), and untagged ECR images expire
        automatically through lifecycle rules. Tagged release images stay in
        your ECR repository, so its storage grows with updates. Recover backups
        into separate resources and verify the data before any cutover.
      </p>

      <h2 id="uninstall">Uninstall MAR cleanly</h2>
      <p>
        Stacks retain stateful storage and backups by default so ordinary
        CloudFormation operations cannot erase review history. To inspect or run
        a clean teardown from an authorized AWS session, use{" "}
        <code>scripts/uninstall.mjs</code> in the repository:
      </p>
      <ul>
        <li>
          <strong>Dry-run plan (default):</strong>{" "}
          <code>
            node scripts/uninstall.mjs --plan --region &lt;aws-region&gt;
          </code>
        </li>
        <li>
          <strong>Full teardown:</strong>{" "}
          <code>
            node scripts/uninstall.mjs --execute --region &lt;aws-region&gt;
            --final-snapshot-id &lt;snapshot-id&gt;
          </code>{" "}
          (or <code>--skip-final-snapshot</code> when Aurora exists)
        </li>
        <li>
          <strong>Abandoned setup cleanup only:</strong>{" "}
          <code>
            node scripts/uninstall.mjs --execute --cleanup-setup-only --region
            &lt;aws-region&gt;
          </code>{" "}
          (deletes <code>MultiAgentReviewerSetup</code> and retained setup
          controls while preserving <code>/multi-agent-reviewer/setup/*</code>{" "}
          and <code>/multi-agent-reviewer/license/*</code> SSM parameters)
        </li>
      </ul>
      <p>
        After removing AWS resources, open{" "}
        <a href="/account#installations">Installations</a> and choose{" "}
        <strong>Disconnect</strong> and then <strong>Remove</strong> (for a
        previously connected installation) or <strong>Clean up setup</strong>{" "}
        (for an unfinished setup) to release that AWS account ID for a fresh
        install. Delete the private GitHub App in GitHub settings if it is no
        longer needed.
      </p>
    </Guide>
  );
}
