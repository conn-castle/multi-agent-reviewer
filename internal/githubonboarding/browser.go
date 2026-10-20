package githubonboarding

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

const SetupPrefix = "/multi-agent-reviewer/setup/"
const setupCookie = "__Host-mar-setup"

type BrowserIdentity struct {
	Admin   management.User `json:"admin"`
	Release string          `json:"release"`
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
	if parameterNotFound(err) {
		return management.ErrMissing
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
	Parameters management.Parameters
	GitHub     management.GitHub
	Now        func() time.Time
	Start      func(context.Context) error
	Status     func(context.Context) (string, error)
}

func (h BrowserSetup) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

type browserPage struct {
	Title, Message, Token, Origin, Onboarding           string
	ProfileRecovery                                     string
	WorkflowStatus                                      string
	Active                                              bool
	Identity                                            BrowserIdentity
	Progress                                            BrowserProgress
	Candidate                                           *management.User
	Authorized, Selected, ShowRenewalSteps, Unconfirmed bool
}

var browserPageTemplate = template.Must(template.New("browser-setup").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Install MAR</title>{{if .Active}}<meta http-equiv="refresh" content="10">{{end}}{{template "brand-head"}}<style>body{background:#f8f6f2;color:#24282a;font:16px/1.6 system-ui;margin:0}header,main{max-width:1080px;margin:auto;padding:24px}header{display:flex;align-items:center;gap:16px;border-bottom:1px solid #dedbd5}header img{width:44px}nav{display:flex;gap:24px;flex-wrap:wrap;font-size:16px;color:#646867;margin:24px 0}article{max-width:720px;background:white;border:1px solid #dedbd5;border-radius:12px;padding:32px}h1{font:36px/1.2 Georgia,serif}h2{font-size:22px}label{display:block;margin-top:16px}input,select,button{font:inherit;padding:12px;border:1px solid #acaeaa;border-radius:6px}input{max-width:100%;box-sizing:border-box}button,.button{display:inline-block;background:#bd4936;color:white;padding:12px 18px;border:0;border-radius:6px;text-decoration:none;cursor:pointer;margin-top:20px}a{color:#95402e}.muted{color:#646867}fieldset{border:0;padding:0}form+form{margin-top:16px}pre{white-space:pre-wrap;overflow-wrap:anywhere}details{margin-top:20px}</style></head><body><header><img src="/assets/logo-dark.svg" alt=""><strong>Multi-Agent Reviewer</strong></header><main><nav aria-label="Setup steps"><span>1 · Install in AWS</span><strong>2 · Connect accounts</strong><span>3 · Try a review</span></nav><article><h1>{{.Title}}</h1><p role="status">{{.Message}}</p>{{if .ProfileRecovery}}<p><a href="{{.ProfileRecovery}}" target="_blank" rel="noopener noreferrer">Open installation progress to renew public-profile access</a>. Return here after approval; your selected owner and App are retained.</p>{{end}}{{if .WorkflowStatus}}<p>Installation work stopped in AWS ({{.WorkflowStatus}}). Inspect the workflow and build logs before retrying.</p>{{end}}{{if .Authorized}}<p>Installation administrator: <strong>@{{.Identity.Admin.Login}}</strong>. Only the approved GitHub account can administer this installation.</p>{{if not .Selected}}<form method="post" action="/setup/lookup"><label for="kind">Create the GitHub App for</label><select id="kind" name="kind"><option value="User">My personal account</option><option value="Organization">An organization</option></select><label for="owner">GitHub account name</label><input id="owner" name="owner" required maxlength="39" autocomplete="off"><br><button>Look up account</button></form>{{if .Candidate}}<form method="post" action="/setup/owner"><h2>Confirm GitHub account</h2><p><a href="https://github.com/{{.Candidate.Login}}" target="_blank" rel="noopener noreferrer">@{{.Candidate.Login}}</a> · {{.Candidate.Type}}</p><input type="hidden" name="owner" value="{{.Candidate.Login}}"><input type="hidden" name="kind" value="{{.Candidate.Type}}"><input type="hidden" name="id" value="{{.Candidate.ID}}"><button>Use this account</button><p class="muted">GitHub will verify permission to create and install the App. Its credentials go directly to your AWS installation.</p></form>{{end}}{{else}}{{if .Onboarding}}<a class="button" href="{{.Onboarding}}">Continue in GitHub</a>{{end}}<form method="post" action="/setup/owner"><input type="hidden" name="retry" value="yes"><button>{{if .Unconfirmed}}Reconcile GitHub setup{{else}}Resume GitHub setup{{end}}</button><p class="muted">Reuse the existing App and completed steps.{{if .Unconfirmed}} For GitHub setup, this retries its saved execution. To reconcile installation completion, open the workspace and choose Complete installation.{{end}}</p></form>{{end}}{{end}}<p><a href="/setup">Refresh status</a> · <a href="/">Open workspace and sign in</a></p>{{if .ShowRenewalSteps}}<details><summary>Renew an expired setup link in AWS</summary><p>Initial GitHub setup authorization lasts 24 hours from creation during AWS setup, before ContinueSetup becomes available. First check your actual setup stack in CloudFormation. A retained cache alone does not prove the stack succeeded. Only if that stack is CREATE_COMPLETE or UPDATE_COMPLETE and no installation workflow execution is running, keep it with its original administrator and release and use the renewal steps below. If it is ROLLBACK_COMPLETE, delete only that rolled-back setup stack, then open your saved installation in MAR and choose Retry installation instead; keep the separate application and storage stacks. For a successfully completed setup stack, open its Workflow output, select MultiAgentReviewerInstaller (MarBrowserInstaller for an earlier installation), and choose Start execution with this non-secret input:</p><pre><code>{"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}</code></pre><p>After the execution succeeds, reopen ContinueSetup in the existing stack Outputs. This renews access for another 24 hours using your cached release. Existing GitHub configuration, credentials and setup progress are retained.</p></details>{{end}}<p class="muted">AWS owns deployment progress. Closing this browser does not cancel it. If setup stops, inspect the workflow and build logs in AWS, then use Resume GitHub setup or Complete installation here. If the setup stack is ROLLBACK_COMPLETE, delete only that rolled-back setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release), then open your saved installation in MAR and choose Retry installation. Keep a successful setup stack and the separate application and storage stacks. Completed configuration is retained.</p></article></main></body></html>` + branding.Templates))

func (h BrowserSetup) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	p := browserPage{Title: "Connect GitHub"}
	render := func(status int) {
		w.WriteHeader(status)
		if err := browserPageTemplate.Execute(w, p); err != nil {
			slog.ErrorContext(r.Context(), "browser_setup_render_failed", "reason", "template_failed")
		}
	}
	failed := func(err error) {
		slog.ErrorContext(r.Context(), "browser_setup_failed", errorAttrs(err)...)
		p.Message = "Installation state could not be checked. Retry shortly; if it persists, inspect the setup logs in AWS."
		render(503)
	}
	if r.URL.Path != "/setup" && r.URL.Path != "/setup/lookup" && r.URL.Path != "/setup/owner" {
		http.NotFound(w, r)
		return
	}
	if err := ReadSetup(r.Context(), h.Parameters, "progress", &p.Progress); err != nil {
		if errors.Is(err, management.ErrMissing) {
			p.Message = "Setup has not started. Continue from the installation stack in AWS."
			render(503)
		} else {
			failed(err)
		}
		return
	}
	p.Message = p.Progress.Message
	p.Active = false
	var status string
	if h.Status != nil {
		var err error
		status, err = h.Status(r.Context())
		if err != nil {
			failed(err)
			return
		}
		p.Active = status == "RUNNING"
		if status == "FAILED" || status == "TIMED_OUT" || status == "ABORTED" {
			p.WorkflowStatus = status
			p.Message = "Resume the affected setup step after correcting the failure; completed configuration is retained."
		}
		if status == "START_UNCONFIRMED" {
			p.Unconfirmed = true
			p.Message = "AWS has not confirmed an installation start. Inspect the workflow and build logs. For GitHub setup, use Reconcile GitHub setup below to retry its saved execution. For installation completion, open the workspace and choose Complete installation to reconcile that saved request. Do not manually start a different execution."
		}
		if status == "WORKFLOW_MISSING" {
			p.Message = "The installation workflow no longer exists. Check the setup stack in CloudFormation. If it is ROLLBACK_COMPLETE, delete only that rolled-back setup stack, then open your saved installation in MAR and choose Retry installation. Keep the separate application and storage stacks."
		}
	}
	if p.Progress.Phase == "complete" {
		p.Title = "AWS installation complete"
		p.Message = "Sign in to connect your reviewers, choose normalization and combination agents, and connect your MAR account. A connection check does not start a review."
		render(200)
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
	if expired {
		const notice = "Setup authorization expired after 24 hours."
		if status == "RUNNING" || status == "START_UNCONFIRMED" {
			expiredMessage = notice + " Wait for the current AWS workflow execution to finish or reconcile its status before renewing access. Do not start another execution. Refresh status to check again."
		} else {
			// Renewal is only independent of the expired download token after
			// bootstrap has persisted the approved customer cache.
			var cache struct{ Release string }
			err := ReadSetup(r.Context(), h.Parameters, "cache", &cache)
			if err != nil && !errors.Is(err, management.ErrMissing) {
				failed(err)
				return
			}
			if err == nil && (cache.Release == "" || cache.Release != p.Progress.Release) {
				slog.ErrorContext(r.Context(), "browser_setup_failed", "reason", "setup_cache_release_mismatch")
				p.Message = "Saved installation progress and the cached release do not match. Setup-link renewal is blocked. Inspect the setup workflow and build logs and verify the original approved release and administrator before retrying. Do not replace the cached release or existing configuration to bypass this check."
				render(503)
				return
			}
			// This controls conditional help only. A cache is not proof that
			// CloudFormation completed; the user checks their actual stack.
			p.ShowRenewalSteps = err == nil && status != "WORKFLOW_MISSING"
			if p.ShowRenewalSteps {
				expiredMessage = notice + " First check your actual setup stack in CloudFormation. A retained cache does not prove the stack completed. Only if the stack is CREATE_COMPLETE or UPDATE_COMPLETE and no installation execution is running, use the conditional renewal steps below, then reopen ContinueSetup. If it is ROLLBACK_COMPLETE, delete only that rolled-back setup stack, then open your saved installation in MAR and choose Retry installation instead. Keep the separate application and storage stacks."
			} else {
				expiredMessage = notice + " Setup-link renewal requires a successful setup stack, its workflow and cached release. Inspect the setup stack status, workflow and build logs. If the setup stack is ROLLBACK_COMPLETE, delete only that rolled-back setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release), then open your saved installation in MAR and choose Retry installation for fresh download authorization. Keep a successful setup stack and existing application and storage stacks."
			}
		}
	}
	token := r.URL.Query().Get("token")
	if token != "" {
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != "GET" || !statePattern.MatchString(token) || expired || subtle.ConstantTimeCompare([]byte(SetupDigest(token)), []byte(attempt.Digest)) != 1 {
			p.Message = "This setup link is invalid. Open ContinueSetup in your AWS setup stack Outputs."
			if expired {
				p.Message = expiredMessage
			}
			render(403)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: setupCookie, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(attempt.Expires - now)})
		http.Redirect(w, r, "/setup", 303)
		return
	}
	c, err := r.Cookie(setupCookie)
	p.Authorized = status != "WORKFLOW_MISSING" && err == nil && statePattern.MatchString(c.Value) && !expired && subtle.ConstantTimeCompare([]byte(SetupDigest(c.Value)), []byte(attempt.Digest)) == 1
	if !p.Authorized {
		p.Title = "Installation progress"
		if expired {
			p.Message = expiredMessage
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
		failed(err)
		return
	}
	var selected Owner
	err = ReadSetup(r.Context(), h.Parameters, "selection", &selected)
	if err != nil && !errors.Is(err, management.ErrMissing) {
		failed(err)
		return
	}
	p.Selected = err == nil
	var state string
	err = ReadSetup(r.Context(), h.Parameters, "onboarding", &state)
	if err == nil && statePattern.MatchString(state) {
		p.Onboarding = "/github/setup?state=" + state
	} else if err != nil && !errors.Is(err, management.ErrMissing) {
		failed(err)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/setup" {
		render(200)
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "GET, POST")
		render(405)
		return
	}
	origin, err := management.LoadOrigin(r.Context(), h.Parameters)
	if err != nil {
		failed(err)
		return
	}
	if r.Header.Get("Origin") != origin {
		p.Message = "Request origin did not match this installation."
		render(403)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || r.ParseForm() != nil {
		p.Message = "Invalid form submission."
		render(400)
		return
	}
	if p.Selected {
		if r.URL.Path == "/setup/owner" && r.PostForm.Get("retry") == "yes" && h.Start != nil {
			if err := h.Start(r.Context()); err != nil {
				failed(err)
				return
			}
			http.Redirect(w, r, "/setup", 303)
			return
		}
		p.Message = "The GitHub App owner is already selected. Continue the existing setup rather than replacing it."
		render(409)
		return
	}
	var candidate management.User
	if r.PostForm.Get("kind") == "User" {
		if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("owner")), p.Identity.Admin.Login) {
			p.Message = "For personal installation, select the AWS-approved administrator's GitHub account."
			render(400)
			return
		}
		candidate = p.Identity.Admin
	} else if r.PostForm.Get("kind") == "Organization" {
		candidate, p.ProfileRecovery, err = h.organization(r.Context(), strings.TrimSpace(r.PostForm.Get("owner")), p.Identity.Release)
	} else {
		p.Message = "Choose a personal account or an organization."
		render(400)
		return
	}
	if err != nil {
		var gh *management.GitHubError
		status := 502
		if errors.As(err, &gh) && !gh.Upstream {
			status = 400
		}
		p.Message = err.Error()
		if gh != nil && gh.RetryAfter > 0 && gh.RetryAfter != management.RetryUnrepresentable {
			p.Message += " Retry no earlier than " + h.now().Add(gh.RetryAfter).UTC().Format(time.RFC3339) + "."
		}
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
	if err = WriteSetup(r.Context(), h.Parameters, "selection", Owner{ID: candidate.ID, Login: candidate.Login, Type: candidate.Type}, false); err != nil {
		failed(err)
		return
	}
	if h.Start != nil {
		if err := h.Start(r.Context()); err != nil {
			failed(err)
			return
		}
	}
	slog.InfoContext(r.Context(), "browser_setup_owner_selected", "owner_id", candidate.ID, "owner_type", candidate.Type)
	http.Redirect(w, r, "/setup", 303)
}
func managementUserID(u management.User) string { raw, _ := json.Marshal(u.ID); return string(raw) }
