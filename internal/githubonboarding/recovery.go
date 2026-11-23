package githubonboarding

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
)

var setupRegion = regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-[0-9]+$`)
var setupAccount = regexp.MustCompile(`^[0-9]{12}$`)
var setupExecutionName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,80}$`)

// Console links point only at this installation's fixed resources. Never turn
// a diagnostic message or an unvalidated saved ARN into a browser destination.
func (p *browserPage) recoveryLinks() {
	if !setupRegion.MatchString(p.Region) {
		return
	}
	base := "https://" + p.Region + ".console.aws.amazon.com/"
	p.StackURL = base + "cloudformation/home?region=" + p.Region + "#/stacks/stackinfo?stackId=MultiAgentReviewerSetup"
	p.BuildLogsURL = base + "codesuite/codebuild/projects/MultiAgentReviewerInstaller/history?region=" + p.Region
	p.WorkflowURL = base + "states/home?region=" + p.Region + "#/statemachines"
	execution := p.Execution
	if execution == "" {
		execution = p.Running
	}
	if execution == "" {
		execution = p.Progress.Execution
	}
	// The exact run ARN contains the AWS account ID: link it only for a viewer
	// already shown this installation's private context.
	id, err := arn.Parse(execution)
	if err != nil || id.Partition != "aws" || id.Service != "states" || id.Region != p.Region || !setupAccount.MatchString(id.AccountID) || p.Installation.Account == "" || id.AccountID != p.Installation.Account || !strings.HasPrefix(id.Resource, "execution:MultiAgentReviewerInstaller:") {
		return
	}
	name := strings.TrimPrefix(id.Resource, "execution:MultiAgentReviewerInstaller:")
	if !setupExecutionName.MatchString(name) {
		return
	}
	p.ExecutionLink = true
	p.WorkflowURL = base + "states/home?region=" + p.Region + "#/v2/executions/details/" + url.PathEscape(execution)
}

// These are MAR-authored explanations, never AWS Cause strings, SDK errors,
// private paths or GitHub credential material.
func SetupFailureMessage(reason string) string {
	switch reason {
	case "native_tool_preparation_failed":
		return "Couldn’t prepare review tools. Your setup progress is saved."
	case "build_capacity_exceeded":
		return "CodeBuild could not start because AWS build capacity or its account quota was exceeded. Check the concurrent-build quota, then resume. No build log may exist."
	case "build_access_denied":
		return "AWS denied permission to start the installation build. Check the workflow role’s CodeBuild access before resuming. No build log may exist."
	case "build_project_missing":
		return "AWS could not find the installation’s CodeBuild project. Check the setup stack before resuming. No build log may exist."
	case "build_configuration_invalid":
		return "CodeBuild rejected the installation build configuration. Check the project and workflow task before resuming. No build log may exist."
	case "build_timed_out":
		return "The installation build reached its time limit, including time spent queued. Check CodeBuild capacity and the workflow task before resuming."
	case "build_failed":
		return "CodeBuild could not start or confirm this installation step. Check the workflow task and build project before resuming; a start or queue failure may have no build log."
	case "preflight_unavailable":
		return "AWS could not complete the administrator check. Check the installation workflow’s permissions and service availability before resuming."
	case "download_expired":
		return "Download access has expired. Open ContinueSetup from your AWS setup stack Outputs to renew access, then resume the existing installation."
	case "connection_proof_conflict", "connection_binding":
		return "MAR could not confirm the original account link for this setup. Keep existing AWS resources and contact MAR support; do not create another GitHub App or repeatedly resume."
	case "connection_aws_identity":
		return "AWS could not verify this setup in the selected account. Check its regional AWS identity access, then resume the existing workflow."
	case "download_binding", "identity_mismatch", "identity_conflict":
		return "Saved installation details do not match the original AWS approval. Check the setup stack and keep the approved administrator and release."
	case "application_exists":
		return "MAR already exists in this AWS account. Open its dashboard from the MultiAgentReviewer stack’s Outputs → ManagementUrl; do not create another GitHub App."
	case "application_inspection_invalid":
		return "AWS could not confirm whether an installation already exists. Check CloudFormation access before resuming."
	case "profile_invalid", "github_response_invalid":
		return "The approved GitHub administrator’s profile could not be verified. Check the original approval and contact MAR support before resuming."
	case "github_not_found", "github_bot", "github_organization":
		return "The approved GitHub identity could not be verified as a personal administrator. Check the original account and AWS approval before continuing."
	case "github_configuration":
		return "MAR’s GitHub profile service is unavailable. Contact MAR support; your AWS installation is kept."
	case "github_retry_unusable", "github_limit", "vendor_limit", "github_unavailable", "download_unavailable", "profile_unavailable":
		return "The administrator check could not finish within the available service or authorization limits. Resume after service recovery, or renew expired download access through your setup stack."
	case "administrator_verification_failed":
		return "MAR could not verify the GitHub administrator approved for this installation."
	case "release_download_failed":
		return "The private installation files could not be downloaded."
	case "release_verification_failed":
		return "The installation files did not pass verification. MAR stopped before deploying them."
	case "release_cache_failed":
		return "The verified installation files could not be saved in your AWS account."
	case "dashboard_deployment_failed":
		return "AWS could not finish creating your MAR dashboard and webhook."
	case "github_connection_failed":
		return "The GitHub App connection could not be completed or verified. Your account choice and any App credentials MAR received are saved."
	case "account_connection_failed":
		return "AWS resources are ready, but MAR could not confirm the automatic account connection. Your GitHub connection and AWS resources are kept. Retry the Finish setup workflow using the instructions below; do not create another installation."
	case "review_infrastructure_failed":
		return "AWS could not finish creating the resources MAR needs to run reviews. Your dashboard and GitHub connection are kept."
	case "lambda_quota_insufficient":
		return "AWS needs at least 10 available unreserved Lambda concurrency slots in this region before installation can continue."
	default:
		return "Installation stopped before this step could be confirmed. Check the AWS run and build logs for the failed operation."
	}
}

