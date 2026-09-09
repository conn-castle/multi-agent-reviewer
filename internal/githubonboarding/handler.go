// Package githubonboarding implements the one-time GitHub App Manifest handshake.
package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
)

const Prefix = "/multi-agent-reviewer/github-app/onboarding/"

var statePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,98}[a-z0-9])?$`)

var setupPage = template.Must(template.New("github-setup").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}} · Multi-Agent Reviewer</title>{{template "brand-head"}}<style>body{font:16px system-ui;max-width:44rem;margin:4rem auto;padding:0 1rem;line-height:1.5}button,a.button{display:inline-block;background:#24292f;color:white;border:0;border-radius:.4rem;padding:.7rem 1rem;text-decoration:none;font:inherit;cursor:pointer}code{word-break:break-all}header{display:flex;align-items:center;gap:12px;margin-bottom:2rem}header img{width:44px;height:44px}.branding{border-top:1px solid #d0d7de;margin-top:2rem;padding-top:1rem}</style></head><body><header><img src="/assets/logo.svg" alt="" width="44" height="44"><strong>Multi-Agent Reviewer</strong></header><main><h1>{{.Title}}</h1><p>{{.Message}}</p>{{if .Action}}<p>GitHub will ask you to approve creation of a private App for <strong>{{.Owner}}</strong>. Its credentials are delivered directly to this installation; you will not download or copy them.</p><form method="post" action="{{.Action}}"><input type="hidden" name="manifest" value="{{.Manifest}}"><button type="submit">Create GitHub App</button></form>{{end}}{{if .InstallURL}}<p><a class="button" href="{{.InstallURL}}">Install the App and choose repositories</a></p><p>You may close this page after installation. The installer will detect and verify it automatically.</p>{{end}}{{if .LogoSettingsURL}}<section class="branding"><h2>Set the App logo</h2><p><a href="/assets/github-app-logo.png" download="multi-agent-reviewer.png">Download the approved logo</a>, then open <a href="{{.LogoSettingsURL}}" target="_blank" rel="noopener noreferrer">this App’s settings</a>. Under Display information, upload the PNG and choose Set new avatar. Use <code>#ffffff</code> for the badge background.</p><p>GitHub requires this upload after App creation; it is not part of the manifest.</p></section>{{end}}</main></body></html>` + branding.Templates))

type Parameters interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
}

