package management

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

//go:embed page.html
var pageHTML string
var pageTemplate = template.Must(template.New("management").Parse(pageHTML + settingsHTML + branding.Templates + branding.Journey))

// Until AWS installation completes, sign-in and Finish setup continue the
// installation wizard of the private setup pages, using their stylesheet.
var bootstrapTemplate = template.Must(template.New("bootstrap").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Heading}} · MAR installation</title>{{template "brand-head"}}{{template "journey-head"}}<link rel="stylesheet" href="/github/setup.css"></head><body>{{template "journey-header"}}<main><section aria-labelledby="journey-title">{{template "journey-intro"}}{{template "journey-context" .Installation}}{{if and .User.ID (ne .User.ID .Owner.ID)}}<dl class="context" aria-label="Installation details"><div><dt>Signed in as</dt><dd>@{{.User.Login}}</dd></div><div><dt>GitHub administrator</dt><dd>@{{.Owner.Login}}</dd></div></dl>{{end}}<div class="panel">{{template "journey-steps" .Steps}}<section class="current" aria-labelledby="current-title"><p class="step-label">{{.StepLabel}}</p><h2 id="current-title">{{.Heading}}</h2><p class="description" role="status">{{.Description}}</p>{{template "journey-guidance" .}}` +
	`{{if not .User.ID}}{{template "sign-in-form" "Only the approved GitHub administrator can sign in. There’s no separate password."}}` +
	`{{else if .Finish}}<form method="post" action="/setup/complete"><input type="hidden" name="csrf" value="{{.CSRF}}"><div class="actions"><button>Finish setup</button></div></form>{{end}}` +
	`{{if .User.ID}}<div class="status-footer"><p class="muted"><a href="/setup">View installation progress</a></p><form method="post" action="/auth/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button class="text-button">Sign out</button></form></div>{{end}}</section></div></section></main>{{template "journey-footer"}}</body></html>` + branding.Templates + branding.Journey))

type bootstrapPage struct {
	Installation                                  branding.Installation
	User, Owner                                   User
	CSRF                                          string
	Finish                                        bool
	Steps                                         []branding.Step
	StepLabel, Heading, Description, Action, Next string
}

// renderBootstrap shows dashboard sign-in and Finish setup as installation
// steps. ready reports whether GitHub App installation is verified.
func renderBootstrap(ctx context.Context, w http.ResponseWriter, c Config, s Record, ready bool) {
	p := bootstrapPage{User: s.User, Owner: c.Owner, CSRF: s.CSRF, Installation: branding.InstallationFrom(ctx)}
	current, done := 2, 2
	switch {
	case s.User.ID == 0:
		p.Heading = "Sign in to your MAR dashboard."
		p.Description = "Sign in to the MAR dashboard hosted in your AWS account to finish setup."
		p.Action, p.Next = "Sign in with GitHub as @"+c.Owner.Login+".", "Choose Finish setup to create the remaining AWS resources."
		if !ready {
			// Signing in is available, but GitHub is not verified yet.
			current, done = 1, 1
			p.Next = "Finish setup becomes available here once your GitHub App installation is verified."
		}
	case !ready:
		current, done = 1, 1
		p.Heading = "GitHub App installation is still being verified."
		p.Description = "Finish the GitHub step on your installation page, then return here."
		p.Action, p.Next = "Finish connecting GitHub on your installation page.", "Finish setup becomes available here once GitHub is verified."
	case s.User.ID != c.Owner.ID:
		p.Heading = "Finish setting up MAR."
		p.Description = "Only the AWS-approved administrator @" + c.Owner.Login + " can finish setup."
		p.Action, p.Next = "Ask @"+c.Owner.Login+" to sign in and choose Finish setup.", "AWS creates the remaining resources MAR needs to run reviews."
	default:
		p.Finish = true
		p.Heading = "Finish setting up MAR."
		p.Description = "Your administrator identity is verified. MAR can now finish configuring the AWS resources for reviews."
		p.Action, p.Next = "Choose Finish setup.", "AWS creates the remaining resources using the permissions you already approved."
	}
	p.Steps, p.StepLabel = branding.Steps(current, done), branding.StepLabel(current, done)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(200)
	if err := bootstrapTemplate.Execute(w, p); err != nil {
		slog.ErrorContext(ctx, "management_page_render_failed", "page", "bootstrap", "reason", "template_execution_failed", "response_status", 200, logctx.CauseOf(err).Attr())
	}
}