func (p *browserPage) attentionGuidance() {
	switch {
	case p.Retry:
		p.Action, p.Next = "Choose Refresh status to check again.", "This page retries automatically. Your AWS installation continues independently."
	case p.ReadOnly && p.ResponseStatus == 405:
		p.Action, p.Next = "Open your MAR dashboard.", "Setup changes are managed from your dashboard."
	case p.WorkflowMissing:
		p.Action, p.Next = "Open the setup stack in CloudFormation and check its status.", "Follow the recovery instructions for that stack. Keep the separate application and storage stacks."
	case p.AccessExpired:
		if p.Active || p.Unconfirmed {
			p.Action, p.Next = "Check the current AWS installation run before renewing access.", "Refresh status until AWS confirms the run has finished. Do not start another execution."
		} else {
			p.Action, p.Next = "Follow the setup-link renewal instructions below using your existing AWS setup stack.", "Reopen ContinueSetup from the stack Outputs after renewal. Your saved account and App are kept."
		}
	case p.Unconfirmed:
		if !p.Authorized || !p.Selected {
			p.Action, p.Next = "Open ContinueSetup from your AWS setup stack Outputs.", "Reconcile the saved request there; do not start a separate installation run."
		} else if p.WorkspaceReady || p.FinishRequested {
			p.Action, p.Next = "Open your MAR dashboard and choose Finish setup.", "MAR reconciles your saved request before starting any new work."
		} else {
			p.Action, p.Next = "Choose Reconcile GitHub setup below.", "MAR checks the saved request before starting any new work."
		}
	case p.ResponseStatus == 403 && !p.Authorized:
		p.Action, p.Next = "Open ContinueSetup from your AWS setup stack Outputs.", "Reopen the protected setup link for this installation. Your saved account and App are kept."
	case p.Progress.Reason == "account_connection_failed":
		p.Action, p.Next = "Retry the automatic account connection using the workflow instructions below.", "The existing AWS resources and GitHub App are retained. This page confirms completion after the MAR account link is saved."
	case p.GitHub.UserAction != "":
		p.Action, p.Next = p.GitHub.UserAction, p.GitHub.Next
	case p.GitHub.WaitingForCallback:
		p.Action, p.Next = "Choose Refresh status to check whether MAR saved your GitHub App.", "If no App is saved by the time shown, resume GitHub setup on this page."
	case p.Definitive:
		p.Action, p.Next = "Check the saved GitHub setup in the AWS build logs below. Do not create another App.", "Correct the reported configuration issue before resuming this installation."
	default:
		p.Action, p.Next = "Open the AWS installation run and build logs below to check what stopped.", "Correct the reported issue, then resume the affected setup step. Completed configuration is kept."
	}
}
