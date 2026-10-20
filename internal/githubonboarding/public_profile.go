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

	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

var progressHost = regexp.MustCompile(`^[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.on\.aws$`)

// Interface 3 is identified by its immutable control record. Older interfaces
// have no such record and explicitly retain their original profile transport.
func (h BrowserSetup) organization(ctx context.Context, login, release string) (management.User, string, error) {
	var c struct {
		Installation string `json:"installation"`
		Release      string `json:"release"`
		ProgressURL  string `json:"progress_url"`
	}
	err := ReadSetup(ctx, h.Parameters, "control", &c)
	if errors.Is(err, management.ErrMissing) {
		return legacyOrganization(ctx, h.GitHub, login)
	}
	if err != nil {
		return management.User{}, "", err
	}
	if c.Installation == "" || c.Release != release {
		return management.User{}, "", errors.New("Public profile controls do not match the approved release; inspect AWS setup records")
	}
	var recovery string
	if u, err := url.Parse(c.ProgressURL); err == nil && u.Scheme == "https" && progressHost.MatchString(u.Host) && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/") {
		recovery = u.String()
	}
	if !management.ValidUsername(login) {
		return management.User{}, "", &management.GitHubError{Reason: "username_invalid", Message: "Check the organization name: enter one public GitHub organization name, not an email or URL"}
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
	if errors.Is(err, management.ErrMissing) || (err == nil && !unknownDeadline && grant.Expires <= h.now().Unix()) {
		return management.User{}, recovery, errors.New("Temporary public-profile access expired. Open installation progress and Renew download access, then return to this setup page")
	}
	if err != nil {
		return management.User{}, recovery, err
	}
	if grant.Installation != c.Installation || grant.Release != release || !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(grant.Token) {
		return management.User{}, recovery, errors.New("Temporary public-profile access does not match this installation; renew it through installation progress")
	}
	raw, _ := json.Marshal(map[string]string{"installation_id": c.Installation, "release_id": release, "organization_login": login})
	req, err := http.NewRequestWithContext(ctx, "POST", "https://multiagentreviewer.com/api/installation-downloads/profile", bytes.NewReader(raw))
	if err != nil {
		return management.User{}, recovery, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return management.User{}, recovery, errors.New("MAR public-profile lookup is temporarily unavailable. Retry shortly; AWS setup is retained")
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
	if readErr != nil || len(body) > 16384 || json.Unmarshal(body, &profile) != nil {
		if readErr != nil || response.StatusCode >= 500 {
			slog.WarnContext(ctx, "browser_setup_public_profile_unavailable", "status", response.StatusCode)
			return management.User{}, recovery, errors.New("MAR public-profile lookup is temporarily unavailable. Retry shortly; AWS setup is retained")
		}
		return management.User{}, recovery, errors.New("MAR returned an invalid public profile; contact MAR support")
	}
	if response.StatusCode != http.StatusOK {
		fields := []any{"status", response.StatusCode}
		if regexp.MustCompile(`^[a-z_]{1,64}$`).MatchString(profile.Error) {
			fields = append(fields, "reason", profile.Error)
		}
		if regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`).MatchString(profile.RequestID) {
			fields = append(fields, "request_id", profile.RequestID)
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
			return management.User{}, "", &management.GitHubError{Reason: profile.Error, Message: "Check and correct the organization name. Choose an existing public GitHub organization, rather than a personal or bot account"}
		}
		if delay, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && delay > 0 && delay <= 86400 {
			message += ". Retry no earlier than " + h.now().Add(time.Duration(delay)*time.Second).UTC().Format(time.RFC3339)
		}
		return management.User{}, recovery, errors.New(message)
	}
	if profile.ID <= 0 || profile.ID > 9007199254740991 || profile.Type != "Organization" || !management.ValidUsername(profile.Login) || !strings.EqualFold(profile.Login, login) || profile.Installation != c.Installation || profile.Release != release || profile.Expires <= h.now().Unix() || (!unknownDeadline && profile.Expires > grant.Expires) {
		return management.User{}, recovery, errors.New("MAR returned a public organization inconsistent with the requested name, type or installation; selection is blocked")
	}
	return management.User{ID: profile.ID, Login: profile.Login, Type: profile.Type}, "", nil
}
func legacyOrganization(ctx context.Context, github management.GitHub, login string) (management.User, string, error) {
	user, err := github.LookupAccount(ctx, login, "Organization")
	return user, "", err
}