type Request struct {
	State         string    `json:"state"`
	Owner         string    `json:"owner"`
	OwnerType     string    `json:"owner_type"`
	Admin         string    `json:"admin"`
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
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if branding.ServeHTTP(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodGet {
		h.render(w, http.StatusMethodNotAllowed, page{Title: "Unable to continue", Message: "This address accepts GET requests only."})
		return
	}
	state := r.URL.Query().Get("state")
	if !statePattern.MatchString(state) {
		h.render(w, http.StatusBadRequest, page{Title: "Unable to continue", Message: "This setup link is invalid."})
		return
	}
	req, err := h.loadRequest(r.Context(), state)
	if err != nil || req.State != state || !req.valid(h.now()) {
		h.render(w, http.StatusGone, page{Title: "Unable to continue", Message: "This setup link is invalid or expired. Rerun the installer command to resume."})
		return
	}
	switch r.URL.Path {
	case "/github/setup":
		complete, markerErr := h.converted(r.Context(), state)
		if markerErr != nil {
			h.render(w, http.StatusServiceUnavailable, page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."})
			return
		}
		if complete {
			failed, failedErr := h.marker(r.Context(), state, "failed")
			if failedErr != nil {
				h.render(w, http.StatusServiceUnavailable, page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."})
				return
			}
			if failed != "" {
				h.render(w, http.StatusConflict, page{Title: "GitHub App needs attention", Message: "The created App did not match this installation. Return to the installer for the exact recovery step."})
				return
			}
			slug, readyErr := h.marker(r.Context(), state, "ready")
			if readyErr != nil {
				h.render(w, http.StatusServiceUnavailable, page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."})
				return
			}
			if slugPattern.MatchString(slug) {
				logoSettingsURL := "https://github.com/settings/apps/" + url.PathEscape(slug)
				if req.OwnerType == "Organization" {
					logoSettingsURL = "https://github.com/organizations/" + url.PathEscape(req.Owner) + "/settings/apps/" + url.PathEscape(slug)
				}
				h.render(w, http.StatusOK, page{Title: "GitHub App ready", Message: "Install it now and choose the repositories Multi-Agent Reviewer may access.", InstallURL: "https://github.com/apps/" + slug + "/installations/new", LogoSettingsURL: logoSettingsURL})
			} else {
				w.Header().Set("Refresh", "3")
				h.render(w, http.StatusOK, page{Title: "Securing App credentials", Message: "The installer is storing and verifying the credentials GitHub returned. This page will continue automatically."})
			}
			return
		}
		manifest, err := json.Marshal(req.manifest())
		if err != nil {
			h.render(w, http.StatusServiceUnavailable, page{Title: "Unable to continue", Message: "The App configuration could not be prepared."})
			return
		}
		h.render(w, http.StatusOK, page{Title: "Connect GitHub", Message: "This creates the GitHub App required by Multi-Agent Reviewer.", Owner: req.Owner, State: state, Manifest: string(manifest), Action: req.action()})
	case "/github/manifest/callback":
		h.callback(w, r, req)
	case "/github/install/callback":
		h.render(w, http.StatusOK, page{Title: "Repository access approved", Message: "The installer is validating the App and finishing configuration. You may close this page."})
	default:
		h.render(w, http.StatusNotFound, page{Title: "Not found", Message: "This page does not exist."})
	}
}

func (h Handler) callback(w http.ResponseWriter, r *http.Request, req Request) {
	converted, err := h.converted(r.Context(), req.State)
	if err != nil {
		h.render(w, http.StatusServiceUnavailable, page{Title: "Unable to continue", Message: "Setup state could not be checked. Retry shortly."})
		return
	}
	if converted {
		http.Redirect(w, r, "/github/setup?state="+url.QueryEscape(req.State), http.StatusSeeOther)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" || len(code) > 256 || strings.ContainsAny(code, "\r\n\x00") {
		h.render(w, http.StatusBadRequest, page{Title: "Unable to continue", Message: "GitHub did not return a valid creation code."})
		return
	}
	result, err := h.GitHub.Convert(r.Context(), code)
	if err != nil {
		converted, markerErr := h.converted(r.Context(), req.State)
		if markerErr == nil && converted {
			h.render(w, http.StatusOK, page{Title: "GitHub App created", Message: "Return to the installer to resume setup."})
			return
		}
		h.render(w, http.StatusBadGateway, page{Title: "Unable to continue", Message: "GitHub App creation could not be completed. Return to the installer and retry."})
		return
	}
	if err = validateConvertibleResult(result); err != nil {
		h.render(w, http.StatusBadGateway, page{Title: "Unable to continue", Message: "GitHub returned an invalid credential response. Return to the installer for recovery instructions."})
		return
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > 4096 {
		h.render(w, http.StatusBadGateway, page{Title: "Unable to continue", Message: "GitHub returned credentials too large for secure storage. Return to the installer for recovery instructions."})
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
			h.render(w, http.StatusServiceUnavailable, page{Title: "App created but setup needs recovery", Message: "The one-time credentials could not be retained. Do not create another App; return to the installer for recovery instructions."})
			return
		}
		if !sameConversion(stored, result) {
			h.render(w, http.StatusConflict, page{Title: "App created but setup needs recovery", Message: "Credentials from an earlier App creation are already stored. Do not create another App; return to the installer for recovery instructions."})
			return
		}
		result = stored
	} else if err != nil {
		h.render(w, http.StatusServiceUnavailable, page{Title: "App created but setup needs recovery", Message: "The one-time credentials could not be retained. Do not create another App; return to the installer for recovery instructions."})
		return
	}
	if markerErr := h.markComplete(r.Context(), req.State, result.Slug); markerErr != nil {
		h.render(w, http.StatusServiceUnavailable, page{Title: "App created; installer confirmation delayed", Message: "The credentials are safe. Return to the installer; it can resume setup."})
		return
	}
	http.Redirect(w, r, "/github/setup?state="+url.QueryEscape(req.State), http.StatusSeeOther)
}

type page struct{ Title, Message, Owner, State, Manifest, Action, InstallURL, LogoSettingsURL string }

func (h Handler) render(w http.ResponseWriter, status int, p page) {
	w.WriteHeader(status)
	if err := setupPage.Execute(w, p); err != nil {
		return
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
	if err != nil || out == nil || out.Parameter == nil || out.Parameter.Value == nil || len(*out.Parameter.Value) > 4096 || json.Unmarshal([]byte(*out.Parameter.Value), &req) != nil {
		return req, errors.New("onboarding request unavailable")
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
	_ = h.markComplete(ctx, state, stored.Slug)
	return true, nil
}

func (h Handler) loadResult(ctx context.Context, state string) (Result, bool, error) {
	var result Result
	out, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, "result")), WithDecryption: aws.Bool(true)})
	if err != nil {
		if parameterNotFound(err) {
			return result, false, nil
		}
		return result, false, err
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil || len(*out.Parameter.Value) > 4096 || json.Unmarshal([]byte(*out.Parameter.Value), &result) != nil {
		return result, false, errors.New("stored conversion result is invalid")
	}
	if err = validateConvertibleResult(result); err != nil {
		return result, false, err
	}
	return result, true, nil
}

func (h Handler) markComplete(ctx context.Context, state, slug string) error {
	if !slugPattern.MatchString(slug) {
		return errors.New("complete marker slug is invalid")
	}
	_, err := h.Parameters.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(path(state, "complete")), Type: types.ParameterTypeString, Value: aws.String(slug), Overwrite: aws.Bool(false)})
	if err == nil {
		return nil
	}
	var exists *types.ParameterAlreadyExists
	if !errors.As(err, &exists) {
		return err
	}
	existing, markerErr := h.marker(ctx, state, "complete")
	if markerErr != nil {
		return markerErr
	}
	if existing != slug {
		return errors.New("complete marker already records a different App")
	}
	return nil
}

func sameConversion(stored, incoming Result) bool {
	return stored.ID == incoming.ID && stored.Slug == incoming.Slug && stored.ClientID == incoming.ClientID && stored.ClientSecret == incoming.ClientSecret && stored.WebhookSecret == incoming.WebhookSecret && stored.PEM == incoming.PEM
}

func (h Handler) marker(ctx context.Context, state, name string) (string, error) {
	out, err := h.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, name))})
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && api.ErrorCode() == "ParameterNotFound" {
			return "", nil
		}
		return "", err
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return "", errors.New("invalid marker response")
	}
	return aws.ToString(out.Parameter.Value), nil
}