const sessionCookie = "__Host-mar-session"
const flowCookie = "__Host-mar-flow"

type Handler struct {
	UpdateSummary func(context.Context) (lifecycle.Summary, error)
	LifecycleURL  string
	Lifecycle     *lifecycle.AWS
	KickReplay    func(context.Context) error
	// PrivatePage reuses this handler's PKCE, session and CSRF boundary on an independent origin.
	PrivatePage func(http.ResponseWriter, *http.Request, Config, Record)

	Reviews              *ReviewService
	InstallationComplete func(context.Context) (bool, string, error)
	SetupContext         func(*http.Request) (branding.Installation, error)
	Installation         func(context.Context) (branding.Installation, error)
	Setup                http.Handler
	Bootstrap            bool
	CompleteSetup        func(context.Context) error
	SetupReady           func(context.Context) (bool, error)
	Catalog              *ModelCatalog
	Settings             reviewsettings.Store
	Connections          *Connections
	Licensing            *LicenseConnection
	Readiness            func(context.Context) (InstallationStatus, error)
	Store                Store
	GitHub               GitHub
	Onboarding           http.Handler
	Config               func(context.Context) (Config, error)
	Now                  func() time.Time
}

type page struct {
	SignIn           bool
	WorkspaceVersion string
	// Bootstrap is the workspace API snapshot embedded in the initial shell as
	// inert JSON, so the application starts without repeating these checks.
	Bootstrap            *workspaceView
	Update               *lifecycle.Summary
	AccountWarning       string
	AccountLinked        bool
	InstallationContext  branding.Installation
	Settings             *settingsView
	Title, Message, CSRF string
	User, Owner          User
	Grants               []Record
	Candidate            *User
	Connection           *connectionView
	License              *licenseView
	HasConnections       bool
	BackURL              string
	Providers            []connectionView
	Installation         InstallationStatus
	GitHubChecked        bool
	GitHubMessage        string
	ProviderMessage      string
	// GitHubFailed marks a GitHub readiness failure, whose installation
	// settings link (when known) is where the owner fixes it.
	GitHubFailed                                      bool
	Ready                                             bool
	NextTitle, NextAction, NextURL, AccountConnection string
}

func (h Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}
func userKey(id int64) string   { return strconv.FormatInt(id, 10) }
func grantsKey(c Config) string { return "grants:" + c.Generation }

func cookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func readCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil || len(c.Value) != 43 {
		return ""
	}
	return c.Value
}

func render(ctx context.Context, w http.ResponseWriter, status int, p page) {
	p.InstallationContext = branding.InstallationFrom(ctx)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if p.SignIn {
		p.WorkspaceVersion = workspaceVersion
		if err := workspaceTemplate.ExecuteTemplate(w, "workspace-sign-in", p); err != nil {
			slog.ErrorContext(ctx, "management_page_render_failed", "page", "workspace-sign-in", "reason", "template_execution_failed", "response_status", status, logctx.CauseOf(err).Attr())
		}
		return
	}
	if p.User.ID != 0 && p.Settings == nil && p.Connection == nil && p.License == nil && p.Message == "" && p.Candidate == nil {
		p.WorkspaceVersion = workspaceVersion
		if err := workspaceTemplate.ExecuteTemplate(w, "workspace-shell", p); err != nil {
			slog.ErrorContext(ctx, "management_page_render_failed", "page", "workspace-shell", "reason", "template_execution_failed", "response_status", status, logctx.CauseOf(err).Attr())
		}
		return
	}
	if err := pageTemplate.Execute(w, p); err != nil {
		slog.ErrorContext(ctx, "management_page_render_failed", "page", "general", "reason", "template_execution_failed", "response_status", status, logctx.CauseOf(err).Attr())
	}
}

func failurePage(ctx context.Context, w http.ResponseWriter, status int, message string) {
	render(ctx, w, status, page{Title: "Unable to continue", Message: message})
}

var (
	ErrInstallationIdentityMissing = errors.New("Installation identity is missing. Ask the operator to restore /multi-agent-reviewer/setup/identity in Systems Manager Parameter Store.")
	ErrInstallationProgressMissing = errors.New("Installation progress is missing. Ask the operator to restore /multi-agent-reviewer/setup/progress in Systems Manager Parameter Store.")
)

