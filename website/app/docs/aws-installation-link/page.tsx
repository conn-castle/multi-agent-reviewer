import type { Metadata } from "next";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Understand the AWS installation link",
  description:
    "Learn what MAR puts in the CloudFormation Quick create link, how to verify the destination, and how to handle temporary authorizations.",
};

export default function AWSInstallationLink() {
  return (
    <Guide
      path="/docs/aws-installation-link"
      title="Understand the AWS installation link"
      description="Open AWS takes you to a prefilled CloudFormation form. Sign in to the selected AWS account and approve Create stack to begin."
      sections={[
        { id: "what-the-link-contains", label: "What the link contains" },
        {
          id: "verify-the-aws-destination",
          label: "Verify the destination",
        },
        { id: "keep-the-link-private", label: "Keep the link private" },
        { id: "expired-link", label: "If access expires" },
      ]}
    >
      <h2 id="what-the-link-contains">What the link contains</h2>
      <p>
        In MAR’s installer, <strong>Open AWS</strong> always opens a direct
        CloudFormation <strong>Quick create stack</strong> destination. If you
        selected IAM Identity Center, Step 1 in the guide provides a separate
        link to open your access portal for the selected account first; once
        signed in, <strong>Open AWS</strong> opens the CloudFormation form
        directly without passing setup tokens through the SSO portal.
      </p>
      <ul>
        <li>
          The selected AWS account ID and Region, the approved GitHub
          administrator’s numeric ID, and the saved MAR installation ID.
        </li>
        <li>
          The setup stack name and template, the release identifier, and
          checksums AWS uses to verify the release files.
        </li>
        <li>
          A temporary download authorization for the pinned release and a
          separate setup authorization for your private installation progress
          page.
        </li>
      </ul>
      <p>
        AWS sign-in supplies your console session and role. The link itself
        carries the setup parameters. Open it from your own installation in MAR.
      </p>

      <h2 id="verify-the-aws-destination">
        Verify the destination before approving
      </h2>
      <ol>
        <li>
          Check that you are on an AWS-hosted sign-in or console page. For IAM
          Identity Center, sign in through the Step 1 link to your
          organization’s AWS-hosted access portal and choose the intended
          account and deployment role before choosing <strong>Open AWS</strong>.
        </li>
        <li>
          In the AWS console, compare the 12-digit account ID and Region with
          the values in your saved MAR installation. Leave the stack name and
          prefilled values as supplied by MAR.
        </li>
        <li>
          Approve <strong>Create stack</strong> only after the destination
          matches. If AWS opens an account that is already signed in and belongs
          to a different installation, switch accounts or reopen the link from
          MAR after signing in to the correct one.
        </li>
      </ol>
      <p>
        <a href="/docs/install#approve-aws-setup">
          Continue with CloudFormation approval
        </a>
        .
      </p>

      <h2 id="keep-the-link-private">Keep the link private</h2>
      <p>
        The long URL contains temporary credentials. Do not forward it, paste it
        into chat or a message, or include its full address or parameter values
        in screenshots. Treat the <strong>ContinueSetup</strong> link from stack
        Outputs the same way. Browser history and network logs may retain these
        values after an AWS redirect.
      </p>
      <p>
        To ask for help, share the stage, the error with sensitive values
        removed, and the stack name and Region. A screenshot of the stack status
        is enough when it excludes the address bar and private Outputs or
        parameters.
      </p>

      <h2 id="expired-link">If access expires</h2>
      <p>
        Download authorization lasts eight hours. For an existing setup stack,
        use <strong>Outputs → ContinueSetup → Renew download access</strong> and
        approve the renewal for that saved installation. Setup access has a
        separate 24-hour window. If setup access expires, confirm no setup
        execution is active via <code>MultiAgentReviewerSetup</code>{" "}
        <strong>Outputs → Workflow</strong>, follow the renewal steps to extend
        setup access, and reopen <strong>ContinueSetup</strong>—or use{" "}
        <strong>Clean up setup</strong> in{" "}
        <a href="/account#installations">Installations</a> if abandoning the
        unfinished setup.
      </p>
      <p>
        <a href="/docs/troubleshooting#expired-access">
          Recover expired setup or download access
        </a>
        .
      </p>
    </Guide>
  );
}
