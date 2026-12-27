import type { Metadata } from "next";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Troubleshoot MAR installation",
  description:
    "Read CloudFormation stack status, resume an installation, recover expired access, and preserve existing MAR data.",
};

export default function TroubleshootingGuide() {
  return (
    <Guide
      path="/docs/troubleshooting"
      title="Troubleshoot setup"
      description="Use the original AWS account and Region to find the saved setup, current stack status, and next action."
      sections={[
        { id: "check-cloudformation", label: "Check CloudFormation status" },
        { id: "stack-roles", label: "What the MAR stacks do" },
        { id: "continue-or-repair", label: "Continue, repair, or reinstall" },
        { id: "expired-access", label: "Recover expired access" },
        { id: "get-help", label: "Get help with a failure" },
      ]}
    >
      <h2 id="check-cloudformation">Check the current CloudFormation status</h2>
      <ol>
        <li>
          Open{" "}
          <a href="https://console.aws.amazon.com/cloudformation/home">
            AWS CloudFormation
          </a>{" "}
          in the account and Region shown in your saved MAR installation.
        </li>
        <li>
          Select <code>MultiAgentReviewerSetup</code> and read its current
          status in the <strong>Stacks</strong> sidebar or stack details.{" "}
          <code>CREATE_COMPLETE</code> means AWS created that stack.{" "}
          <code>UPDATE_COMPLETE</code> means its most recent update completed.
          The <strong>Events</strong> tab is a history, so it can still list old{" "}
          <code>CREATE_IN_PROGRESS</code> events after completion.
        </li>
        <li>
          Open <strong>Outputs → ContinueSetup</strong> to see the overall
          installation stage. A completed setup stack means the setup controls
          are ready. GitHub connection and <strong>Finish setup</strong> may
          still be pending.
        </li>
      </ol>
      <figure>
        <img
          src="/install/cloudformation-setup-complete.png"
          width={540}
          height={607}
          alt="CloudFormation Stacks sidebar showing MultiAgentReviewerSetup selected and its current status CREATE_COMPLETE."
        />
        <figcaption>
          Read the status beside the selected stack. This example shows{" "}
          <code>MultiAgentReviewer</code>, <code>MarAssets</code>, and{" "}
          <code>MultiAgentReviewerSetup</code>.
        </figcaption>
      </figure>

      <h2 id="stack-roles">What the MAR stacks do</h2>
      <dl>
        <dt>
          <code>MultiAgentReviewerSetup</code>
        </dt>
        <dd>
          Sets up the installation workflow, deployment roles, and private
          progress link. Find <strong>ContinueSetup</strong> in its Outputs.
        </dd>
        <dt>
          <code>MarAssets</code>
        </dt>
        <dd>
          Holds deployment assets, including the private ECR image repository
          and the Lambda packages.
        </dd>
        <dt>
          <code>MultiAgentReviewer</code>
        </dt>
        <dd>
          Holds the customer dashboard, GitHub webhook, review workflow, and
          application data resources.
        </dd>
        <dt>
          <code>MultiAgentReviewerLifecycle</code>
        </dt>
        <dd>
          Provides the update page and controls review admission, backups, and
          checks during updates.
        </dd>
      </dl>
      <p>
        Stacks can appear as setup advances. Follow{" "}
        <strong>ContinueSetup</strong> for the stage and any required action.
      </p>

      <h2 id="continue-or-repair">Continue setup, repair, or reinstall</h2>
      <dl>
        <dt>Continue setup</dt>
        <dd>
          Use the existing installation entry or <strong>ContinueSetup</strong>{" "}
          if you closed the tab, GitHub approval is pending, or AWS is still
          working. This uses the same saved installation and App.
        </dd>
        <dt>Repair a failed setup</dt>
        <dd>
          Read the specific error on the progress page or the failed event in
          CloudFormation. Correct the permissions, quota, or expired
          authorization it identifies and use{" "}
          <strong>Resume installation</strong> if offered. If the initial setup
          stack shows <code>ROLLBACK_COMPLETE</code> and you can verify no
          installation work or application resources exist, remove only that
          failed setup stack, open the saved installation, and use{" "}
          <strong>Retry this saved setup</strong>. If any setup ran or you want
          to abandon an incomplete setup cleanly, use{" "}
          <strong>Clean up setup</strong> in{" "}
          <a href="/account#installations">Installations</a> or run{" "}
          <code>
            node scripts/uninstall.mjs --execute --cleanup-setup-only --region
            &lt;aws-region&gt;
          </code>
          .
        </dd>
        <dt>Explicitly reinstall</dt>
        <dd>
          To create an independent installation, choose an unused AWS account. A
          deliberate reinstall in a previously used account requires a clean
          teardown of the old installation first: inventory the resources,
          preserve verified backups of history, artifacts, and configuration,
          and follow the{" "}
          <a href="/docs/manage#uninstall">uninstall procedure</a> using{" "}
          <code>scripts/uninstall.mjs</code>. Then open{" "}
          <a href="/account#installations">Installations</a> and choose{" "}
          <strong>Disconnect</strong> and then <strong>Remove</strong> (or{" "}
          <strong>Clean up setup</strong> for an unfinished setup) so MAR
          releases the saved AWS account ID for a fresh install. The installer
          refuses to overwrite an existing installation.
        </dd>
      </dl>
      <p className="docs-callout">
        A different Region never provides a second MAR installation in the same
        AWS account. Keep the original GitHub App and existing application and
        assets stacks when resuming or repairing.{" "}
        <a href="/docs/aws-setup">
          Choose a separate account for a second installation
        </a>
        .
      </p>

      <h2 id="expired-access">Recover expired access</h2>
      <ul>
        <li>
          <strong>Download authorization expired.</strong> On the existing
          stack’s <strong>ContinueSetup</strong> progress page, choose{" "}
          <strong>Renew download access</strong>. Sign in to the original MAR
          account to approve the request, then return to progress.
        </li>
        <li>
          <strong>Setup access expired.</strong> Confirm no setup execution is
          already active via <code>MultiAgentReviewerSetup</code>{" "}
          <strong>Outputs → Workflow</strong>, then follow the renewal
          instructions on the existing installation progress page to extend
          setup access—or use <strong>Clean up setup</strong> in{" "}
          <a href="/account#installations">Installations</a> to abandon the
          unfinished setup and start fresh.
        </li>
        <li>
          <strong>AWS opened the wrong account or Region.</strong> Switch to the
          intended AWS console session and reopen the launch from MAR. Verify
          the account ID and Region before approving the stack.{" "}
          <a href="/docs/aws-installation-link">
            Understand the AWS installation link
          </a>
          .
        </li>
      </ul>

      <h2 id="get-help">Get help with a specific failure</h2>
      <p>
        Capture the saved setup stage, CloudFormation stack name and current
        status, Region, and the concise error after removing sensitive values.
        For a review, start with the <strong>Multi-Agent Review</strong> check
        and the{" "}
        <a href="/docs/reviews#no-check">review troubleshooting steps</a>. Keep
        installation links, token parameters, and credentials private when you{" "}
        <a href="/contact">contact us</a>.
      </p>
    </Guide>
  );
}