func installationIdentityUnavailable(ctx context.Context, w http.ResponseWriter, err error) {
	if errors.Is(err, ErrInstallationIdentityMissing) {
		operationFailed(ctx, 503, "installation_identity_missing", err)
		failurePage(ctx, w, 503, ErrInstallationIdentityMissing.Error())
		return
	}
	unavailable(ctx, w, "installation_identity_failed", err)
}

// unavailable logs a dependency failure under reason (unless err carries a
// more specific one) and renders the generic 503 page.
func unavailable(ctx context.Context, w http.ResponseWriter, reason string, err error, attrs ...any) {
	operationFailed(ctx, 503, reason, err, attrs...)
	failurePage(ctx, w, 503, "The operation could not be completed. Retry shortly; if it persists, ask your AWS operator to inspect the management logs.")
}

// githubFailed renders a GitHub failure by status class: GitHub rejecting the
// input is a client outcome (400); a GitHub that is unavailable, rate-limited
// or failing is an upstream failure (502). A rejection only an operator can
// repair (this installation's OAuth configuration) stays 400 but logs ERROR.
func githubFailed(ctx context.Context, w http.ResponseWriter, operation, message string, err error, attrs ...any) {
	attrs = append(attrs, "operation", operation)
	var g *GitHubError
	if errors.As(err, &g) && !g.Upstream {
		if g.OperatorAction {
			operationFailed(ctx, 400, g.Reason, err, attrs...)
		} else {
			attrs = append(append(attrs, "response_status", 400), failureAttrs(g.Reason, err)...)
			slog.InfoContext(ctx, "management_request_rejected", attrs...)
		}
		failurePage(ctx, w, 400, message)
		return
	}
	operationFailed(ctx, 502, "github_unavailable", err, attrs...)
	failurePage(ctx, w, 502, message)
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// no-referrer makes browsers send Origin: null on HTML form POSTs. Keep
	// same-origin forms verifiable, but never send referrers off this origin.
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.URL.Path == "/auth/callback" {
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	// Browsers enforce form-action on the POST's redirect chain too. Permit
	// only our trusted OAuth origin in addition to this application's origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; script-src 'self'; connect-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; form-action 'self' "+h.GitHub.OAuthURL+"; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	if branding.ServeHTTP(w, r) {
		return
	}
	if serveWorkspaceAsset(w, r) {
		return
	}
	if r.Method == "GET" && r.URL.Path == "/assets/connection.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(connectionScript)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/assets/settings.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(settingsScript)
		return
	}
	ctx := r.Context()
	if r.URL.Path == "/setup" || strings.HasPrefix(r.URL.Path, "/setup/") && r.URL.Path != "/setup/complete" {
		if h.Setup != nil {
			// A signed-in administrator keeps the instance identity on read-only setup
			// pages too, after the short-lived setup cookie has expired.
			if _, cookieErr := r.Cookie(sessionCookie); cookieErr == nil && h.Installation != nil {
				c, configErr := h.Config(ctx)
				if configErr == nil {
					if _, sessionErr := h.session(r, c); sessionErr == nil {
						identity, identityErr := h.Installation(ctx)
						if identityErr != nil {
							installationIdentityUnavailable(ctx, w, identityErr)
							return
						}
						r = r.WithContext(branding.WithInstallation(ctx, identity))
					} else if !errors.Is(sessionErr, ErrMissing) {
						unavailable(ctx, w, "session_read", sessionErr)
						return
					}
				} else if !errors.Is(configErr, ErrMissing) {
					unavailable(ctx, w, "config_load", configErr)
					return
				}
			}
			h.Setup.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/setup" && r.Method == "GET" {
			http.Redirect(w, r, "/", 303)
			return
		}
		reject(ctx, w, 404, "page_not_found", "This page does not exist.")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/github/") {
		if h.Onboarding == nil {
			reject(ctx, w, 404, "page_not_found", "This page does not exist.")
			return
		}
		h.Onboarding.ServeHTTP(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "POST" {
		w.Header().Set("Allow", "GET, POST")
		reject(ctx, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	c, err := h.Config(ctx)
	if errors.Is(err, ErrMissing) {
		if h.Bootstrap && h.Setup != nil && r.Method == "GET" && r.URL.Path == "/" {
			http.Redirect(w, r, "/setup", 303)
			return
		}
		// Setup in progress: GitHub is not connected yet.
		slog.InfoContext(ctx, "management_setup_incomplete", "reason", "config_missing", "response_status", 503)
		render(ctx, w, 503, page{Title: "Connect GitHub", Message: "This installation is locked until the approved owner connects GitHub through the browser installation page. No visitor can claim access."})
		return
	}
	if err == nil && !c.Valid() {
		err = fail("config_invalid", "management configuration is invalid", nil)
	}
	if err != nil {
		unavailable(ctx, w, "config_load", err)
		return
	}
	if r.Method == "POST" {
		if r.Header.Get("Origin") != c.Origin {
			reject(ctx, w, 403, "origin_mismatch", "Request origin did not match this installation.")
			return
		}
		limit := requestBodyLimit(r.URL.Path)
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || r.ParseForm() != nil {
			reject(ctx, w, 400, "form_invalid", "Invalid form submission.")
			return
		}
	}
	if r.URL.Path == "/auth/login" && r.Method == "POST" {
		h.login(w, r, c)
		return
	}
	if r.URL.Path == "/auth/callback" && r.Method == "GET" {
		h.callback(w, r, c)
		return
	}
	s, err := h.session(r, c)
	if errors.Is(err, ErrMissing) {
		cookie(w, sessionCookie, "", -1)
		if r.URL.Path == "/" && r.Method == "GET" {
			if h.PrivatePage != nil {
				h.PrivatePage(w, r, c, Record{})
				return
			}
			if h.Bootstrap {
				ready, err := h.setupReady(ctx)
				if err != nil {
					unavailable(ctx, w, "setup_readiness_failed", err)
					return
				}
				if h.SetupContext != nil {
					identity, err := h.SetupContext(r)
					if err != nil {
						unavailable(ctx, w, "installation_identity_failed", err)
						return
					}
					ctx = branding.WithInstallation(ctx, identity)
				}
				renderBootstrap(ctx, w, c, Record{}, ready)
				return
			}
			render(ctx, w, 200, page{Title: "Sign in to your MAR", SignIn: true})
			return
		}
		if r.URL.Path == "/settings" && r.Method == "GET" {
			render(ctx, w, 200, page{Title: "Sign in to your MAR", SignIn: true})
			return
		}
		reject(ctx, w, 401, "sign_in_required", "Sign in before accessing this page.")
		return
	}
	if err != nil {
		unavailable(ctx, w, "session_read", err)
		return
	}
	if h.Installation != nil {
		identity, identityErr := h.Installation(ctx)
		if identityErr != nil {
			installationIdentityUnavailable(ctx, w, identityErr)
			return
		}
		ctx = branding.WithInstallation(ctx, identity)
	}
	// Every later record of this request names the signed-in administrator,
	// including records that dependencies log with this context.
	ctx = logctx.With(ctx, "actor_id", s.User.ID)
	r = r.WithContext(ctx)
	if strings.HasPrefix(r.URL.Path, "/api/workspace") {
		apiContext, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		r = r.WithContext(apiContext)
	}
	if r.Method == "POST" && (len(s.CSRF) != 43 || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(s.CSRF)) != 1) {
		reject(ctx, w, 403, "csrf_mismatch", "This form has expired. Reload the page and try again.")
		return
	}
	if h.PrivatePage != nil && r.URL.Path != "/auth/logout" {
		h.PrivatePage(w, r, c, s)
		return
	}
	if h.Bootstrap && r.URL.Path != "/" && r.URL.Path != "/auth/logout" && r.URL.Path != "/setup/complete" {
		reject(ctx, w, 409, "setup_incomplete", "Finish setup before configuring reviews.")
		return
	}
	switch {
	case r.URL.Path == "/api/workspace":
		h.workspaceSnapshot(w, r, c, s)
	case r.URL.Path == "/api/workspace/settings":
		h.workspaceSave(w, r)
	case r.URL.Path == "/api/workspace/reviews":
		h.workspaceReviews(w, r)
	case r.URL.Path == "/api/workspace/reviews/start":
		h.workspaceStartReview(w, r, s)
	case strings.HasPrefix(r.URL.Path, "/api/workspace/reviews/"):
		h.workspaceReview(w, r)
	case r.URL.Path == "/api/workspace/pulls":
		h.workspacePulls(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/workspace/connections/"):
		h.workspaceConnection(w, r)
	case r.URL.Path == "/setup/complete" && r.Method == "POST":
		if h.CompleteSetup == nil || s.User.ID != c.Owner.ID {
			reject(ctx, w, 403, "setup_owner_required", "Only the AWS-approved installation owner may complete setup.")
			return
		}
		if err := h.CompleteSetup(ctx); err != nil {
			unavailable(ctx, w, "setup_completion_failed", err)
			return
		}
		// The installation page follows the final AWS work to completion.
		http.Redirect(w, r, "/setup", 303)
	case r.URL.Path == "/license" || r.URL.Path == "/api/workspace/account":
		h.licenseConnection(w, r, c, s)
	case r.URL.Path == "/settings/models" || r.URL.Path == "/settings/models/refresh":
		h.modelChoices(w, r)
	case r.URL.Path == "/settings":
		h.settings(w, r, c, s)
	case strings.HasPrefix(r.URL.Path, "/connections/") && reviewsettings.Known(strings.TrimPrefix(r.URL.Path, "/connections/")):
		h.connection(w, r, c, s)
	case r.URL.Path == "/" && r.Method == "GET":
		h.home(w, r, c, s, nil)
	case r.URL.Path == "/auth/logout" && r.Method == "POST":
		_, err = h.Store.Take(ctx, "session:"+digest(readCookie(r, sessionCookie)), "value")
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(ctx, w, "logout", err)
			return
		}
		cookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, "/", 303)
	case (r.URL.Path == "/access/preview" || r.URL.Path == "/access/add") && r.Method == "POST":
		u, lookupErr := h.GitHub.Lookup(ctx, strings.TrimSpace(r.PostForm.Get("username")))
		if lookupErr != nil {
			githubFailed(ctx, w, "access_lookup", lookupErr.Error()+". Check the username or retry later.", lookupErr)
			return
		}
		if u.ID == c.Owner.ID {
			reject(ctx, w, 409, "grant_owner", "This account is already the installation owner.", "subject_id", u.ID)
			return
		}
		if r.URL.Path == "/access/preview" {
			h.home(w, r, c, s, &u)
			return
		}
		if userKey(u.ID) != r.PostForm.Get("id") {
			reject(ctx, w, 409, "account_changed", "The account changed. Look up the username again before granting access.", "subject_id", u.ID)
			return
		}
		err = h.Store.Create(ctx, grantsKey(c), userKey(u.ID), Record{User: u, Grant: secret()})
		if errors.Is(err, ErrExists) {
			reject(ctx, w, 409, "grant_exists", "This account already has administrator access.", "subject_id", u.ID)
			return
		}
		if err != nil {
			unavailable(ctx, w, "grant_write", err, "subject_id", u.ID)
			return
		}
		slog.InfoContext(ctx, "management_access_granted", "subject_id", u.ID)
		http.Redirect(w, r, "/", 303)
	case r.URL.Path == "/access/remove" && r.Method == "POST":
		id, parseErr := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
		if parseErr != nil || id <= 0 {
			reject(ctx, w, 400, "grant_subject_invalid", "The account to remove is missing or invalid.")
			return
		}
		if id == c.Owner.ID {
			reject(ctx, w, 400, "owner_not_removable", "The installation owner cannot be removed here.", "subject_id", id)
			return
		}
		_, err = h.Store.Take(ctx, grantsKey(c), userKey(id))
		if errors.Is(err, ErrMissing) {
			// A double submit or stale page: nothing was revoked.
			slog.InfoContext(ctx, "management_access_remove_noop", "reason", "grant_absent", "subject_id", id)
			http.Redirect(w, r, "/", 303)
			return
		}
		if err != nil {
			unavailable(ctx, w, "grant_remove", err, "subject_id", id)
			return
		}
		slog.InfoContext(ctx, "management_access_removed", "subject_id", id)
		http.Redirect(w, r, "/", 303)
	default:
		reject(ctx, w, 404, "page_not_found", "Page not found.")
	}
}

func (h Handler) grant(ctx context.Context, c Config, u User) (string, error) {
	if u.ID == c.Owner.ID {
		return "owner", nil
	}
	r, err := h.Store.Get(ctx, grantsKey(c), userKey(u.ID))
	if err != nil {
		return "", err
	}
	if r.User.ID != u.ID || len(r.Grant) != 43 {
		return "", ErrMissing
	}
	return r.Grant, nil
}

func (h Handler) session(r *http.Request, c Config) (Record, error) {
	token := readCookie(r, sessionCookie)
	if token == "" {
		return Record{}, ErrMissing
	}
	s, err := h.Store.Get(r.Context(), "session:"+digest(token), "value")
	if err != nil {
		return s, err
	}
	if s.Expires <= h.now().Unix() || s.Generation != c.Generation || !s.User.valid() {
		return s, ErrMissing
	}
	g, err := h.grant(r.Context(), c, s.User)
	if err != nil {
		return s, err
	}
	if g != s.Grant {
		return s, ErrMissing
	}
	return s, nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (h Handler) login(w http.ResponseWriter, r *http.Request, c Config) {
	ctx := r.Context()
	if old := readCookie(r, flowCookie); old != "" {
		f, err := h.Store.Get(ctx, "flow:"+digest(old), "value")
		if err == nil && f.Expires > h.now().Unix() && f.Generation == c.Generation && len(f.Verifier) == 43 {
			http.Redirect(w, r, h.GitHub.Authorize(c, old, f.Verifier), 303)
			return
		}
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(ctx, w, "flow_read", err)
			return
		}
		if _, err = h.Store.Take(ctx, "flow:"+digest(old), "value"); err != nil && !errors.Is(err, ErrMissing) {
			unavailable(ctx, w, "flow_remove", err)
			return
		}
	}
	if !h.admitLogin(w, r) {
		return
	}
	state, verifier := secret(), secret()
	err := h.Store.Create(ctx, "flow:"+digest(state), "value", Record{Verifier: verifier, Generation: c.Generation, Expires: h.now().Add(5 * time.Minute).Unix()})
	if err != nil {
		unavailable(ctx, w, "flow_write", err)
		return
	}
	cookie(w, flowCookie, state, 300)
	http.Redirect(w, r, h.GitHub.Authorize(c, state, verifier), 303)
}

func (h Handler) admitLogin(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	ip := clientIP(r)
	if ip == "" {
		reject(ctx, w, 400, "client_address_missing", "Sign-in could not be started from this request.")
		return false
	}
	key := "login-rate:" + digest(ip)
	// Expires is when the bucket will be full again. Each new flow adds
	// five seconds of debt, up to five starts. TTL cleanup is optional.
	const burst, refillSeconds = 5, 5
	for conflicts := 0; ; conflicts++ {
		before, err := h.Store.Get(ctx, key, "value")
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(ctx, w, "login_rate_read", err)
			return false
		}
		now := h.now().Unix()
		after := Record{Expires: max(now, before.Expires) + refillSeconds}
		wait := after.Expires - now - burst*refillSeconds
		// After losing every write, use the latest balance for retry guidance.
		// If a slot just refilled, back off one second to break contention.
		if wait > 0 || conflicts > burst {
			wait = max(1, wait)
			delay := strconv.FormatInt(wait, 10)
			unit := " seconds"
			if wait == 1 {
				unit = " second"
			}
			w.Header().Set("Retry-After", delay)
			reject(ctx, w, 429, "login_rate_limited", "Too many sign-in attempts. Try again in "+delay+unit+".")
			return false
		}
		if err == nil {
			err = h.Store.Replace(ctx, key, "value", before, after)
		} else {
			err = h.Store.Create(ctx, key, "value", after)
		}
		if errors.Is(err, ErrExists) {
			continue // Another request changed the balance. Read it again.
		}
		if err != nil {
			unavailable(ctx, w, "login_rate_write", err)
			return false
		}
		return true
	}
}

