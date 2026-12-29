package githubonboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

var progressHost = regexp.MustCompile(`^[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.on\.aws$`)
var profileErrorCode = regexp.MustCompile(`^[a-z_]{1,64}$`)
var profileRequestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

// invalidOrganization explains an organization name the administrator must
// correct, unlike a lookup that could not be completed.
type invalidOrganization string

func (e invalidOrganization) Error() string { return string(e) }

func (h BrowserSetup) organization(ctx context.Context, login, release string) (managementconfig.User, string, error) {
	var c struct {
		Installation string `json:"installation"`
		Release      string `json:"release"`
		ProgressURL  string `json:"progress_url"`
	}
	err := ReadSetup(ctx, h.Parameters, "control", &c)
	if err != nil {
		return managementconfig.User{}, "", err
	}
	if c.Installation == "" || c.Release != release {
		return managementconfig.User{}, "", errors.New("Public profile controls do not match the approved release; inspect AWS setup records")
	}
	var recovery string
	if u, err := url.Parse(c.ProgressURL); err == nil && u.Scheme == "https" && progressHost.MatchString(u.Host) && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/") {
		recovery = u.String()
	}
	if !identifier.ValidGitHubLogin(login) {
		return managementconfig.User{}, "", invalidOrganization("Check the organization name: enter one public GitHub organization name, not an email or URL")
	}
	var grant struct {
		Token        string `json:"token"`
		Installation string `json:"installation_id"`
		Release      string `json:"release_id"`
		Expires      int64  `json:"expires_at"`
		Initial      bool   `json:"initial"`
	}
	err = ReadSetup(ctx, h.Parameters, "download-authorization", &grant)
	// A recreated setup's starter marker has no locally known deadline. MAR's
	// grant check decides it; a 401 below asks for renewal. Others must be live.
	unknownDeadline := err == nil && grant.Initial && grant.Expires == 0
	if errors.Is(err, managementconfig.ErrMissing) || (err == nil && !unknownDeadline && grant.Expires <= h.now().Unix()) {
		return managementconfig.User{}, recovery, errors.New("Temporary public-profile access expired. Open installation progress and Renew download access, then return to this setup page")
	}
	if err != nil {
		return managementconfig.User{}, recovery, err
	}
	if grant.Installation != c.Installation || grant.Release != release || !statePattern.MatchString(grant.Token) {
		return managementconfig.User{}, recovery, errors.New("Temporary public-profile access does not match this installation; renew it through installation progress")
	}
	raw, _ := json.Marshal(map[string]string{"installation_id": c.Installation, "release_id": release, "organization_login": login})
	req, err := http.NewRequestWithContext(ctx, "POST", "https://multiagentreviewer.com/api/installation-downloads/profile", bytes.NewReader(raw))
	if err != nil {
		return managementconfig.User{}, recovery, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return managementconfig.User{}, recovery, errors.New("MAR public-profile lookup is temporarily unavailable. Retry shortly; AWS setup is retained")
	}
	defer response.Body.Close()
	var profile struct {
		ID           int64  `json:"id"`
		Login        string `json:"login"`
		Type         string `json:"type"`
		Installation string `json:"installation_id"`
		Release      string `json:"release_id"`
		Expires      int64  `json:"expires_at"`
		Error        string `json:"error"`
		RequestID    string `json:"request_id"`
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 16385))
	var decodeErr error
	if readErr == nil && len(body) <= 16384 {
		decodeErr = json.Unmarshal(body, &profile)
	}
	if readErr != nil || len(body) > 16384 || decodeErr != nil {
		if readErr != nil || response.StatusCode >= 500 {
			reason, cause := "profile_response_invalid", decodeErr
			switch {
			case readErr != nil:
				reason, cause = "profile_body_read_failed", readErr
			case len(body) > 16384:
				reason = "profile_response_too_large"
			}
			slog.WarnContext(ctx, "browser_setup_public_profile_failed", "service_http_status", response.StatusCode, "reason", reason, logctx.CauseOf(cause).Attr())
			return managementconfig.User{}, recovery, errors.New("MAR public-profile lookup is temporarily unavailable. Retry shortly; AWS setup is retained")
		}
		return managementconfig.User{}, recovery, errors.New("MAR returned an invalid public profile; contact MAR support")
	}
	if response.StatusCode != http.StatusOK {
		fields := []any{"service_http_status", response.StatusCode}
		if profileErrorCode.MatchString(profile.Error) {
			fields = append(fields, "reason", profile.Error)
		}
		if profileRequestID.MatchString(profile.RequestID) {
			fields = append(fields, "service_request_id", profile.RequestID)
		}
		slog.WarnContext(ctx, "browser_setup_public_profile_failed", fields...)
		message := "MAR public-profile lookup failed. Retry after service recovery; AWS setup is retained"
		if response.StatusCode == 401 {
			message = "Temporary public-profile access expired. Open installation progress and Renew download access, then return to this setup page"
		}
		if profile.Error == "github_configuration" {
			message = "MAR public-profile authentication is unavailable. Contact MAR support, then retry; AWS setup is retained"
		}
		if profile.Error == "github_not_found" || profile.Error == "github_type" || profile.Error == "github_account" {
			return managementconfig.User{}, "", invalidOrganization("Check and correct the organization name. Choose an existing public GitHub organization, rather than a personal or bot account")
		}
		if delay, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && delay > 0 && delay <= 86400 {
			message += ". Retry no earlier than " + h.now().Add(time.Duration(delay)*time.Second).UTC().Format(time.RFC3339)
		}
		return managementconfig.User{}, recovery, errors.New(message)
	}
	if profile.ID <= 0 || profile.ID > 9007199254740991 || profile.Type != "Organization" || !identifier.ValidGitHubLogin(profile.Login) || !strings.EqualFold(profile.Login, login) || profile.Installation != c.Installation || profile.Release != release || profile.Expires <= h.now().Unix() || (!unknownDeadline && profile.Expires > grant.Expires) {
		return managementconfig.User{}, recovery, errors.New("MAR returned a public organization inconsistent with the requested name, type or installation; selection is blocked")
	}
	return managementconfig.User{ID: profile.ID, Login: profile.Login, Type: profile.Type}, "", nil
}
