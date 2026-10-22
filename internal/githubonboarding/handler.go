// Package githubonboarding implements the one-time GitHub App Manifest handshake.
package githubonboarding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

const Prefix = AppParameterPrefix + "onboarding/"

var statePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,98}[a-z0-9])?$`)

var setupPage = template.Must(template.New("github-setup").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}} · MAR installation</title>{{template "brand-head"}}{{template "journey-head"}}<link rel="stylesheet" href="/github/setup.css">{{if .Waiting}}<script src="/setup/status.js" defer></script><noscript><meta http-equiv="refresh" content="5"></noscript>{{end}}</head><body>
{{template "journey-header"}}
<main data-onboarding="true" data-state="{{.Title}}-{{.Waiting}}-{{.Attention}}" data-poll="{{.Waiting}}" data-poll-url="{{.PollURL}}"{{if .Navigate}} data-navigate="{{.Navigate}}"{{end}}>
<section aria-labelledby="journey-title">{{template "journey-intro"}}{{template "journey-context" .Installation}}<div class="panel">{{template "journey-steps" .Steps}}
<section class="current" aria-labelledby="setup-status-title"><p class="step-label">Step 2 of 3 · Connect GitHub</p>
<h2 id="setup-status-title">{{if .Waiting}}<span class="spinner" aria-hidden="true"></span>{{end}}{{.Title}}</h2><p class="description">{{.Message}}</p>
{{if .UserAction}}<dl class="guidance"><div><dt>Your action</dt><dd>{{template "action-icon"}}<span>{{.UserAction}}</span></dd></div><div><dt>What happens next</dt><dd>{{template "wait-icon"}}<span>{{.Next}}</span></dd></div></dl>{{end}}
{{if .Waiting}}<p class="wait">Allow about a minute for this check. This page checks AWS every 5 seconds.</p><p class="quiet-note" id="long-wait" hidden>This is taking longer than expected. You can check your installation status without creating another App.</p><div class="status-footer"><p class="muted" id="last-checked">Checked {{.CheckedAt}} · Updates automatically</p><a class="text-button" id="refresh-status" href="{{.PollURL}}" data-refresh>↻ Refresh status</a></div>{{end}}
{{if and .Attention .Browser}}<div class="actions"><a class="button" href="/setup">Review installation status →</a></div>{{end}}
{{if .Action}}<p>GitHub asks you to approve creation of a private App for <strong>{{.Owner}}</strong>. Its credentials go directly to your AWS installation; you won’t download or copy them. You can change the App name on GitHub.</p><form method="post" action="{{.Action}}"><input type="hidden" name="manifest" value="{{.Manifest}}"><div class="actions"><button type="submit">Create GitHub App →</button></div></form>{{end}}
{{if .InstallURL}}<div class="actions"><a class="button" href="{{.InstallURL}}">Install the App and choose repositories →</a></div><p class="quiet-note">{{if .Browser}}GitHub brings you back here after approval. MAR verifies the connection automatically.{{else}}After approving access on GitHub, return to your installer to follow progress.{{end}}</p>{{end}}</section>
{{if .LogoSettingsURL}}<details><summary>Set the App logo</summary><p><a href="/assets/github-app-logo.png" download="multi-agent-reviewer.png">Download the approved logo</a>, then open <a href="{{.LogoSettingsURL}}" target="_blank" rel="noopener noreferrer">this App’s settings</a>. Under Display information, upload the PNG and choose Set new avatar. Use <code>#ffffff</code> for the badge background.</p><p>GitHub requires this upload after App creation; it is not part of the manifest.</p></details>{{end}}
<details class="help"><summary>Need help?</summary><p>{{if .Browser}}Open your <a href="/setup">installation status</a> to review progress or resume saved setup. Your GitHub App is retained; don’t create another one.{{else}}Return to the installer command to review progress or resume saved setup.{{end}} Closing this page doesn’t cancel AWS work.</p></details></div></section></main><p id="status-announcement" class="sr-only" role="status" aria-live="polite"></p>{{template "journey-footer"}}</body></html>` + branding.Templates + branding.Journey))

type Parameters interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
}

