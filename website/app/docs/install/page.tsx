import type { Metadata } from "next";
import type { CSSProperties } from "react";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Install MAR in AWS",
  description:
    "Walk through CloudFormation approval, GitHub App setup, and finishing a Multi-Agent Reviewer installation.",
};

// Excerpt coordinates are pixels in this exact 950×146 screenshot. Recrop them
// whenever the image changes. Lines in one excerpt scale together when the
// column is narrower than lineWidth.
const createStackScreenshot = {
  src: "/install/cloudformation-create-stack.png",
  width: 950,
  height: 146,
};
const createStackExcerpts = [
  {
    lineWidth: 304,
    crops: [
      { x: 12, y: 12, width: 304, height: 34, indent: 0 },
      { x: 316, y: 12, width: 196, height: 34, indent: 33 },
    ],
  },
  {
    lineWidth: 312,
    crops: [{ x: 626, y: 86, width: 312, height: 48, indent: 0 }],
  },
];

export default function InstallGuide() {
  return (
    <Guide
      path="/docs/install"
      title="Install MAR in AWS"
      description="Prepare AWS, connect the GitHub account that owns your repositories, then finish setup in your own MAR dashboard."
      sections={[
        { id: "before-you-start", label: "Before you start" },
        { id: "approve-aws-setup", label: "1. Prepare AWS" },
        { id: "connect-github", label: "2. Connect GitHub" },
        { id: "finish-setup", label: "3. Finish setup" },
      ]}
    >
      <h2 id="before-you-start">Before you start</h2>
      <p>
        <a href="/docs/aws-setup">Prepare your dedicated AWS account</a> and
        note its 12-digit ID and deployment Region. Have the GitHub username of
        the person who will administer the installation. That person must be
        able to approve the GitHub App on the personal account or organization
        you want MAR to review.
      </p>
      <p>
        In the{" "}
        <a href="/account#installations">MAR account’s Installations page</a>,
        choose <strong>Install MAR</strong>. Confirm commercial or
        non-commercial use, the GitHub administrator, the AWS account ID, the
        Region, and how you sign in to AWS, then choose{" "}
        <strong>Continue</strong> and <strong>Open AWS</strong> when the guide
        is ready. If you cancel before finishing setup, use{" "}
        <strong>Clean up setup</strong> on the saved entry in{" "}
        <strong>Installations</strong>.
      </p>

      <h2 id="approve-aws-setup">1. Prepare AWS</h2>
      <ol>
        <li>
          Sign in to the AWS console or choose your account and deployment role
          in IAM Identity Center. Verify the account ID and Region match the MAR
          form. If either differs, return to MAR and open the installation from
          the correct AWS session.
        </li>
        <li>
          In CloudFormation’s <strong>Quick create stack</strong> page, keep the
          name <code>MultiAgentReviewerSetup</code> and the prefilled
          parameters. Treat the{" "}
          <a href="/docs/aws-installation-link">
            installation link and authorizations
          </a>{" "}
          as private.
        </li>
        <li>
          Read the IAM acknowledgment, select the checkbox, and choose{" "}
          <strong>Create stack</strong>. Keep or reopen the original MAR tab to
          see progress. When MAR confirms your dashboard is ready, choose{" "}
          <strong>Continue to GitHub setup</strong> (or{" "}
          <strong>Continue</strong> where shown).
        </li>
      </ol>
      <figure>
        <a
          href={createStackScreenshot.src}
          target="_blank"
          rel="noopener noreferrer"
        >
          <img
            src={createStackScreenshot.src}
            width={createStackScreenshot.width}
            height={createStackScreenshot.height}
            alt="The IAM acknowledgment checkbox and Create stack button in AWS CloudFormation."
          />
        </a>
        {/* Show the checkbox and buttons from the same screenshot at full
            size inline; the screenshot's description already covers them. */}
        <div
          className="docs-capture-detail"
          aria-hidden="true"
          style={
            { "--source-width": createStackScreenshot.width } as CSSProperties
          }
        >
          {createStackExcerpts.map(({ lineWidth, crops }) => (
            <div
              key={crops[0].x}
              style={{ "--line-width": lineWidth } as CSSProperties}
            >
              {crops.map((crop) => (
                <span
                  key={crop.x}
                  style={
                    {
                      "--x": crop.x,
                      "--y": crop.y,
                      "--width": crop.width,
                      "--height": crop.height,
                      "--indent": crop.indent,
                    } as CSSProperties
                  }
                >
                  <img
                    src={createStackScreenshot.src}
                    width={createStackScreenshot.width}
                    height={createStackScreenshot.height}
                    alt=""
                  />
                </span>
              ))}
            </div>
          ))}
        </div>
        <figcaption>
          Select{" "}
          <strong>
            I acknowledge that AWS CloudFormation might create IAM resources
          </strong>
          , then choose <strong>Create stack</strong>, not Create change set.
          AWS may mention custom role names, depending on the release.{" "}
          <a
            className="docs-capture-zoom"
            href={createStackScreenshot.src}
            target="_blank"
            rel="noopener noreferrer"
          >
            Open full-size screenshot ↗
          </a>
        </figcaption>
      </figure>
      <p className="docs-callout">
        <strong>Heads up:</strong> A <code>CREATE_COMPLETE</code> setup stack
        only confirms AWS created the setup controls. Use{" "}
        <strong>Outputs → ContinueSetup</strong> on{" "}
        <code>MultiAgentReviewerSetup</code> to confirm the overall stage.{" "}
        <a href="/docs/troubleshooting#check-cloudformation">
          Check CloudFormation and resume progress
        </a>
        .
      </p>
      <h3>What the IAM acknowledgment authorizes</h3>
      <p>
        CloudFormation creates IAM roles and policies in your AWS account for
        the setup workflow and the services MAR runs. The customer-owned
        CodeBuild role <code>MultiAgentReviewerInstallation</code> can create
        and update the MAR stacks and manage their IAM roles. Some grants use{" "}
        <code>Resource: &quot;*&quot;</code> and can affect existing data and
        workloads across your AWS account, including resources unrelated to MAR.
      </p>
      <p>
        Examples include reading, changing, or deleting S3 data and Secrets
        Manager secrets, changing KMS key policies or AWS Backup vault access
        policies, and stopping ECS tasks. The role can also modify existing
        Lambda functions, Step Functions workflows, and CodeBuild projects.
        Modified workloads can run with their existing execution roles, which
        may have permissions beyond the installer role. Effective access depends
        on applicable AWS policies, including KMS key policies.
      </p>
      <p>
        These examples cover only part of the role’s permissions. Before
        approving the stack, have your AWS administrator review the full{" "}
        <code>CustomerInstallation</code> policy under{" "}
        <code>Resources → InstallerRole</code> in the installer template used by
        your CloudFormation <strong>Quick create stack</strong> link. Once setup
        completes, MAR automatically removes the{" "}
        <code>CustomerInstallation</code> inline policy from{" "}
        <code>MultiAgentReviewerInstallation</code>. Use a dedicated AWS account
        for MAR.
      </p>
      <p>
        The acknowledgment includes permission to create named IAM resources
        when the template uses them (<code>CAPABILITY_NAMED_IAM</code>). AWS
        uses the roles in your account and keeps your AWS credentials in the AWS
        sign-in flow.{" "}
        <a href="https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/control-access-with-iam.html#using-iam-capabilities">
          AWS CloudFormation IAM capabilities
        </a>
      </p>

      <h2 id="connect-github">2. Connect GitHub</h2>
      <ol>
        <li>
          On your private setup page, choose{" "}
          <strong>My personal account</strong> or{" "}
          <strong>An organization</strong> based on who owns the repositories.
          Your GitHub administrator is the personal user you confirmed earlier.
        </li>
        <li>
          Continue to GitHub to create the private App. Install it on the
          selected account and grant access to the repositories you want
          reviewed. GitHub returns you to setup.
        </li>
        <li>
          Once MAR confirms repository access, choose <strong>Continue</strong>.
          To add more repositories later, change the App installation’s
          repository selection in GitHub.
        </li>
      </ol>

      <h2 id="finish-setup">3. Finish setup</h2>
      <p>
        Sign in to your MAR dashboard with the approved GitHub user and choose{" "}
        <strong>Finish setup</strong>. AWS creates the remaining resources and
        links this installation to your original MAR account. When setup is
        complete, continue to your workspace, configure the reviewers and
        connect the required provider accounts.
      </p>
      <p>
        Next: <a href="/docs/reviews#first-review">Run your first review →</a>
      </p>
    </Guide>
  );
}
