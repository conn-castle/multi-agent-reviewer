package githubonboarding

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

const SetupPrefix = "/multi-agent-reviewer/setup/"
const setupCookie = "__Host-mar-setup"

var (
	ErrInstallationIdentityMissing = errors.New("Installation identity is missing. Ask the operator to restore /multi-agent-reviewer/setup/identity in Systems Manager Parameter Store.")
	ErrInstallationProgressMissing = errors.New("Installation progress is missing. Ask the operator to restore /multi-agent-reviewer/setup/progress in Systems Manager Parameter Store.")
)

type BrowserIdentity struct {
	Account string                `json:"account"`
	Region  string                `json:"region"`
	Admin   managementconfig.User `json:"admin"`
	Release string                `json:"release"`
}

// installation is the approved identity shown in the page header.
func (i BrowserIdentity) installation() branding.Installation {
	return branding.Installation{Account: i.Account, Region: i.Region, Administrator: i.Admin.Login}
}

type BrowserAttempt struct {
	Digest  string `json:"digest"`
	Expires int64  `json:"expires"`
}
type BrowserProgress struct {
	Execution string    `json:"execution,omitempty"`
	Phase     string    `json:"phase"`
	Message   string    `json:"message"`
	Release   string    `json:"release"`
	Updated   time.Time `json:"updated"`
	RetryAt   string    `json:"retry_at,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

// ReadSetup decodes an exact trusted setup key; it never lists secrets or
// mistakes a service failure for an absent record.
func ReadSetup(ctx context.Context, p Parameters, key string, dest any) error {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(SetupPrefix + key), WithDecryption: aws.Bool(true)})
	if managementconfig.ParameterNotFound(err) {
		return managementconfig.ErrMissing
	}
	if err != nil {
		return awsFailure(ctx, "setup_read_failed", "SSM", "GetParameter", "setup record", err, "Installation status could not be read (%s)")
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil || len(*out.Parameter.Value) > 4096 || json.Unmarshal([]byte(*out.Parameter.Value), dest) != nil {
		return fail("setup_invalid", "Stored installation state is invalid; inspect setup logs in AWS", nil)
	}
	return nil
}
func WriteSetup(ctx context.Context, p Parameters, key string, value any, replace bool) error {
	return putSetup(ctx, p, key, value, replace, false)
}

// CreateSetup is SSM's atomic create-if-absent. An existing record is kept and
// is not an error; every other failure is returned like WriteSetup.
func CreateSetup(ctx context.Context, p Parameters, key string, value any) error {
	return putSetup(ctx, p, key, value, false, true)
}

func putSetup(ctx context.Context, p Parameters, key string, value any, replace, keepExisting bool) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 4096 {
		return fail("setup_invalid", "Installation state could not be encoded", err)
	}
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(SetupPrefix + key), Value: aws.String(string(raw)), Type: types.ParameterTypeSecureString, Overwrite: aws.Bool(replace)})
	var exists *types.ParameterAlreadyExists
	if err == nil || (keepExisting && errors.As(err, &exists)) {
		return nil
	}
	return awsFailure(ctx, "setup_write_failed", "SSM", "PutParameter", "setup record", err, "Installation state could not be saved (%s)")
}

func SetupDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BrowserSetup exposes only lookup, frozen owner selection and safe progress.
// Deployment completion is a separate CSRF-protected management operation
// available only to the GitHub-authenticated, AWS-approved numeric owner.
type BrowserSetup struct {
	Parameters managementconfig.Parameters
	Now        func() time.Time
	Start      func(context.Context) error
	Status     func(context.Context) (BuildStatus, error)
	// Final serves the full management function after the final AWS update
	// replaces bootstrap: the same progress view, read-only, until and after
	// AWS reports completion.
	Final bool
}

func (h BrowserSetup) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

type browserPage struct {
	Installation                                        branding.Installation
	Welcome                                             bool
	CheckedAt                                           string
	Message, Token, Origin, Onboarding                  string
	ProfileRecovery                                     string
	WorkflowStatus                                      string
	Execution, WorkflowURL, BuildLogsURL, StackURL      string
	Active                                              bool
	Identity                                            BrowserIdentity
	Progress                                            BrowserProgress
	Candidate                                           *managementconfig.User
	Authorized, Selected, ShowRenewalSteps, Unconfirmed bool
	WorkspaceReady                                      bool
	GitHubReturned                                      bool
	ShowStatus                                          bool
	Owner                                               Owner
	GitHub                                              page
	Kind, OrganizationName, RequestID                   string
	ResponseStatus                                      int
	// FinishRequested records the approved administrator's Finish setup
	// confirmation for this release (written before the final workflow).
	FinishRequested bool
	Region          string
	// ReadOnly hides setup forms once the full management function serves.
	ReadOnly bool
	// Running is the running installer execution's ARN, if any, and Started
	// AWS's start time for the reported execution.
	Running string
	Started time.Time
	// Now is this response's clock, which the page's estimate continues from.
	Now time.Time
	// Retry marks a transient status read failure on a GET, which keeps
	// automatic refresh going (also without JavaScript).
	Retry bool
	// Definitive marks a GitHub setup answer automatic refresh cannot
	// change, such as an expired or mismatched request. Manual refresh stays.
	Definitive bool
	// The rendered step, derived from the state above by view.
	Poll, Attention, FormError, Deploying, Finished, Busy, Confirmed bool
	WorkflowMissing, AccessExpired                                   bool
	ExecutionLink                                                    bool
	CanChooseOwner                                                   bool
	ApprovalPending, ContinueGitHub, VerifyRepositories              bool
	VerifyingRepositories                                            bool
	Heading, Description, Action, Next, WaitLabel, StepLabel         string
	Steps                                                            []branding.Step
	// Estimate shows Finish setup's time-only estimate for the running
	// execution; EstimateNote is its text without JavaScript.
	Estimate                     bool
	EstimateSeconds              int
	EstimateNote                 string
	EstimateStarted, EstimateNow int64
}

// githubConnected identifies phases that no longer need setup-link authority.
func githubConnected(phase string) bool {
	return phase == "confirm_installation" || phase == "completing" || phase == "linking_account" || phase == "complete"
}

func awaitingGitHubApproval(phase string) bool {
	return phase == string(AwaitingAppApproval) || phase == string(AwaitingRepositoryApproval)
}

// preDashboard lists installer phases before the dashboard endpoints exist.
var preDashboard = map[string]bool{"starting": true, "verifying_administrator": true, "waiting_github": true, "downloading": true, "installing": true}

// view derives the current installation step from canonical setup state.
// Only reported phases mark steps complete.
func (p *browserPage) view() {
	phase := p.Progress.Phase
	stopped := phase == "failed" || phase == "paused"
	// A stop after Finish setup was confirmed belongs to the final step;
	// GitHub was already verified.
	p.WorkspaceReady = githubConnected(phase) || (stopped && p.FinishRequested)
	// Lookup and owner form errors stay with the form; every other failure is
	// a status that needs attention.
	// Installer progress names the execution that wrote it, and a stop is
	// recorded while that execution is still shutting down. Only a different
	// running execution is new work (a retry, or Finish setup after GitHub);
	// a missing identity on either side never counts as one.
	newRun := p.Active && p.Running != "" && p.Progress.Execution != "" && p.Running != p.Progress.Execution
	retrying := newRun && stopped
	pendingFinish := p.FinishRequested && newRun && (phase == "confirm_installation" || stopped)
	p.Attention = (p.ResponseStatus >= 400 && !p.FormError) || p.WorkflowStatus != "" || p.WorkflowMissing || p.AccessExpired || p.Unconfirmed || (stopped && !retrying)
	p.ApprovalPending = awaitingGitHubApproval(phase) && !p.Attention
	p.ContinueGitHub = p.ApprovalPending && !p.Active && phase == string(AwaitingAppApproval) && p.GitHub.Waiting
	p.VerifyRepositories = p.ApprovalPending && !p.Active && phase == string(AwaitingRepositoryApproval) && p.GitHub.InstallURL != ""
	_, executionName, _ := strings.Cut(p.Running, ":execution:MultiAgentReviewerInstaller:")
	githubRun := strings.HasPrefix(executionName, "github-")
	reportedVerification := phase == "verifying_github_repositories" && p.Running != "" && p.Running == p.Progress.Execution
	p.VerifyingRepositories = !p.Attention && p.Active && p.GitHub.InstallURL != "" &&
		(reportedVerification || (githubRun && (p.GitHubReturned || phase == string(AwaitingRepositoryApproval) || phase == "verifying_github_repositories")))
	p.Finished = phase == "complete" && !p.Attention
	// The final workflow may not have reported completing yet.
	p.Deploying = !p.Attention && (phase == "completing" || phase == "linking_account" || pendingFinish)
	if retrying {
		// The previous attempt's GitHub link is not current until the retry
		// reports connecting GitHub again.
		p.Onboarding = ""
	}
	// Automatic refresh never reloads over the owner form, which a user may
	// be typing in.
	p.CanChooseOwner = p.Authorized && !p.ReadOnly && !p.Selected && (phase == "connect_github" || phase == "connecting_github") && (!p.Attention || p.FormError)
	ownerForm := p.CanChooseOwner
	p.Poll = (p.Authorized && p.Active && p.Selected) || p.Deploying || (p.Active && (preDashboard[phase] || stopped) && !ownerForm) || (p.Retry && !ownerForm)
	if p.Finished || p.Definitive || (p.WorkspaceReady && !p.Deploying && !p.Attention && !p.FinishRequested) {
		p.Poll = false
	}
	p.ShowStatus = (!p.CanChooseOwner || p.Attention) && !p.Finished
	p.ShowRenewalSteps = p.ShowRenewalSteps && !p.WorkspaceReady
	p.Description = p.Message
	// The step each reported phase belongs to. A stopped phase belongs to
	// GitHub once an owner was chosen (GitHub setup requires one) and to AWS
	// before; without authorization the owner is unknown. Unknown phases
	// confirm nothing.
	current, done := -1, 0
	switch {
	case p.Finished:
		current, done = -1, 3
	case p.WorkspaceReady:
		// Includes a completion that a later workflow left needing attention.
		current, done = 2, 2
		if !p.Deploying && !p.Attention && !p.FinishRequested {
			current = 1
		}
	case phase == "connect_github" || phase == "connecting_github" || phase == "verifying_github_repositories" || awaitingGitHubApproval(phase) || (stopped && p.Selected):
		current, done = 1, 1
	case preDashboard[phase] || (stopped && p.Authorized):
		current, done = 0, 0
	}
	admin := "your approved GitHub account"
	if p.Identity.Admin.Login != "" {
		admin = "@" + p.Identity.Admin.Login
	}
	switch {
	case p.Attention:
		p.attentionGuidance()
		p.Heading = "Setup needs attention"
		if stopped && p.Active {
			// The run that reported the stop is still shutting down.
			p.WaitLabel = "Waiting for AWS to finish stopping this run"
		}
	case p.Finished:
		p.Confirmed = true
		p.Heading = "Your AWS resources are ready."
		p.Description = "AWS resources are ready, GitHub is connected, and this installation is linked to your MAR account. Continue to your workspace to connect the providers for your reviews."
		p.Action, p.Next = "Continue to your workspace.", "Sign in to the required review providers, then start your first review."
	case p.Deploying && phase == "linking_account":
		p.Busy = true
		p.Heading = "Linking your MAR account."
		p.Description = "Your AWS resources and GitHub connection are ready. MAR is securely linking this installation to the account you started setup from."
		p.Action, p.Next = "None.", "This page confirms when setup is complete. You won’t need to approve another account connection."
		p.WaitLabel = "Confirming your MAR account connection"
	case p.Deploying:
		p.Busy = true
		p.Heading = "Finishing setup in AWS."
		p.Description = "Your dashboard and GitHub connection are ready. AWS is now creating the remaining resources MAR needs to run reviews."
		p.Action, p.Next = "None.", "This page shows when AWS confirms setup is complete."
		p.WaitLabel = "Creating resources for reviews"
	case phase == "confirm_installation":
		// GitHub is verified; what remains is Finish setup in the dashboard.
		p.Confirmed = true
		p.Heading = "GitHub is connected."
		p.Description = "MAR has verified repository access and saved your GitHub connection in AWS. Continue when you’re ready to finish setup."
		p.Action, p.Next = "Choose Continue.", "Sign in to your MAR dashboard as "+admin+", then choose Finish setup."
	case retrying && p.Selected:
		p.Busy = true
		p.Heading = "Preparing GitHub App setup."
		p.Description = "Your choice of @" + p.Owner.Login + " is saved. MAR is retrying the App configuration in your AWS account."
		p.Action, p.Next = "Stay on this page. It updates automatically.", "If MAR still needs App creation approval, choose Create GitHub App when it appears."
		p.WaitLabel = "Preparing the GitHub App configuration"
	case preDashboard[phase] && !p.Active:
		// The last report is before the dashboard and no installer run is
		// working on it now.
		p.Heading = "Your MAR dashboard isn’t ready yet."
		p.Action, p.Next = "Open ContinueSetup in your AWS setup stack Outputs to check progress or resume installation.", "Connect GitHub here when AWS reports that your dashboard is ready."
	case preDashboard[phase] || (retrying && p.Authorized):
		p.Busy = true
		p.Heading = "Preparing your MAR dashboard."
		p.Action, p.Next = "None.", "Connect GitHub here when AWS reports that your dashboard is ready."
		p.WaitLabel = "Creating your MAR dashboard in AWS"
		updates := " This page updates when it reports progress."
		if ownerForm {
			// Automatic refresh stays off over the owner form.
			p.Next = "Reload this page to check progress, then connect GitHub here once your dashboard is ready."
			updates = " Reload this page to check its progress."
		}
		if retrying {
			p.Description = "AWS is retrying the installation after the earlier stop." + updates
		}
	case retrying:
		p.Busy = true
		p.Heading = "AWS is retrying your installation."
		p.Description = "A new attempt is running in AWS after the earlier stop. This page updates when it reports progress."
		p.WaitLabel = "Waiting for AWS to report progress"
	case !p.Authorized:
		p.Heading = "Continue from your AWS setup stack."
	case !p.Selected && p.Candidate != nil:
		p.Heading = "Is this the right GitHub account?"
		p.Description = "Confirm where you want to create and install the GitHub App."
		p.Action, p.Next = "Check the account below and choose Use this account.", "Stay on this page for the Create GitHub App button. You’ll approve creation on GitHub."
	case !p.Selected:
		p.Heading = "Connect your repositories."
		p.Description = "Choose the personal account or organization whose repositories you want MAR to review."
		p.Action, p.Next = "Use your personal account or look up an organization.", "Confirm the GitHub account, then install the App on GitHub."
	case p.GitHub.Saved && p.Active:
		p.Busy = true
		p.Heading = "Confirming your GitHub connection."
		p.Description = "Your GitHub App is saved in AWS. AWS is finishing its connection to your repositories."
		p.Action, p.Next = "None.", "This page confirms when GitHub is connected. Then choose Continue to finish setup."
		p.WaitLabel = "Saving your GitHub connection"
	case p.GitHub.Saved:
		p.Heading = "Resume GitHub setup."
		p.Description = "Your GitHub App is saved in AWS, but setup isn’t running. Resume GitHub setup to finish connecting it; MAR won’t create another App."
		p.Action, p.Next = "Choose Resume GitHub setup.", "AWS finishes connecting your saved GitHub App."
	case p.ContinueGitHub:
		p.Heading = "Your GitHub App was created."
		p.Description = "MAR saved the App credentials. Continue to verify the App in AWS."
	case p.GitHub.Waiting:
		p.Busy = true
		p.Heading = "Saving your GitHub App."
		p.Description = "GitHub has created your App. Your AWS installation is saving and verifying its credentials."
		p.Action, p.Next = "Stay on this page. It updates automatically.", "When verification finishes, choose which repositories MAR can access."
	case p.VerifyingRepositories:
		p.Busy = true
		p.Heading = "Verifying repository access."
		p.Description = "AWS is checking which repositories your GitHub App can access."
		p.Action, p.Next = "None.", "This page confirms when GitHub is connected. Then choose Continue to finish setup."
		p.WaitLabel = "Checking repository access · Updates every 5 seconds"
	case p.GitHubReturned && p.VerifyRepositories:
		p.Heading = "Verify repository access."
		p.Description = "Choose Verify repository access to continue. If GitHub requested organization approval, come back after it’s granted."
		if p.Message == RepositoryAccessNotFound {
			p.Description = p.Message
		}
	case p.VerifyRepositories:
		p.Heading = "Choose repositories on GitHub."
		p.Description = "Your GitHub App is ready. Open GitHub, select the repositories MAR can review, and approve access. GitHub will bring you back to verify access."
	case p.GitHub.InstallURL != "":
		p.Heading = "Your GitHub App is ready."
		p.Description = "Your private GitHub App is saved in AWS. Next, you can add MAR’s optional icon, then choose the repositories MAR can review."
		p.Action, p.Next = "Choose Continue GitHub setup.", "Add MAR’s icon or skip it, then choose repositories on GitHub. GitHub brings you back here after approval."
	case p.GitHub.Action != "":
		p.Heading = "Create your GitHub App."
		p.Description = "MAR is waiting for you to approve App creation on GitHub. Choose Create GitHub App to open the approval page."
	case p.Active:
		p.Busy = true
		p.Heading = "Preparing GitHub App setup."
		p.Description = "Your choice of @" + p.Owner.Login + " is saved. MAR is preparing the App configuration in your AWS account."
		p.Action, p.Next = "Stay on this page. It updates automatically.", "Choose Create GitHub App when it appears, then approve creation on GitHub."
		p.WaitLabel = "Preparing the GitHub App configuration"
	default:
		p.Heading = "Resume GitHub setup."
	}
	p.Steps, p.StepLabel = branding.Steps(current, done), branding.StepLabel(current, done)
	if current == 1 && done == 1 && !p.Attention && (p.GitHub.Action != "" || p.VerifyRepositories) {
		p.Steps[current].State = "Action required"
	}
	// Finish setup's elapsed time is measured from AWS's start of the running
	// execution, so reloads keep it and a retry starts over. It is a time
	// estimate only: AWS completion is shown solely by its report.
	p.Estimate = p.Deploying && p.Active && p.Running != "" && !p.Started.IsZero()
	if p.Estimate {
		measured := branding.InstallTimings().Completing
		budget := time.Duration(measured) * 1500 * time.Millisecond
		p.EstimateSeconds, p.EstimateStarted, p.EstimateNow = measured, p.Started.UnixMilli(), p.Now.UnixMilli()
		p.EstimateNote = fmt.Sprintf("Usually about %d–%d minutes", (measured+59)/60, int(math.Ceil(budget.Minutes())))
		if p.Now.Sub(p.Started) >= budget {
			p.EstimateNote = "Taking longer than estimated · Still checking AWS"
		}
	}
}

//go:embed browser.html
var browserHTML string

//go:embed setup.css
var setupCSS []byte

//go:embed browser.js
var browserScript []byte

var browserPageTemplate = template.Must(template.New("browser-setup").Parse(browserHTML + branding.Templates + branding.Journey))

func (h BrowserSetup) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; script-src 'self'; connect-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; form-action 'self' https://github.com; base-uri 'none'; frame-ancestors 'none'")
	if r.URL.Path == "/setup/status.js" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(browserScript)
		return
	}
	p := browserPage{Kind: "User", Region: os.Getenv("AWS_REGION"), GitHubReturned: r.URL.Query().Get("github") == "returned"}
	for _, attr := range logctx.Attrs(r.Context()) {
		if attr.Key == logctx.HTTPRequestID {
			p.RequestID = attr.Value.String()
		}
	}
	icon := r.URL.Path == "/setup/icon"
	createApp := r.URL.Path == "/setup/create-app"
	// Every setup response, including redirects and the icon page, is logged
	// with the same fields.
	logResponse := func(status int, githubAction string) {
		slog.DebugContext(r.Context(), "browser_setup_response", "method", r.Method, "route", r.URL.Path, "response_status", status, "authorized", p.Authorized, "selected", p.Selected, "phase", p.Progress.Phase, "workflow_status", p.WorkflowStatus, "workflow_active", p.Active, "github_link_ready", p.Onboarding != "", "github_action", githubAction, "workspace_ready", p.WorkspaceReady, "finish_requested", p.FinishRequested)
	}
	render := func(status int) {
		p.Installation = branding.InstallationFrom(r.Context())
		if p.Authorized {
			p.Installation = p.Identity.installation()
		}
		p.Now = h.now()
		p.CheckedAt = p.Now.UTC().Format("15:04:05 UTC")
		p.ResponseStatus = status
		p.FormError = status >= 400 && r.Method == http.MethodPost && p.Authorized && !p.Selected && (p.Progress.Phase == "connect_github" || p.Progress.Phase == "connecting_github")
		p.recoveryLinks()
		p.view()
		if p.Welcome {
			p.Heading = "Welcome to your MAR installation."
			p.Poll = false
		}
		githubAction := "none"
		switch {
		case p.GitHub.Action != "":
			githubAction = "create_app"
		case p.GitHub.InstallURL != "":
			githubAction = "select_repositories"
		case p.GitHub.Waiting:
			githubAction = "saving_credentials"
		case p.GitHub.Saved:
			githubAction = "credentials_saved"
		}
		// The optional icon page is offered only for a verified saved App; every
		// other state belongs to the installation status. A failure is answered
		// here, so a later successful read can't hide it.
		if icon && status < 400 {
			logResponse(http.StatusSeeOther, githubAction)
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		logResponse(status, githubAction)
		w.WriteHeader(status)
		if err := browserPageTemplate.Execute(w, p); err != nil {
			slog.ErrorContext(r.Context(), "browser_setup_render_failed", "reason", "template_failed")
		}
	}
	failed := func(err error) {
		slog.ErrorContext(r.Context(), "browser_setup_failed", errorAttrs(err)...)
		p.Message = "Installation state could not be checked. Retry shortly; if it persists, inspect the setup logs in AWS."
		var typed *Error
		switch {
		case errors.Is(err, ErrInstallationIdentityMissing):
			p.Message = ErrInstallationIdentityMissing.Error()
		case errors.Is(err, ErrInstallationProgressMissing):
			p.Message = ErrInstallationProgressMissing.Error()
		case errors.As(err, &typed) && typed.Reason == "setup_build_busy":
			p.Message = "Another installation start is being recorded. Refresh status and retry this same step."
		}
		p.Retry = r.Method == http.MethodGet
		render(503)
	}
	if r.URL.Path != "/setup" && r.URL.Path != "/setup/lookup" && r.URL.Path != "/setup/owner" && r.URL.Path != "/setup/welcome" && !icon && !createApp {
		http.NotFound(w, r)
		return
	}
	if icon && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "This address accepts GET requests only.", http.StatusMethodNotAllowed)
		return
	}
	if createApp && r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "This address accepts POST requests only.", http.StatusMethodNotAllowed)
		return
	}
	p.ReadOnly = h.Final
	if r.URL.Query().Has("token") {
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	if err := ReadSetup(r.Context(), h.Parameters, "progress", &p.Progress); err != nil {
		if errors.Is(err, managementconfig.ErrMissing) && h.Final {
			failed(ErrInstallationProgressMissing)
			return
		}
		if errors.Is(err, managementconfig.ErrMissing) {
			p.Message = "Setup has not started. Continue from the installation stack in AWS."
			render(503)
		} else {
			failed(err)
		}
		return
	}
	p.Message = p.Progress.Message
	if githubConnected(p.Progress.Phase) && r.Method == http.MethodGet && r.URL.Query().Has("token") {
		// Completion is public. Remove the setup bearer from the address bar
		// without redeeming or judging it.
		http.Redirect(w, r, "/setup", 303)
		return
	}
	if h.Final && r.Method != http.MethodGet {
		// Setup choices belong to bootstrap; the full function only reports.
		w.Header().Set("Allow", "GET")
		p.Message = "Setup changes are no longer accepted here. Continue in your MAR dashboard."
		render(405)
		return
	}
	p.Active = false
	var status string
	if h.Status != nil {
		build, err := h.Status(r.Context())
		if err != nil {
			failed(err)
			return
		}
		status, p.Running, p.Execution, p.Started = build.State, build.Running, build.Execution, build.StartedAt
		p.Active = status == "RUNNING"
		if status == "FAILED" || status == "TIMED_OUT" || status == "ABORTED" {
			p.WorkflowStatus = status
			p.Message = SetupFailureMessage(p.Progress.Reason)
		}
		if status == "START_UNCONFIRMED" {
			p.Unconfirmed = true
			p.Message = "AWS has not confirmed an installation start. Inspect the workflow and build logs. For GitHub setup, use Reconcile GitHub setup below to retry its saved execution. For installation completion, open your MAR dashboard and choose Finish setup to reconcile that saved request. Do not manually start a different execution."
		}
		if status == "WORKFLOW_MISSING" {
			p.WorkflowMissing = true
			p.Message = "The installation workflow no longer exists. Check the setup stack in CloudFormation. If it is ROLLBACK_COMPLETE, delete only that rolled-back setup stack, then open your saved installation in MAR and choose Retry installation. Keep the separate application and storage stacks."
		}
		if status == "SUCCEEDED" {
			// A run reports its final phase before it ends, so it may have
			// finished after the progress read above. Read it again before
			// deriving anything from it. A failed run needs no re-read: its
			// stopped status already needs attention.
			if err := ReadSetup(r.Context(), h.Parameters, "progress", &p.Progress); err != nil {
				failed(err)
				return
			}
			p.Message = p.Progress.Message
			if githubConnected(p.Progress.Phase) && r.Method == http.MethodGet && r.URL.Query().Has("token") {
				http.Redirect(w, r, "/setup", 303)
				return
			}
		}
	}
	if p.Progress.Phase == "complete" {
		identity, err := SetupInstallation(r, h.Parameters, h.now())
		if err != nil {
			failed(err)
			return
		}
		if identity.Account != "" {
			r = r.WithContext(branding.WithInstallation(r.Context(), identity))
		}

		render(200)
		return
	}
	// Finish setup is confirmed for this release before the final workflow
	// reports progress, so the page shows that work rather than the step
	// before it.
	if p.Progress.Phase == "confirm_installation" || p.Progress.Phase == "failed" || p.Progress.Phase == "paused" {
		var confirmation string
		err := ReadSetup(r.Context(), h.Parameters, "complete", &confirmation)
		if err != nil && !errors.Is(err, managementconfig.ErrMissing) {
			failed(err)
			return
		}
		p.FinishRequested = err == nil && confirmation != "" && confirmation == p.Progress.Release
	}
	if p.FinishRequested && r.Method == http.MethodGet && r.URL.Query().Has("token") {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	var attempt BrowserAttempt
	if err := ReadSetup(r.Context(), h.Parameters, "attempt", &attempt); err != nil {
		failed(err)
		return
	}
	now := h.now().Unix()
	expired := now >= attempt.Expires
	var expiredMessage string
	p.AccessExpired = expired && !githubConnected(p.Progress.Phase) && !p.FinishRequested
	if p.AccessExpired {
		const notice = "Setup authorization expired after 24 hours."
		if status == "RUNNING" || status == "START_UNCONFIRMED" {
			expiredMessage = notice + " Wait for the current AWS workflow execution to finish or reconcile its status before renewing access. Do not start another execution. Refresh status to check again."
		} else {
			p.ShowRenewalSteps = status != "WORKFLOW_MISSING"
			expiredMessage = notice + " Check the setup stack in CloudFormation. If it is CREATE_COMPLETE or UPDATE_COMPLETE and no installation execution is running, renew access through its Workflow output using the steps below, then reopen ContinueSetup. If it is ROLLBACK_COMPLETE, delete only that rolled-back setup stack and choose Retry installation from your saved MAR setup. Keep the separate application and storage stacks."

		}
	}
	token := r.URL.Query().Get("token")
	if token != "" {
		if r.Method != "GET" || !statePattern.MatchString(token) || expired || subtle.ConstantTimeCompare([]byte(SetupDigest(token)), []byte(attempt.Digest)) != 1 {
			p.Message = "This setup link is invalid. Open ContinueSetup in your AWS setup stack Outputs."
			if expired {
				p.Message = expiredMessage
			}
			render(403)
			return
		}
		destination := "/setup"
		if p.Progress.Phase == "connect_github" {
			var owner Owner
			if err := ReadSetup(r.Context(), h.Parameters, "selection", &owner); errors.Is(err, managementconfig.ErrMissing) {
				destination = "/setup/welcome"
			} else if err != nil {
				failed(err)
				return
			}
		}
		http.SetCookie(w, &http.Cookie{Name: setupCookie, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(attempt.Expires - now)})
		http.Redirect(w, r, destination, 303)
		return
	}
	c, err := r.Cookie(setupCookie)
	p.Authorized = status != "WORKFLOW_MISSING" && err == nil && statePattern.MatchString(c.Value) && !expired && subtle.ConstantTimeCompare([]byte(SetupDigest(c.Value)), []byte(attempt.Digest)) == 1
	if !p.Authorized {
		if p.AccessExpired {
			p.Message = expiredMessage
		} else if status != "START_UNCONFIRMED" && status != "WORKFLOW_MISSING" && !h.Final && !p.FinishRequested && !githubConnected(p.Progress.Phase) {
			// Only GitHub setup needs this browser's authorization; the
			// read-only function and later steps never do.
			p.Message += " Open ContinueSetup in your AWS setup stack Outputs to authorize this browser and continue GitHub setup."
		}
		if r.Method != "GET" {
			if !expired && status != "START_UNCONFIRMED" && status != "WORKFLOW_MISSING" {
				p.Message = "Open ContinueSetup in your AWS setup stack Outputs."
			}
			render(403)
		} else {
			render(200)
		}
		return
	}
	if err := ReadSetup(r.Context(), h.Parameters, "identity", &p.Identity); err != nil {
		if errors.Is(err, managementconfig.ErrMissing) {
			err = ErrInstallationIdentityMissing
		}
		failed(err)
		return
	}

	var selected Owner
	err = ReadSetup(r.Context(), h.Parameters, "selection", &selected)
	if err != nil && !errors.Is(err, managementconfig.ErrMissing) {
		failed(err)
		return
	}
	p.Selected = err == nil
	p.Owner = selected
	if r.URL.Path == "/setup/welcome" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			render(405)
			return
		}
		if p.Progress.Phase != "connect_github" || p.Selected {
			http.Redirect(w, r, "/setup", 303)
			return
		}
		p.Welcome = true
		render(200)
		return
	}
	var state string
	err = ReadSetup(r.Context(), h.Parameters, "onboarding", &state)
	if err == nil && statePattern.MatchString(state) {
		p.Onboarding = "/github/setup?state=" + state
	} else if err != nil && !errors.Is(err, managementconfig.ErrMissing) {
		failed(err)
		return
	}
	if r.Method == http.MethodPost {
		origin, err := managementconfig.LoadOrigin(r.Context(), h.Parameters)
		if err != nil {
			failed(err)
			return
		}
		if r.Header.Get("Origin") != origin {
			p.Message = "Request origin did not match this installation."
			render(http.StatusForbidden)
			return
		}
		var maxFormBytes int64 = 4096
		if createApp {
			maxFormBytes = 16384
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || r.ParseForm() != nil {
			p.Message = "Invalid form submission."
			render(http.StatusBadRequest)
			return
		}
	}
	if createApp && r.URL.Query().Get("state") != state {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if createApp || (r.Method == http.MethodGet && (r.URL.Path == "/setup" || icon)) {
		p.view()
		if p.Onboarding != "" && p.Selected && !p.WorkspaceReady && !p.Attention && !h.Final {
			onboarding := Handler{Parameters: h.Parameters, Now: h.Now}
			if h.Status != nil && !p.ApprovalPending {
				// Reuse this request's confirmed workflow status instead of
				// making a second set of AWS reads for the same page.
				onboarding.Status = func(context.Context) (BuildStatus, error) {
					return BuildStatus{State: status, Running: p.Running}, nil
				}
			}
			req, err := onboarding.loadRequest(r.Context(), state)
			var typed *Error
			if errors.As(err, &typed) && typed.Reason == "request_missing" {
				// Connect removes the request last, after a connection or for
				// a replaced attempt. Saved credentials (read after the
				// request) mean GitHub is being connected; otherwise this
				// link is no longer current.
				saved, savedErr := onboarding.credentialsSaved(r.Context())
				if savedErr != nil {
					failed(savedErr)
					return
				}
				p.GitHub.Saved = saved
				if !saved {
					p.Onboarding = ""
				}
				render(200)
				return
			}
			if errors.As(err, &typed) && typed.Reason == "request_read_failed" {
				failed(err)
				return
			}
			// This page is authorized by the setup cookie, so an expired
			// request may still resume its saved App; offer never offers
			// creation for one. Its approved bindings must match exactly.
			if err != nil || !req.wellFormed() || req.OwnerType != p.Owner.Type || !strings.EqualFold(req.Owner, p.Owner.Login) || !strings.EqualFold(req.Admin, p.Identity.Admin.Login) || req.OwnerID != p.Owner.ID || req.AdminID != p.Identity.Admin.ID {
				slog.ErrorContext(r.Context(), "browser_setup_failed", errorAttrs(fail("onboarding_request_mismatch", "GitHub setup request does not match the approved installation", err))...)
				p.Message = "The saved GitHub setup request doesn’t match this installation’s approved GitHub account and administrator, so MAR won’t continue it. Inspect the setup logs in AWS before retrying; don’t create another App."
				p.Definitive = true
				render(http.StatusConflict)
				return
			}
			var status int
			p.GitHub, status, err = onboarding.offer(r.Context(), req)
			if err != nil && status >= 500 {
				failed(err)
				return
			}
			if status != http.StatusOK {
				// offer returns an error only for a definitive outcome (an
				// expired request, a failed App or stopped work); a creation
				// already in progress keeps checking.
				if err != nil {
					slog.InfoContext(r.Context(), "browser_setup_failed", errorAttrs(err)...)
					p.Definitive = true
				}
				p.Message = p.GitHub.Message
				render(status)
				return
			}
			if createApp && p.GitHub.Action != "" {
				// Revalidate the current request and its manifest at the click.
				// A 307 preserves the browser's POST to GitHub's manifest form.
				if len(r.PostForm) != 1 || len(r.PostForm["manifest"]) != 1 || r.PostForm.Get("manifest") != p.GitHub.Manifest {
					p.GitHub = page{}
					p.Message = "The GitHub App configuration changed. Refresh status and use the current Create GitHub App button."
					render(http.StatusConflict)
					return
				}
				logResponse(http.StatusTemporaryRedirect, "create_app")
				http.Redirect(w, r, p.GitHub.Action, http.StatusTemporaryRedirect)
				return
			}
			if icon && p.GitHub.InstallURL != "" {
				// Setup authorization resumes the saved App's optional icon
				// page, with this installation's approved identity.
				logResponse(http.StatusOK, "offer_icon")
				onboarding.render(branding.WithInstallation(r.Context(), p.Identity.installation()), w, http.StatusOK, p.GitHub)
				return
			}
		}
		if createApp {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		render(200)
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "GET, POST")
		render(405)
		return
	}
	if !p.Selected && p.Progress.Phase != "connect_github" && p.Progress.Phase != "connecting_github" {
		p.Message = "AWS has not confirmed that GitHub setup is ready. Check the installation run before choosing an account."
		p.Definitive = true
		render(http.StatusConflict)
		return
	}
	if p.Selected {
		if r.URL.Path == "/setup/owner" && r.PostForm.Get("retry") == "yes" && h.Start != nil {
			destination := "/setup"
			if r.PostForm.Get("verify") == "repositories" {
				destination = "/setup?github=returned"
			}
			if p.Active {
				// A stale page offered Resume; show the running setup instead.
				slog.InfoContext(r.Context(), "browser_setup_resume_requested", "result", "skipped", "reason", "workflow_running", "phase", p.Progress.Phase)
				http.Redirect(w, r, destination, 303)
				return
			}
			slog.InfoContext(r.Context(), "browser_setup_resume_requested", "result", "requested", "phase", p.Progress.Phase)
			if err := h.Start(r.Context()); err != nil {
				failed(err)
				return
			}
			http.Redirect(w, r, destination, 303)
			return
		}
		p.Message = "The GitHub App owner is already selected. Continue the existing setup rather than replacing it."
		render(409)
		return
	}
	p.Kind = r.PostForm.Get("kind")
	// The lookup form names the organization separately from the fixed
	// personal owner; the confirmation form carries either as owner.
	organization := r.PostForm.Get("owner")
	if r.PostForm.Has("organization") {
		organization = r.PostForm.Get("organization")
	}
	organization = strings.TrimSpace(organization)
	if p.Kind == "Organization" {
		p.OrganizationName = organization
	}
	var candidate managementconfig.User
	var lookupErr error
	if r.PostForm.Get("kind") == "User" {
		if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("owner")), p.Identity.Admin.Login) {
			p.Message = "For personal installation, select the AWS-approved administrator's GitHub account."
			render(400)
			return
		}
		candidate = p.Identity.Admin
	} else if r.PostForm.Get("kind") == "Organization" {
		candidate, p.ProfileRecovery, lookupErr = h.organization(r.Context(), organization, p.Identity.Release)
	} else {
		p.Message = "Choose a personal account or an organization."
		render(400)
		return
	}
	if lookupErr != nil {
		status := 502
		var invalid invalidOrganization
		if errors.As(lookupErr, &invalid) {
			status = 400
		}
		p.Message = lookupErr.Error()
		slog.WarnContext(r.Context(), "browser_setup_lookup_failed", "reason", "github_lookup", "response_status", status)
		render(status)
		return
	}
	if candidate.Type == "User" && candidate.ID != p.Identity.Admin.ID {
		p.Message = "For personal installation, select the AWS-approved administrator's GitHub account."
		render(400)
		return
	}
	if r.URL.Path == "/setup/lookup" {
		p.Candidate = &candidate
		render(200)
		return
	}
	if managementUserID(candidate) != r.PostForm.Get("id") {
		p.Message = "The GitHub profile changed. Look it up again before confirming."
		render(409)
		return
	}
	if err := WriteSetup(r.Context(), h.Parameters, "selection", Owner{ID: candidate.ID, Login: candidate.Login, Type: candidate.Type}, false); err != nil {
		failed(err)
		return
	}
	p.Selected = true
	p.Owner = Owner{ID: candidate.ID, Login: candidate.Login, Type: candidate.Type}
	if h.Start != nil {
		if err := h.Start(r.Context()); err != nil {
			failed(err)
			return
		}
	}
	slog.InfoContext(r.Context(), "browser_setup_owner_selected", "owner_id", candidate.ID, "owner_type", candidate.Type)
	http.Redirect(w, r, "/setup", 303)
}
func managementUserID(u managementconfig.User) string {
	raw, _ := json.Marshal(u.ID)
	return string(raw)
}

// SetupInstallation authorizes identity display, never dashboard operations.
// It lets the same private context survive the GitHub sign-in boundary.
func SetupInstallation(r *http.Request, parameters Parameters, now time.Time) (branding.Installation, error) {
	cookie, err := r.Cookie(setupCookie)
	if err != nil || !statePattern.MatchString(cookie.Value) {
		return branding.Installation{}, nil
	}
	var attempt BrowserAttempt
	if err := ReadSetup(r.Context(), parameters, "attempt", &attempt); err != nil {
		return branding.Installation{}, err
	}
	if now.Unix() >= attempt.Expires || subtle.ConstantTimeCompare([]byte(SetupDigest(cookie.Value)), []byte(attempt.Digest)) != 1 {
		return branding.Installation{}, nil
	}
	var identity BrowserIdentity
	if err := ReadSetup(r.Context(), parameters, "identity", &identity); err != nil {
		return branding.Installation{}, err
	}
	return identity.installation(), nil
}
