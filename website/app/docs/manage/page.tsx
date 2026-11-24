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
    >
      <h2 id="find-your-dashboard">Find your dashboard</h2>
      <p>
        Sign in to the{" "}
        <a href="/account#installations">MAR account’s Installations page</a>.
        Find the intended GitHub account, AWS account ID, and Region, then
        choose <strong>Manage</strong>. If a completed installation is missing
        its dashboard address, open CloudFormation in the original AWS account
        and Region. Select <code>MultiAgentReviewer</code> and follow{" "}
        <strong>Outputs → ManagementUrl</strong>.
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

      <h2 id="billing">Billing and usage</h2>
      <p>
        Manage commercial use and seats from the MAR website account. Commercial
        seats cover GitHub accounts that author PRs MAR reviews and are shared
        across linked commercial installations. The commercial trial starts on
        the first qualifying review, and new commercial reviews pause after the
        trial if paid access is unavailable.
      </p>
      <p>
        AWS resource charges and provider subscription costs are separate from
        MAR licensing. AWS storage and backups can incur charges even when there
        are no active reviews. Your providers process the code they review. MAR
        keeps the GitHub App and provider credentials, settings, and review
        history in your AWS installation.
      </p>
      <p>
        <a href="/#pricing">MAR pricing and licensing details</a>
      </p>

      <h2 id="updates">Update an existing installation</h2>
      <ol>
        <li>
          On the MAR website’s <strong>Installations</strong> page, choose{" "}
          <strong>Open update</strong> for the installation when available. In
          the AWS-hosted dashboard, open{" "}
          <strong>Installation → Update MAR</strong> and choose{" "}
          <strong>Review update</strong>. The dashboard shows{" "}
          <strong>View update progress</strong> while an update is running or{" "}
          <strong>View update status</strong> if checks fail.
        </li>
        <li>
          To start an available update, sign in with GitHub as the installation
          owner and choose <strong>Start update</strong>. MAR prepares a
          compatible release, pauses new reviews, lets active work finish, and
          backs up review history and settings before applying stack changes.
        </li>
        <li>
          Follow the checks on the update page. If verification fails and the
          page offers <strong>Run checks again</strong>, resolve the named
          failure and run the checks there. A failed verification can keep
          reviews paused.
        </li>
      </ol>
      <p>
        Requests that arrive while an update pauses reviews are saved for
        replay. Use the update workflow for an existing installation.{" "}
        <a href="/docs/troubleshooting#continue-or-repair">
          Continue setup, repair, or reinstall
        </a>
      </p>

      <h2 id="data">Preserve installation data</h2>
      <p>
        Review artifacts, history, settings, provider credentials, and backups
        live in your AWS account. Some resources are retained when stacks are
        removed and can keep accruing charges. Recover backups into separate
        resources and verify the data before any cutover. An explicit reinstall
        is a separate operation from restoring or migrating data.
      </p>
    </Guide>
  );
}