type Request struct {
	State         string    `json:"state"`
	Owner         string    `json:"owner"`
	OwnerType     string    `json:"owner_type"`
	OwnerID       int64     `json:"owner_id,omitempty"`
	Admin         string    `json:"admin"`
	AdminID       int64     `json:"admin_id,omitempty"`
	AppName       string    `json:"app_name"`
	ManagementURL string    `json:"management_url"`
	WebhookURL    string    `json:"webhook_url"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type Result struct {
	ID            int64             `json:"id"`
	Slug          string            `json:"slug"`
	ClientID      string            `json:"client_id"`
	ClientSecret  string            `json:"client_secret"`
	WebhookSecret string            `json:"webhook_secret"`
	PEM           string            `json:"pem"`
	Owner         Owner             `json:"owner"`
	Permissions   map[string]string `json:"permissions"`
	Events        []string          `json:"events"`
}

type Owner struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

type Converter interface {
	Convert(context.Context, string) (Result, error)
}

type Handler struct {
	Parameters Parameters
	GitHub     Converter
	Now        func() time.Time
	Status     func(context.Context) (BuildStatus, error)
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/github/setup.css" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(setupCSS)
		return
	}
	if branding.ServeHTTP(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	route := knownRoute(r.URL.Path)
	unavailable := page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."}
	if r.Method != http.MethodGet {
		h.reject(w, r, slog.LevelWarn, http.StatusMethodNotAllowed, route, "", fail("method_not_allowed", "onboarding route received a non-GET request", nil), page{Title: "Unable to continue", Message: "This address accepts GET requests only."})
		return
	}
	browser := r.URL.Query().Get("flow") == "browser"
	if route == "/github/install/callback" && browser {
		// GitHub's return is only a hint: it grants nothing, and the
		// authorized installation status reads canonical AWS state. A late,
		// replayed or expired return therefore needs no onboarding request.
		http.Redirect(w, r, "/setup?github=returned", http.StatusSeeOther)
		return
	}
	if browser && route == "/github/setup" {
		identity, err := SetupInstallation(r, h.Parameters, h.now())
		if err != nil {
			h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, "", err, unavailable)
			return
		}
		r = r.WithContext(branding.WithInstallation(r.Context(), identity))
	}
	state := r.URL.Query().Get("state")
	if !statePattern.MatchString(state) {
		h.reject(w, r, slog.LevelWarn, http.StatusBadRequest, route, "", fail("state_invalid", "onboarding state is malformed", nil), page{Title: "Unable to continue", Message: "This setup link is invalid."})
		return
	}
	req, err := h.loadRequest(r.Context(), state)
	if err == nil && !req.valid(h.now()) {
		err = fail("request_expired", "onboarding request is expired or outside its validity window", nil)
		if !req.wellFormed() {
			err = fail("request_invalid", "stored onboarding request is invalid", nil)
		}
	}
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) && typed.Reason == "request_read_failed" {
			h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, state, err, unavailable)
			return
		}
		if route == "/github/setup" && browser {
			// The installation status resumes a cleaned-up, expired or
			// replaced request from canonical setup state.
			slog.WarnContext(r.Context(), "github_onboarding_redirected", append([]any{"route", route}, append(requestAttrs(state), errorAttrs(err)...)...)...)
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		gone := page{Title: "Unable to continue", Message: "This setup link is invalid or expired. Rerun the installer command to resume."}
		if browser {
			// GitHub's one-time credentials cannot be saved without the
			// request. Say so rather than redirecting away from a possibly
			// created App.
			gone = page{Title: "GitHub App not saved", Message: "This GitHub setup request is no longer active, so MAR can’t save credentials from this page. Open your installation status: if it shows your GitHub App as saved or connected, nothing else is needed. If GitHub just created an App that isn’t saved, don’t create another one yet; delete that unused App in your GitHub settings, then resume GitHub setup."}
		}
		h.reject(w, r, slog.LevelWarn, http.StatusGone, route, state, err, gone)
		return
	}
	switch route {
	case "/github/setup":
		view, status, offerErr := h.offer(r.Context(), req, browser)
		view.State, view.Browser = state, browser
		if browser && status < 500 && view.InstallURL == "" && !view.Waiting {
			// This page only bridges saved credentials to GitHub's
			// installation. App creation and every stopped, failed or
			// finished outcome belong to the authorized installation status,
			// which never depends on this setup request.
			level := slog.LevelInfo
			if offerErr != nil {
				level = slog.LevelWarn
			}
			attrs := append([]any{"route", route, "response_status", status}, requestAttrs(state)...)
			slog.Log(r.Context(), level, "github_onboarding_redirected", append(attrs, errorAttrs(offerErr)...)...)
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		if offerErr != nil {
			level := slog.LevelWarn
			if status >= 500 {
				level = slog.LevelError
			}
			h.reject(w, r, level, status, route, state, offerErr, view)
			return
		}
		if browser && view.InstallURL != "" {
			if r.Header.Get("X-MAR-Status") == "1" {
				view.Navigate = view.InstallURL
			} else {
				http.Redirect(w, r, view.InstallURL, http.StatusSeeOther)
				return
			}
		}
		h.render(r.Context(), w, status, view)
	case "/github/manifest/callback":
		h.callback(w, r, req)
	case "/github/install/callback":
		h.render(r.Context(), w, http.StatusOK, page{Title: "Repository access approved", Message: "MAR is verifying the App and saving your GitHub connection. Return to your MAR installation tab to follow progress; you can close this one."})
	default:
		h.reject(w, r, slog.LevelWarn, http.StatusNotFound, route, state, fail("not_found", "unknown onboarding route", nil), page{Title: "Not found", Message: "This page does not exist."})
	}
}

// offer is shared by the installation page and CLI onboarding links. It never
// offers App creation again after conversion starts or credentials are saved,
// and only for a request inside its validity window.
func (h Handler) offer(ctx context.Context, req Request, browser bool) (page, int, error) {
	unavailable := page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."}
	complete, err := h.converted(ctx, req.State)
	if err != nil {
		return unavailable, 503, err
	}
	if complete {
		failed, err := h.marker(ctx, req.State, "failed")
		if err != nil {
			return unavailable, 503, err
		}
		if failed != "" {
			message := "The installer could not use the App GitHub created for this installation. Rerun the installer command; it names the exact recovery step."
			if browser {
				message = "AWS could not verify the GitHub App created for this installation. Keep the existing App and inspect the setup logs in AWS for recovery instructions before resuming setup. Don’t create another App."
			}
			return page{Title: "GitHub App needs attention", Message: message}, 409, fail("attempt_failed", "the installer recorded that the stored App result cannot complete this onboarding request", nil)
		}
		slug, err := h.marker(ctx, req.State, "ready")
		if err != nil {
			return unavailable, 503, err
		}
		if h.Status != nil {
			work, err := h.Status(ctx)
			if err != nil {
				return unavailable, 503, err
			}
			if work.State != "RUNNING" {
				return page{Title: "AWS setup needs attention", Message: "Your GitHub App has been created and its credentials are saved. AWS setup is not confirmed running, so it can’t finish connecting the App. Resume the saved setup from your installation status; don’t create another App."}, 409, fail("setup_worker_stopped", "GitHub App is saved but its installation workflow is not running", nil)
			}
		}
		if slugPattern.MatchString(slug) {
			settings := "https://github.com/settings/apps/" + url.PathEscape(slug)
			if req.OwnerType == "Organization" {
				settings = "https://github.com/organizations/" + url.PathEscape(req.Owner) + "/settings/apps/" + url.PathEscape(slug)
			}
			return page{Title: "GitHub App ready", Message: "Install it now and choose the repositories Multi-Agent Reviewer may access.", InstallURL: "https://github.com/apps/" + slug + "/installations/new", LogoSettingsURL: settings}, 200, nil
		}
		return page{Title: "Preparing your GitHub connection.", Message: "Your GitHub App has been created. AWS is saving and verifying the connection.", Waiting: true, Browser: browser}, 200, nil
	}
	claim, err := h.marker(ctx, req.State, "conversion")
	if err != nil {
		return unavailable, 503, err
	}
	// The credentials are the last read before creation can be offered.
	// Connect stores them before it removes any marker and never deletes
	// them, so a request that read the attempt before or during cleanup
	// still never offers another App.
	saved, err := h.credentialsSaved(ctx)
	if err != nil {
		return unavailable, 503, err
	}
	if saved {
		return page{Title: "GitHub App saved", Message: "This installation already has saved GitHub App credentials, so MAR won’t create another App. Return to your installer to follow progress.", Saved: true}, 200, nil
	}
	// Only the authorized installation status reaches this with an expired
	// request; the unauthenticated routes reject one first. A callback that
	// passed its validity check just before expiry can still save its claimed
	// conversion, so a claim stays in progress for the same grace Connect
	// gives such a callback. After that it can never be saved.
	expired := !req.valid(h.now())
	if claim != "" && !h.now().After(req.ExpiresAt.Add(expiredAttemptGrace)) {
		expired = false
	}
	if expired {
		message := "This GitHub setup request expired before GitHub created an App. Resume GitHub setup to start a new request."
		if claim != "" {
			message = "This GitHub setup request expired while GitHub was creating an App, so MAR can’t save that App. If GitHub created one, don’t create another yet: delete that unused App in your GitHub settings, then resume GitHub setup."
		}
		return page{Title: "GitHub setup request expired", Message: message}, 410, fail("request_expired", "onboarding request expired before its App was saved", nil)
	}
	if claim != "" {
		message := "App creation was already started. Reload the original GitHub callback tab to retry saving its credentials. Do not create another App; if that tab is unavailable, inspect the existing App and setup state in AWS before recovery."
		if browser {
			message = "App creation was already started. If GitHub’s return page showed an error, go back to it and reload it to retry saving the same App’s credentials. Do not create another App; if that page is unavailable, inspect the existing App and setup state in AWS before recovery."
		}
		return page{Title: "Continue the existing GitHub App", Message: message}, 409, nil
	}
	manifest := req.manifest()
	if browser {
		manifest["redirect_url"] = strings.TrimRight(req.ManagementURL, "/") + "/github/manifest/callback?flow=browser"
		manifest["setup_url"] = strings.TrimRight(req.ManagementURL, "/") + "/github/install/callback?state=" + url.QueryEscape(req.State) + "&flow=browser"
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return page{Title: "Unable to continue", Message: "The App configuration could not be prepared."}, 503, fail("manifest_failed", "App manifest could not be encoded", err)
	}
	return page{Title: "Connect GitHub", Message: "This creates the GitHub App required by Multi-Agent Reviewer.", Owner: req.Owner, State: req.State, Manifest: string(raw), Action: req.action()}, 200, nil
}

// credentialsSaved reports whether management sign-in credentials exist.
// Connect stores them from GitHub's result before the attempt's ready marker,
// never removes them, and refuses a new App while they exist. Only presence is
// read, so nothing is decrypted.
func (h Handler) credentialsSaved(ctx context.Context) (bool, error) {
	_, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(management.ConfigParameter)})
	if parameterNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, awsFailure(ctx, "credentials_read_failed", "SSM", "GetParameter", "management sign-in", err, "saved GitHub App credentials could not be checked (%s)")
	}
	return true, nil
}

func setupURL(state string, browser bool) string {
	address := "/github/setup?state=" + url.QueryEscape(state)
	if browser {
		address += "&flow=browser"
	}
	return address
}

func (h Handler) callback(w http.ResponseWriter, r *http.Request, req Request) {
	const route = "/github/manifest/callback"
	recovery := page{Title: "App created but setup needs recovery", Message: "The one-time credentials could not be retained. Do not create another App; return to the installer for recovery instructions."}
	converted, err := h.converted(r.Context(), req.State)
	if err != nil {
		h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, req.State, err, page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."})
		return
	}
	if converted {
		http.Redirect(w, r, setupURL(req.State, r.URL.Query().Get("flow") == "browser"), http.StatusSeeOther)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" || len(code) > 256 || strings.ContainsAny(code, "\r\n\x00") {
		h.reject(w, r, slog.LevelWarn, http.StatusBadRequest, route, req.State, fail("code_invalid", "GitHub creation code is missing or malformed", nil), page{Title: "Unable to continue", Message: "GitHub did not return a valid creation code."})
		return
	}
	// Bind this attempt to one manifest code before consuming it. A retry of
	// the same one-time code can recover a transient response; another App's
	// callback cannot race it and replace the selected conversion.
	sum := sha256.Sum256([]byte(code))
	claim := hex.EncodeToString(sum[:])
	_, claimErr := h.Parameters.PutParameter(r.Context(), &ssm.PutParameterInput{Name: aws.String(path(req.State, "conversion")), Type: types.ParameterTypeString, Value: aws.String(claim), Overwrite: aws.Bool(false)})
	var claimed *types.ParameterAlreadyExists
	if errors.As(claimErr, &claimed) {
		prior, readErr := h.marker(r.Context(), req.State, "conversion")
		if readErr != nil {
			h.reject(w, r, slog.LevelError, 503, route, req.State, readErr, recovery)
			return
		}
		if prior != claim {
			h.reject(w, r, slog.LevelWarn, 409, route, req.State, fail("conversion_conflict", "another manifest conversion already belongs to this setup attempt", nil), page{Title: "Continue the existing GitHub App", Message: "Another App creation is already associated with this setup. Refresh the original callback or recover the existing App from AWS; do not create another App."})
			return
		}
	} else if claimErr != nil {
		h.reject(w, r, slog.LevelError, 503, route, req.State, awsFailure(r.Context(), "conversion_claim_failed", "SSM", "PutParameter", "conversion claim", claimErr, "GitHub conversion could not be reserved (%s)"), recovery)
		return
	}
	result, err := h.GitHub.Convert(r.Context(), code)
	if err != nil {
		converted, markerErr := h.converted(r.Context(), req.State)
		if markerErr == nil && converted {
			h.render(r.Context(), w, http.StatusOK, page{Title: "GitHub App created", Message: "Return to the installer to resume setup."})
			return
		}
		message := "GitHub App creation could not be completed. Reload this callback tab to retry the same App. Do not create another App."
		var rejected *Error
		if errors.As(err, &rejected) && rejected.Reason == "github_rejected" && (rejected.HTTPStatus == 404 || rejected.HTTPStatus == 422) {
			// A used code can reject after an earlier or concurrent callback
			// obtained credentials. Rejection cannot safely release its claim.
			message = "GitHub no longer accepts this creation code. Inspect the existing GitHub App and saved setup in AWS before recovery; an earlier callback may have obtained credentials. Resume the original installer for recovery instructions. Do not create another App or delete saved credentials to bypass an unknown outcome."
		}
		h.reject(w, r, slog.LevelError, http.StatusBadGateway, route, req.State, withReason("conversion_failed", "GitHub App conversion failed", err), page{Title: "Unable to continue", Message: message})
		return
	}
	if err = validateConvertibleResult(result); err != nil {
		h.reject(w, r, slog.LevelError, http.StatusBadGateway, route, req.State, fail("result_invalid", "GitHub returned an invalid credential response", err), page{Title: "Unable to continue", Message: "GitHub returned an invalid credential response. Return to the installer for recovery instructions."})
		return
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > 4096 {
		h.reject(w, r, slog.LevelError, http.StatusBadGateway, route, req.State, fail("result_too_large", "GitHub credentials exceed secure parameter storage", err), page{Title: "Unable to continue", Message: "GitHub returned credentials too large for secure storage. Return to the installer for recovery instructions."})
		return
	}
	var exists *types.ParameterAlreadyExists
	for attempt := 0; attempt < 3; attempt++ {
		_, err = h.Parameters.PutParameter(r.Context(), &ssm.PutParameterInput{Name: aws.String(path(req.State, "result")), Type: types.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(false)})
		if err == nil {
			break
		}
		if errors.As(err, &exists) {
			break
		}
		select {
		case <-r.Context().Done():
			attempt = 3
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	if errors.As(err, &exists) {
		stored, found, loadErr := h.loadResult(r.Context(), req.State)
		if loadErr != nil || !found {
			if loadErr == nil {
				loadErr = fail("result_unreadable", "stored onboarding result disappeared after a conflicting write", nil)
			}
			h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, req.State, withReason("result_unreadable", "stored onboarding result could not be read", loadErr), recovery)
			return
		}
		if !sameConversion(stored, result) {
			h.reject(w, r, slog.LevelError, http.StatusConflict, route, req.State, fail("result_conflict", "credentials from an earlier App creation are already stored for this onboarding request", nil), page{Title: "App created but setup needs recovery", Message: "Credentials from an earlier App creation are already stored. Do not create another App; return to the installer for recovery instructions."})
			return
		}
		result = stored
	} else if err != nil {
		h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, req.State, awsFailure(r.Context(), "result_store_failed", "SSM", "PutParameter", "onboarding result", err, "GitHub App credentials could not be stored (%s)"), recovery)
		return
	}
	if markerErr := h.markComplete(r.Context(), req.State, result.Slug); markerErr != nil {
		h.reject(w, r, slog.LevelError, http.StatusServiceUnavailable, route, req.State, markerErr, page{Title: "App created; installer confirmation delayed", Message: "The credentials are safe. Return to the installer; it can resume setup."})
		return
	}
	http.Redirect(w, r, setupURL(req.State, r.URL.Query().Get("flow") == "browser"), http.StatusSeeOther)
}

// reject records one structured failure before rendering a non-2xx page. The
// record carries a digest of the state, never the state, code or credentials.
func (h Handler) reject(w http.ResponseWriter, r *http.Request, level slog.Level, status int, route, state string, err error, p page) {
	p.State, p.Browser = state, r.URL.Query().Get("flow") == "browser"
	attrs := append([]any{"route", route, "response_status", status}, requestAttrs(state)...)
	attrs = append(attrs, errorAttrs(err)...)
	slog.Log(r.Context(), level, "github_onboarding_failed", attrs...)
	h.render(r.Context(), w, status, p)
}

// knownRoute bounds the logged route to the handler's fixed paths.
func knownRoute(p string) string {
	switch p {
	case "/github/setup", "/github/manifest/callback", "/github/install/callback":
		return p
	}
	return "unknown"
}

// requestAttrs identifies the onboarding attempt. Request correlation
// (request_id, lambda_request_id) comes from the management request context
// through logctx, since this handler is served under management.
func requestAttrs(state string) []any {
	if state == "" {
		return nil
	}
	return []any{"state_digest", stateDigest(state)}
}

// stateDigest correlates handler and installer records for one onboarding
// attempt without logging the state, which authorizes the setup link.
func stateDigest(state string) string {
	sum := sha256.Sum256([]byte(state))
	return hex.EncodeToString(sum[:6])
}

type page struct {
	Installation                                                                branding.Installation
	CheckedAt                                                                   string
	Title, Message, Owner, State, Manifest, Action, InstallURL, LogoSettingsURL string
	Waiting                                                                     bool
	Browser, Attention                                                          bool
	// Saved reports canonical App credentials without an attempt to finish.
	Saved                               bool
	PollURL, Navigate, UserAction, Next string
}

// Steps places every GitHub App page in the Connect GitHub step.
func (page) Steps() []branding.Step { return branding.Steps(1, 1) }

func (h Handler) render(ctx context.Context, w http.ResponseWriter, status int, p page) {
	p.Installation = branding.InstallationFrom(ctx)
	p.CheckedAt = h.now().UTC().Format("15:04:05 UTC")
	p.Attention = status >= 400
	if statePattern.MatchString(p.State) {
		p.PollURL = setupURL(p.State, p.Browser)
	}
	if p.Waiting {
		p.UserAction = "None. Keep this page open."
		p.Next = "Choose repositories on GitHub once AWS finishes checking your App."
		if p.Browser {
			p.Next = "This page will take you to GitHub to choose repositories, then bring you back to finish setup."
		}
	}
	w.WriteHeader(status)
	if err := setupPage.Execute(w, p); err != nil {
		attrs := append([]any{"response_status", status}, requestAttrs(p.State)...)
		slog.ErrorContext(ctx, "github_onboarding_failed", append(attrs, errorAttrs(fail("render_failed", "onboarding page could not be rendered", err))...)...)
	}
}

func (h Handler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h Handler) loadRequest(ctx context.Context, state string) (Request, error) {
	var req Request
	out, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, "request")), WithDecryption: aws.Bool(true)})
	if err != nil {
		if parameterNotFound(err) {
			return req, fail("request_missing", "no onboarding request exists for this state", nil)
		}
		return req, awsFailure(ctx, "request_read_failed", "SSM", "GetParameter", "onboarding request", err, "onboarding request could not be read (%s)")
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil || len(*out.Parameter.Value) > 4096 || json.Unmarshal([]byte(*out.Parameter.Value), &req) != nil || req.State != state {
		return req, fail("request_invalid", "stored onboarding request is invalid", nil)
	}
	return req, nil
}

func (h Handler) complete(ctx context.Context, state string) (bool, error) {
	value, err := h.marker(ctx, state, "complete")
	return value != "", err
}

func (h Handler) converted(ctx context.Context, state string) (bool, error) {
	complete, err := h.complete(ctx, state)
	if err != nil || complete {
		return complete, err
	}
	stored, found, err := h.loadResult(ctx, state)
	if err != nil || !found {
		return false, err
	}
	// The stored result alone proves conversion; the marker only speeds later
	// checks, so a failed write is recorded rather than failing the page.
	if err = h.markComplete(ctx, state, stored.Slug); err != nil {
		slog.WarnContext(ctx, "github_onboarding_marker_failed", append(requestAttrs(state), errorAttrs(err)...)...)
	}
	return true, nil
}

func (h Handler) loadResult(ctx context.Context, state string) (Result, bool, error) {
	var result Result
	out, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, "result")), WithDecryption: aws.Bool(true)})
	if err != nil {
		if parameterNotFound(err) {
			return result, false, nil
		}
		return result, false, awsFailure(ctx, "result_read_failed", "SSM", "GetParameter", "onboarding result", err, "stored onboarding result could not be read (%s)")
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil || len(*out.Parameter.Value) > 4096 || json.Unmarshal([]byte(*out.Parameter.Value), &result) != nil {
		return result, false, fail("stored_result_invalid", "stored conversion result is invalid", nil)
	}
	if err = validateConvertibleResult(result); err != nil {
		return result, false, fail("stored_result_invalid", "stored conversion result is invalid", err)
	}
	return result, true, nil
}

func (h Handler) markComplete(ctx context.Context, state, slug string) error {
	if !slugPattern.MatchString(slug) {
		return fail("complete_marker_invalid", "complete marker slug is invalid", nil)
	}
	_, err := h.Parameters.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(path(state, "complete")), Type: types.ParameterTypeString, Value: aws.String(slug), Overwrite: aws.Bool(false)})
	if err == nil {
		return nil
	}
	var exists *types.ParameterAlreadyExists
	if !errors.As(err, &exists) {
		return awsFailure(ctx, "complete_marker_failed", "SSM", "PutParameter", "onboarding complete marker", err, "onboarding complete marker could not be stored (%s)")
	}
	existing, markerErr := h.marker(ctx, state, "complete")
	if markerErr != nil {
		return markerErr
	}
	if existing != slug {
		return fail("complete_marker_conflict", "complete marker already records a different App", nil)
	}
	return nil
}

func sameConversion(stored, incoming Result) bool {
	return stored.ID == incoming.ID && stored.Slug == incoming.Slug && stored.ClientID == incoming.ClientID && stored.ClientSecret == incoming.ClientSecret && stored.WebhookSecret == incoming.WebhookSecret && stored.PEM == incoming.PEM
}

func (h Handler) marker(ctx context.Context, state, name string) (string, error) {
	out, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, name))})
	if err != nil {
		if parameterNotFound(err) {
			return "", nil
		}
		return "", awsFailure(ctx, "marker_read_failed", "SSM", "GetParameter", "onboarding "+name+" marker", err, "onboarding marker could not be read (%s)")
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return "", fail("marker_invalid", "onboarding marker response is invalid", nil)
	}
	return aws.ToString(out.Parameter.Value), nil
}

func path(state, name string) string { return Prefix + state + "/" + name }

// valid reports a well-formed request inside its 24-hour window. The
// unauthenticated handler routes always require it.
func (r Request) valid(now time.Time) bool {
	return r.wellFormed() && !now.After(r.ExpiresAt) && !r.ExpiresAt.After(now.Add(25*time.Hour))
}

func (r Request) wellFormed() bool {
	if r.OwnerID < 0 || r.AdminID < 0 || !statePattern.MatchString(r.State) || !validOwner(r.Owner) || !validOwner(r.Admin) || (r.OwnerType != "User" && r.OwnerType != "Organization") || r.AppName == "" || len(r.AppName) > 100 {
		return false
	}
	for _, raw := range []string{r.ManagementURL, r.WebhookURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
	}
	return true
}

func validOwner(value string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`).MatchString(value) && !strings.Contains(value, "--")
}