func (h Handler) callback(w http.ResponseWriter, r *http.Request, c Config) {
	ctx := r.Context()
	state := r.URL.Query().Get("state")
	if len(state) != 43 || subtle.ConstantTimeCompare([]byte(state), []byte(readCookie(r, flowCookie))) != 1 {
		reject(ctx, w, 400, "sign_in_state_mismatch", "Sign-in did not match this browser. Start again.")
		return
	}
	f, err := h.Store.Take(ctx, "flow:"+digest(state), "value")
	if errors.Is(err, ErrMissing) {
		reject(ctx, w, 400, "sign_in_flow_missing", "Sign-in was already used or expired. Start again.")
		return
	}
	if err != nil {
		unavailable(ctx, w, "flow_remove", err)
		return
	}
	cookie(w, flowCookie, "", -1)
	code := r.URL.Query().Get("code")
	if oauthError := r.URL.Query().Get("error"); oauthError != "" {
		// GitHub's documented error codes are identifier-shaped; anything else
		// is logged only as unavailable.
		if oauthConfigurationErrors[oauthError] {
			// A suspended App or wrong callback URL fails every sign-in until
			// an operator repairs it; the visitor cannot.
			operationFailed(ctx, 400, "oauth_configuration_rejected", nil, "operation", "sign_in", "github_error", safeToken(logctx.Token(oauthError)))
			failurePage(ctx, w, 400, "GitHub sign-in is not configured correctly for this installation. Ask your AWS operator to inspect the management logs.")
			return
		}
		reject(ctx, w, 400, "sign_in_cancelled", "Sign-in expired or was cancelled. Start again.", "github_error", safeToken(logctx.Token(oauthError)))
		return
	}
	if f.Expires <= h.now().Unix() || f.Generation != c.Generation || len(f.Verifier) != 43 || code == "" || len(code) > 512 {
		reject(ctx, w, 400, "sign_in_expired", "Sign-in expired or was cancelled. Start again.")
		return
	}
	u, err := h.GitHub.Authenticate(ctx, c, code, f.Verifier)
	if err != nil {
		githubFailed(ctx, w, "sign_in", err.Error(), err)
		return
	}
	g, err := h.grant(ctx, c, u)
	if errors.Is(err, ErrMissing) {
		reject(ctx, w, 403, "access_not_granted", "You signed in successfully, but this GitHub account has not been granted access. Ask the installation owner to add your username.", "user_id", u.ID)
		return
	}
	if err != nil {
		unavailable(ctx, w, "grant_read", err, "user_id", u.ID)
		return
	}
	if old := readCookie(r, sessionCookie); old != "" {
		if _, err = h.Store.Take(ctx, "session:"+digest(old), "value"); err != nil && !errors.Is(err, ErrMissing) {
			unavailable(ctx, w, "session_remove", err, "user_id", u.ID)
			return
		}
	}
	token := secret()
	s := Record{User: u, Generation: c.Generation, Grant: g, CSRF: secret(), Expires: h.now().Add(8 * time.Hour).Unix()}
	if err = h.Store.Create(ctx, "session:"+digest(token), "value", s); err != nil {
		unavailable(ctx, w, "session_write", err, "user_id", u.ID)
		return
	}
	cookie(w, sessionCookie, token, 8*3600)
	slog.InfoContext(ctx, "management_sign_in_succeeded", "user_id", u.ID)
	http.Redirect(w, r, "/", 303)
}

