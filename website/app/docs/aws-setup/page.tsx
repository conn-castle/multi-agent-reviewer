import type { Metadata } from "next";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Recommended AWS setup",
  description:
    "Prepare a dedicated AWS account for each GitHub user or organization, using AWS Organizations and IAM Identity Center.",
};

export default function AWSSetup() {
  return (
    <Guide
      path="/docs/aws-setup"
      title="Recommended AWS setup"
      description="Use a dedicated AWS member account for MAR and name it after the GitHub account that owns the repositories you want to review."
      sections={[
        {
          id: "personal-and-organization-repositories",
          label: "Personal & organization repos",
        },
        {
          id: "create-the-member-account",
          label: "Create the member account",
        },
        { id: "before-installing", label: "Before installing" },
        {
          id: "rename-an-existing-account",
          label: "Rename an existing account",
        },
      ]}
    >
      <h2 id="personal-and-organization-repositories">
        Personal and organization repositories
      </h2>
      <p>
        MAR supports{" "}
        <strong>one installation per AWS account across all Regions</strong>.
        Each installation connects to one private GitHub App installation. An
        App installed on a GitHub organization can review its selected
        repositories. To review repositories owned by your personal GitHub
        account as well, use a second AWS account and choose your personal
        account as the GitHub App owner during that setup.
      </p>
      <p>
        Both AWS accounts can be in the same AWS Organization, and both MAR
        installations can appear under the same MAR website account. Your
        personal GitHub user can be the administrator on both.
      </p>
      <p>
        Name each account <code>{"mar-{github-account}"}</code>, using the
        repository owner’s GitHub login. For example, use{" "}
        <code>mar-example-org</code> for the organization{" "}
        <code>example-org</code> and <code>mar-example-user</code> for the
        personal account <code>example-user</code>.
      </p>

      <h2 id="create-the-member-account">Create the member account</h2>
      <ol>
        <li>
          Sign in to the AWS Organizations management account with an authorized
          role. In <strong>AWS accounts</strong>, choose{" "}
          <strong>Add an AWS account</strong> →{" "}
          <strong>Create an AWS account</strong>.
        </li>
        <li>
          Enter the AWS display name and a root email address or alias you
          control that is unique to this AWS account. Wait for it to become
          active and record its 12-digit account ID.
        </li>
        <li>
          In IAM Identity Center, assign your installer user or group to the
          <strong> new member account</strong> using your existing deployment
          permission set. If you use <code>AdministratorAccess</code> for this
          work, assign it on this dedicated account. Wait for the assignment to
          complete and sign in through your AWS access portal.
        </li>
        <li>
          Verify the account ID in the AWS console. If you use the AWS CLI,
          configure an SSO profile for the account and check its ID with{" "}
          <code>
            aws sts get-caller-identity --profile PROFILE --query Account
            --output text
          </code>
          .
        </li>
      </ol>
      <p>
        Use your organization’s account factory if AWS Control Tower manages
        member provisioning.{" "}
        <a href="https://docs.aws.amazon.com/organizations/latest/userguide/orgs_manage_accounts_create.html">
          Create a member account
        </a>{" "}
        ·{" "}
        <a href="https://docs.aws.amazon.com/singlesignon/latest/userguide/assignusers.html">
          Assign IAM Identity Center access
        </a>
      </p>

      <h2 id="before-installing">Before installing</h2>
      <ul>
        <li>
          Check <strong>Installations</strong> in MAR and CloudFormation for any
          existing MAR setup in this AWS account. Continue existing work in its
          original Region.{" "}
          <a href="/docs/troubleshooting#continue-or-repair">
            Continue or repair an installation
          </a>
          .
        </li>
        <li>
          Choose a supported commercial AWS Region with the required Aurora
          PostgreSQL and Fargate capacity. A fresh installation requires at
          least <strong>10 unreserved Lambda concurrency slots</strong> in that
          Region. Use a separate account for installation tests.
        </li>
        <li>
          Have a MAR website account, a GitHub user who can approve the App on
          the intended GitHub account, and provider subscriptions for the
          reviewers and the agents for Normalize and Consolidate (Codex is the
          default for Normalize and Consolidate, or you can choose any other
          connected provider).
        </li>
      </ul>
      <p>
        <a href="/docs/install">Continue to browser installation</a>.
      </p>

      <h2 id="rename-an-existing-account">Rename an existing MAR account</h2>
      <p>
        You can rename an existing AWS account to fit the convention using AWS
        Account Management. Verify the account ID before and after. MAR uses
        that ID, so the installation, review history, and backups stay with the
        account. AWS can take up to four hours to show the new display name
        everywhere. Your CLI profile name is a separate local label.{" "}
        <a href="https://docs.aws.amazon.com/accounts/latest/reference/manage-acct-update-acct-name.html">
          Update the AWS account name
        </a>
      </p>
    </Guide>
  );
}
