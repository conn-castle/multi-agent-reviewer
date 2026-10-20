import type { Metadata } from "next";

export const metadata: Metadata = { title: "Installation help" };

// Detailed AWS steps live here so the installation guide stays short. The
// guide links here in a new tab, so details entered there are kept.
export default function InstallationHelp() {
  return (
    <section className="setup install-help">
      <a className="back" href="/install">
        ← Install MAR
      </a>
      <h1>Installing MAR in AWS</h1>
      <p className="lead">
        Installation has three parts: sign in to AWS, create the setup stack,
        then return to MAR to follow live progress. These details help if
        something looks different from what you expect.
      </p>

      <h2>Sign in to AWS</h2>
      <p>
        <strong>AWS console:</strong> sign in if AWS asks, then check the
        account ID in the account menu at the top right. If it isn’t the account
        you entered in MAR, sign out and sign in to that account before
        approving anything.
      </p>
      <p>
        <strong>IAM Identity Center (SSO):</strong> sign in through your access
        portal, then choose the account you entered in MAR and a role that can
        create CloudFormation stacks and IAM roles. MAR doesn’t choose the role
        for you.
      </p>

      <h2>Create the setup stack</h2>
      <p>
        AWS opens CloudFormation’s <strong>Quick create stack</strong> page in
        the region you chose.
      </p>
      <ul>
        <li>
          Keep the stack name <strong>MultiAgentReviewerSetup</strong> and the
          prefilled parameters. MAR fills them in to identify your installation
          and release, verify the downloaded software and authorize this setup.
          Keep the temporary authorizations private.
        </li>
        <li>
          Near the bottom of the page, select the acknowledgement that
          CloudFormation may create IAM resources. For releases with named
          roles, this also mentions custom names. MAR needs roles to install
          resources in your account; it never receives AWS credentials.
        </li>
        <li>
          Choose <strong>Create stack</strong>, then return to the MAR tab.
        </li>
      </ul>
      <figure className="install-help-approval">
        <img
          src="/install/cloudformation-create-stack.png"
          width={950}
          height={146}
          alt="AWS Quick create stack showing the IAM resource acknowledgement and the orange Create stack button at the bottom right."
        />
        <figcaption>
          Select the IAM acknowledgement, then choose Create stack. The exact
          acknowledgement wording depends on the release.
        </figcaption>
      </figure>

      <h2>Follow progress in MAR</h2>
      <p>
        The MAR tab shows progress reported by your AWS account. The first
        update may take a few minutes. When your private setup page is ready,
        MAR opens it so you can connect GitHub. You don’t need to wait in AWS.
      </p>

      <h2>Check the setup stack in AWS</h2>
      <p>
        If MAR doesn’t show progress after a few minutes, open{" "}
        <a
          href="https://console.aws.amazon.com/cloudformation/home"
          target="_blank"
          rel="noopener noreferrer"
        >
          AWS CloudFormation
        </a>{" "}
        in the account and region you chose. When the setup stack has finished,{" "}
        <strong>MultiAgentReviewerSetup</strong> shows{" "}
        <strong>CREATE_COMPLETE</strong>. Other MAR stacks may still be running.
      </p>
      <img
        className="install-help-screenshot"
        src="/install/cloudformation-setup-complete.png"
        width={540}
        height={607}
        alt="AWS CloudFormation stack list with the MultiAgentReviewerSetup stack selected and its status CREATE_COMPLETE. In this example the other two MAR stacks had also finished."
      />
      <p>
        Select the setup stack and open its <strong>Outputs</strong> tab.{" "}
        <strong>ContinueSetup</strong> opens your protected installation page
        with detailed progress and <strong>Resume installation</strong> if setup
        stops. If the setup stack shows <strong>ROLLBACK_COMPLETE</strong>,
        check its <strong>Events</strong> tab for the cause, delete only that
        rolled-back setup stack, then retry from your saved installation in MAR.
        Keep any other MAR stacks. See AWS’s{" "}
        <a
          href="https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/view-stack-events.html#cfn-console-view-stack-data-resources-status-codes"
          target="_blank"
          rel="noopener noreferrer"
        >
          stack status reference
        </a>
        .
      </p>
    </section>
  );
}