func (r Request) action() string {
	state := "?state=" + url.QueryEscape(r.State)
	if r.OwnerType == "Organization" {
		return "https://github.com/organizations/" + r.Owner + "/settings/apps/new" + state
	}
	return "https://github.com/settings/apps/new" + state
}

func permissions() map[string]string {
	return map[string]string{"contents": "read", "pull_requests": "write", "checks": "write"}
}

func (r Request) manifest() map[string]any {
	return map[string]any{
		"name": r.AppName, "url": r.ManagementURL, "hook_attributes": map[string]any{"url": r.WebhookURL, "active": true},
		"redirect_url": strings.TrimRight(r.ManagementURL, "/") + "/github/manifest/callback", "callback_urls": []string{strings.TrimRight(r.ManagementURL, "/") + "/auth/callback"},
		"setup_url": strings.TrimRight(r.ManagementURL, "/") + "/github/install/callback?state=" + url.QueryEscape(r.State), "setup_on_update": false,
		"request_oauth_on_install": false, "public": false, "default_permissions": permissions(), "default_events": []string{"pull_request", "check_run"},
	}
}

func validateResult(req Request, result Result) error {
	if validateConvertibleResult(result) != nil || result.Owner.Type != req.OwnerType || (req.OwnerID > 0 && result.Owner.ID != req.OwnerID) || (req.OwnerID == 0 && !strings.EqualFold(result.Owner.Login, req.Owner)) {
		return errors.New("invalid conversion response")
	}
	if !acceptedEvents(result.Events) || (len(result.Permissions) != len(permissions()) && len(result.Permissions) != len(permissions())+1) {
		return errors.New("unexpected App access")
	}
	for k, v := range permissions() {
		if result.Permissions[k] != v {
			return fmt.Errorf("unexpected permission %s", k)
		}
	}
	for k, v := range result.Permissions {
		if k == "metadata" && v == "read" {
			continue
		}
		if permissions()[k] != v {
			return fmt.Errorf("unexpected permission %s", k)
		}
	}
	return nil
}