// setupReady reports whether the GitHub App installation is verified.
func (h Handler) setupReady(ctx context.Context) (bool, error) {
	if h.SetupReady == nil {
		return false, nil
	}
	return h.SetupReady(ctx)
}

func (h Handler) home(w http.ResponseWriter, r *http.Request, c Config, s Record, candidate *User) {
	if h.Bootstrap {
		ready, err := h.setupReady(r.Context())
		if err != nil {
			unavailable(r.Context(), w, "setup_readiness_failed", err)
			return
		}
		renderBootstrap(r.Context(), w, c, s, ready)
		return
	}
	grants, err := h.Store.List(r.Context(), grantsKey(c))
	if err != nil {
		unavailable(r.Context(), w, "grant_list", err)
		return
	}
	sort.Slice(grants, func(i, j int) bool { return grants[i].User.Login < grants[j].User.Login })
	p := page{Title: "Your workspace", User: s.User, Owner: c.Owner, Grants: grants, CSRF: s.CSRF, Candidate: candidate, HasConnections: h.Connections != nil}
	if h.Connections != nil {
		h.readiness(r.Context(), &p)
	}
	h.dashboardNext(r.Context(), &p)
	h.reportInstallationDetails(r.Context(), &p)
	if candidate == nil && h.Connections != nil {
		// The no-JavaScript fallback and the application share these checks.
		// Without a snapshot the application loads it from the API, which
		// reports the failure itself.
		view, failed := h.workspaceState(r.Context(), c, s, p, grants)
		if failed == nil {
			p.Bootstrap = view
		} else {
			slog.InfoContext(r.Context(), "workspace_bootstrap_omitted", "reason", failed.reason)
		}
	}
	render(r.Context(), w, 200, p)
}