func path(state, name string) string { return Prefix + state + "/" + name }

func (r Request) valid(now time.Time) bool {
	if !statePattern.MatchString(r.State) || !validOwner(r.Owner) || !validOwner(r.Admin) || (r.OwnerType != "User" && r.OwnerType != "Organization") || r.AppName == "" || len(r.AppName) > 100 || now.After(r.ExpiresAt) || r.ExpiresAt.After(now.Add(25*time.Hour)) {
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
	return map[string]string{"contents": "read", "pull_requests": "write", "issues": "write", "checks": "write", "statuses": "read"}
}

func (r Request) manifest() map[string]any {
	return map[string]any{
		"name": r.AppName, "url": r.ManagementURL, "hook_attributes": map[string]any{"url": r.WebhookURL, "active": true},
		"redirect_url": strings.TrimRight(r.ManagementURL, "/") + "/github/manifest/callback", "callback_urls": []string{strings.TrimRight(r.ManagementURL, "/") + "/auth/callback"},
		"setup_url": strings.TrimRight(r.ManagementURL, "/") + "/github/install/callback?state=" + url.QueryEscape(r.State), "setup_on_update": false,
		"request_oauth_on_install": false, "public": false, "default_permissions": permissions(), "default_events": []string{"pull_request"},
	}
}

func validateResult(req Request, result Result) error {
	if validateConvertibleResult(result) != nil || !strings.EqualFold(result.Owner.Login, req.Owner) || result.Owner.Type != req.OwnerType {
		return errors.New("invalid conversion response")
	}
	if len(result.Events) != 1 || result.Events[0] != "pull_request" || (len(result.Permissions) != len(permissions()) && len(result.Permissions) != len(permissions())+1) {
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
		return result, errors.New("GitHub conversion request could not be prepared")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil || resp == nil {
		return result, errors.New("GitHub conversion unavailable")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10+1))
	if readErr != nil || len(raw) > 256<<10 || resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &result) != nil {
		return Result{}, fmt.Errorf("GitHub conversion rejected (HTTP %d)", resp.StatusCode)
	}
	return result, nil
}

func ErrorCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return "unavailable"
}
