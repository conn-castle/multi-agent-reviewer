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
	Phase   string    `json:"phase"`
	Message string    `json:"message"`
	Release string    `json:"release"`
	Updated time.Time `json:"updated"`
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
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 4096 {
		return fail("setup_invalid", "Installation state could not be encoded", err)
	}
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(SetupPrefix + key), Value: aws.String(string(raw)), Type: types.ParameterTypeSecureString, Overwrite: aws.Bool(replace)})
	if err != nil {
		return awsFailure(ctx, "setup_write_failed", "SSM", "PutParameter", "setup record", err, "Installation state could not be saved (%s)")
	}
	return nil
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
	Title, Message, Token, Origin, Onboarding string
	Identity                                  BrowserIdentity
	Progress                                  BrowserProgress
	Candidate                                 *management.User
	Authorized, Selected                      bool
}

var browserPageTemplate = template.Must(template.New("browser-setup").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Install MAR</title>{{template "brand-head"}}<style>body{background:#f8f6f2;color:#24282a;font:16px/1.6 system-ui;margin:0}header,main{max-width:1080px;margin:auto;padding:24px}header{display:flex;align-items:center;gap:16px;border-bottom:1px solid #dedbd5}header img{width:44px}nav{display:flex;gap:24px;flex-wrap:wrap;font-size:16px;color:#646867;margin:24px 0}article{max-width:720px;background:white;border:1px solid #dedbd5;border-radius:12px;padding:32px}h1{font:36px/1.2 Georgia,serif}h2{font-size:22px}label{display:block;margin-top:16px}input,select,button{font:inherit;padding:12px;border:1px solid #acaeaa;border-radius:6px}input{max-width:100%;box-sizing:border-box}button,.button{display:inline-block;background:#bd4936;color:white;padding:12px 18px;border:0;border-radius:6px;text-decoration:none;cursor:pointer;margin-top:20px}a{color:#95402e}.muted{color:#646867}fieldset{border:0;padding:0}form+form{margin-top:16px}</style></head><body><header><img src="/assets/logo-dark.svg" alt=""><strong>Multi-Agent Reviewer</strong></header><main><nav aria-label="Setup steps"><span>1 · Install in AWS</span><strong>2 · Connect accounts</strong><span>3 · Try a review</span></nav><article><h1>{{.Title}}</h1><p role="status">{{.Message}}</p>{{if .Authorized}}<p>Installation administrator: <strong>@{{.Identity.Admin.Login}}</strong>. Only the approved GitHub account can administer this installation.</p>{{if not .Selected}}<form method="post" action="/setup/lookup"><label for="kind">Create the GitHub App for</label><select id="kind" name="kind"><option value="User">My personal account</option><option value="Organization">An organization</option></select><label for="owner">GitHub account name</label><input id="owner" name="owner" required maxlength="39" autocomplete="off"><br><button>Look up account</button></form>{{if .Candidate}}<form method="post" action="/setup/owner"><h2>Confirm GitHub account</h2><p><a href="https://github.com/{{.Candidate.Login}}" target="_blank" rel="noopener noreferrer">@{{.Candidate.Login}}</a> · {{.Candidate.Type}}</p><input type="hidden" name="owner" value="{{.Candidate.Login}}"><input type="hidden" name="kind" value="{{.Candidate.Type}}"><input type="hidden" name="id" value="{{.Candidate.ID}}"><button>Use this account</button><p class="muted">GitHub will verify permission to create and install the App. Its credentials go directly to your AWS installation.</p></form>{{end}}{{else}}{{if .Onboarding}}<a class="button" href="{{.Onboarding}}">Continue in GitHub</a>{{end}}<form method="post" action="/setup/owner"><input type="hidden" name="retry" value="yes"><button>Resume GitHub setup</button><p class="muted">Reuse the existing App and completed steps.</p></form>{{end}}{{end}}<p><a href="/setup">Refresh status</a> · <a href="/">Open workspace and sign in</a></p><p class="muted">AWS owns deployment progress. Closing this browser does not cancel it. If setup stops, inspect the workflow and build logs in AWS, then use Resume GitHub setup or Complete installation here. If the initial AWS stack failed, restart installation from the MAR website. Completed configuration is retained.</p></article></main></body></html>` + branding.Templates))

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
	if h.Status != nil {
		status, err := h.Status(r.Context())
		if err != nil {
			failed(err)
			return
		}
		if status == "FAILED" || status == "FAULT" || status == "TIMED_OUT" || status == "STOPPED" || status == "ABORTED" || status == "START_UNCONFIRMED" {
			p.Message = "Installation work stopped in AWS (" + status + "). Resume the affected setup step; completed configuration is retained."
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
	token := r.URL.Query().Get("token")
	if token != "" {
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != "GET" || !statePattern.MatchString(token) || h.now().Unix() >= attempt.Expires || subtle.ConstantTimeCompare([]byte(SetupDigest(token)), []byte(attempt.Digest)) != 1 {
			p.Message = "This setup link is invalid or expired. Recover it from your installation stack in AWS; opening this page grants no administration rights."
			render(403)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: setupCookie, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(attempt.Expires - h.now().Unix())})
		http.Redirect(w, r, "/setup", 303)
		return
	}
	c, err := r.Cookie(setupCookie)
	p.Authorized = err == nil && statePattern.MatchString(c.Value) && h.now().Unix() < attempt.Expires && subtle.ConstantTimeCompare([]byte(SetupDigest(c.Value)), []byte(attempt.Digest)) == 1
	if !p.Authorized {
		p.Title = "Installation progress"
		if r.Method != "GET" {
			p.Message = "Use the limited setup link from your AWS installation stack."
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
	candidate, err := h.GitHub.LookupAccount(r.Context(), strings.TrimSpace(r.PostForm.Get("owner")), r.PostForm.Get("kind"))
	if err != nil {
		var gh *management.GitHubError
		status := 502
		if errors.As(err, &gh) && !gh.Upstream {
			status = 400
		}
		p.Message = err.Error()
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