// Pull-request-only remains valid: GitHub subscribes Apps with Checks write
// permission to Check run events whether or not the event list names them.
func acceptedEvents(events []string) bool {
	seen := map[string]bool{}
	for _, event := range events {
		if seen[event] {
			return false
		}
		seen[event] = true
	}
	if !seen["pull_request"] || len(seen) > 2 {
		return false
	}
	return len(seen) == 1 || seen["check_run"]
}

func validateConvertibleResult(result Result) error {
	if result.ID <= 0 || !slugPattern.MatchString(result.Slug) || result.ClientID == "" || len(result.ClientID) > 128 || result.ClientSecret == "" || len(result.ClientSecret) > 512 || result.WebhookSecret == "" || len(result.WebhookSecret) > 512 || !strings.Contains(result.PEM, "PRIVATE KEY") || len(result.PEM) > 3500 || !validOwner(result.Owner.Login) || result.Owner.ID <= 0 || (result.Owner.Type != "User" && result.Owner.Type != "Organization") || len(result.Permissions) > 16 || len(result.Events) > 16 {
		return errors.New("invalid conversion response")
	}
	return nil
}

type Client struct {
	HTTP   *http.Client
	APIURL string
}

func (c Client) Convert(ctx context.Context, code string) (Result, error) {
	var result Result
	base := strings.TrimRight(c.APIURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/app-manifests/"+url.PathEscape(code)+"/conversions", nil)
	if err != nil {
		return result, fail("github_request_invalid", "GitHub conversion request could not be prepared", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if err = readGitHub(client, req, "convert_manifest", "GitHub conversion", &result, http.StatusCreated); err != nil {
		return Result{}, err
	}
	return result, nil
}

// readGitHub performs one GitHub API call. Failures name the operation, the
// HTTP status and GitHub's request ID, never the response body. A rate limit
// (429, or 403 with no remaining quota) is github_rate_limited and a 5xx or
// transport failure is github_unavailable; any other status is
// github_rejected.
func readGitHub(client *http.Client, req *http.Request, operation, label string, result any, want int) error {
	resp, err := client.Do(req)
	if err != nil || resp == nil {
		return &Error{Reason: "github_unavailable", Message: fmt.Sprintf("%s unavailable (%s)", label, operation), Operation: operation, Cause: err}
	}
	defer resp.Body.Close()
	requestID := githubRequestID(resp.Header.Get("X-GitHub-Request-Id"))
	failure := func(reason, message string, cause error) error {
		return &Error{Reason: reason, Message: message, Operation: operation, HTTPStatus: resp.StatusCode, GitHubRequestID: requestID, Cause: cause}
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10+1))
	if resp.StatusCode != want {
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0":
			return failure("github_rate_limited", fmt.Sprintf("%s rate-limited by GitHub (HTTP %d, %s, request %s)", label, resp.StatusCode, operation, requestID), nil)
		case resp.StatusCode >= 500:
			return failure("github_unavailable", fmt.Sprintf("%s unavailable (HTTP %d, %s, request %s)", label, resp.StatusCode, operation, requestID), nil)
		}
		return failure("github_rejected", fmt.Sprintf("%s rejected (HTTP %d, %s, request %s)", label, resp.StatusCode, operation, requestID), nil)
	}
	if readErr != nil || len(raw) > 256<<10 {
		return failure("github_response_invalid", fmt.Sprintf("%s response is unreadable or too large (%s, request %s)", label, operation, requestID), readErr)
	}
	if result != nil && json.Unmarshal(raw, result) != nil {
		return failure("github_response_invalid", fmt.Sprintf("%s response is invalid (%s, request %s)", label, operation, requestID), nil)
	}
	return nil
}

var githubRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,64}$`)

func githubRequestID(value string) string {
	if githubRequestIDPattern.MatchString(value) {
		return value
	}
	return "unavailable"
}

// Error is a MAR-authored onboarding failure. Error() is only Message, which
// never contains SDK text, GitHub response bodies, credentials or the
// onboarding state. Reason is the stable category for structured logs;
// Operation, HTTPStatus and GitHubRequestID identify a failed GitHub call.
// StateDigest identifies the onboarding attempt the failure concerns.
type Error struct {
	Reason          string
	Message         string
	Operation       string
	HTTPStatus      int
	GitHubRequestID string
	StateDigest     string
	Cause           error
}

func (e *Error) Error() string {
	if e == nil || e.Message == "" {
		return "GitHub onboarding failed"
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// AuthoredFailure marks the text as MAR-authored (see reviewer.FailureMessage).
func (e *Error) AuthoredFailure() {}

// GitHubCall reports the failed GitHub API call, if any, so management can
// classify a readiness failure as upstream and log its identity.
func (e *Error) GitHubCall() (operation string, status int, requestID string) {
	return e.Operation, e.HTTPStatus, e.GitHubRequestID
}

func fail(reason, message string, cause error) error {
	return &Error{Reason: reason, Message: message, Cause: cause}
}

// withReason re-categorizes err for its caller while keeping its message and
// GitHub call details; the original reason is logged as cause_reason.
func withReason(reason, message string, err error) error {
	var typed *Error
	if errors.As(err, &typed) {
		copied := *typed
		copied.Reason, copied.Cause = reason, err
		return &copied
	}
	return fail(reason, message, err)
}

// withState records the onboarding attempt on the first onboarding failure in
// err's chain that does not name one yet.
func withState(err error, state string) error {
	var typed *Error
	if errors.As(err, &typed) && typed.StateDigest == "" {
		typed.StateDigest = stateDigest(state)
	}
	return err
}

// awsFailure keeps only allowlisted SDK metadata (artifacts.ServiceFailure);
// format receives the sanitized AWS error code.
func awsFailure(ctx context.Context, reason, service, operation, target string, err error, format string) error {
	cause := artifacts.ServiceFailure(ctx, service, operation, target, err)
	d, _ := artifacts.ServiceDetails(cause)
	return &Error{Reason: reason, Message: fmt.Sprintf(format, d.Code), Cause: cause}
}

// errorAttrs returns the structured fields that differentiate err without its
// text: reason, the MAR message, the failed GitHub call and allowlisted AWS
// metadata. Errors not authored here report reason "unclassified".
func errorAttrs(err error) []any {
	if err == nil {
		return nil
	}
	var typed *Error
	if !errors.As(err, &typed) {
		return []any{"reason", "unclassified", "error_type", fmt.Sprintf("%T", err)}
	}
	attrs := []any{"reason", typed.Reason, "message", typed.Error()}
	if typed.Operation != "" {
		attrs = append(attrs, "github_operation", typed.Operation)
	}
	if typed.HTTPStatus != 0 {
		attrs = append(attrs, "http_status", typed.HTTPStatus)
	}
	if typed.GitHubRequestID != "" {
		attrs = append(attrs, "github_request_id", typed.GitHubRequestID)
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, "aws_service", d.Service, "aws_operation", d.Operation, "error_code", d.Code, "service_request_id", d.RequestID, "transport", d.Transport)
		if d.HTTPStatus != 0 && typed.HTTPStatus == 0 {
			attrs = append(attrs, "http_status", d.HTTPStatus)
		}
	}
	var inner *Error
	if errors.As(typed.Cause, &inner) && inner.Reason != typed.Reason {
		attrs = append(attrs, "cause_reason", inner.Reason)
	}
	if typed.Cause != nil {
		attrs = append(attrs, "error_type", fmt.Sprintf("%T", typed.Cause))
	}
	return attrs
}
