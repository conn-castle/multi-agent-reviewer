package management

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)

func ValidUsername(name string) bool {
	return usernamePattern.MatchString(name) && !strings.Contains(name, "--")
}

func secret() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read terminates the process if entropy fails.
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type GitHub struct {
	HTTP             *http.Client
	APIURL, OAuthURL string
}

func NewGitHub() GitHub {
	return GitHub{HTTP: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, APIURL: "https://api.github.com", OAuthURL: "https://github.com"}
}

// GitHubError is a MAR-authored GitHub failure. Upstream failures (transport,
// 5xx, 403/429 rate limits, invalid responses) mean GitHub could not answer;
// the others mean GitHub rejected the input (unknown user, rejected OAuth
// code, non-user account). Reason is a stable log slug. Error() is only the
// MAR message and never contains GitHub response text.
type GitHubError struct {
	Upstream bool
	// RetryAfter is the minimum wait before retrying: GitHub's parsed timing,
	// or one minute for a rate limit without timing. Never the raw header.
	// RetryUnrepresentable means GitHub's valid timing exceeds Duration's range.
	RetryAfter time.Duration
	// OperatorAction marks a rejection the visitor sees as a client outcome
	// but only an operator can repair (GitHub rejecting this installation's
	// OAuth client configuration), so it is logged at ERROR.
	OperatorAction bool
	Reason         string
	Status         int    // GitHub HTTP status, when one was received
	RequestID      string // X-GitHub-Request-Id, when identifier-shaped
	OAuthError     string // GitHub's OAuth error code, when identifier-shaped
	Message        string
	Cause          error
}

func (e *GitHubError) Error() string    { return e.Message }
func (e *GitHubError) Unwrap() error    { return e.Cause }
func (e *GitHubError) AuthoredFailure() {}

// GitHubCall is implemented by another package's MAR-authored error that
// describes one failed GitHub API call (such as the GitHub App readiness
// check's). operation is empty when the failure was not a GitHub call; status
// is 0 when no response arrived. requestID is already sanitized.
type GitHubCall interface {
	GitHubCall() (operation string, status int, requestID string)
}

// ReadinessFailure is implemented by the GitHub readiness check's
// MAR-authored error, which management cannot import. ReadinessReason is the
// check's stable category, ReadinessLevel the log level its state warrants
// (INFO for setup in progress, WARN for a choice the GitHub owner must change,
// ERROR for a broken state that needs operator action), and ReadinessAction
// the step that unblocks it, written for the administrator reading the page.
type ReadinessFailure interface {
	ReadinessReason() string
	ReadinessLevel() slog.Level
	ReadinessAction() string
}

// githubCallOf returns the failed GitHub call described by err, if any.
func githubCallOf(err error) (operation string, status int, requestID string, ok bool) {
	var call GitHubCall
	if errors.As(err, &call) {
		operation, status, requestID = call.GitHubCall()
	}
	return operation, status, requestID, operation != ""
}

// oauthConfigurationErrors are GitHub's OAuth error codes that mean this
// installation's OAuth App configuration (client credentials, callback URL or
// App status) is broken, rather than one visitor's code or consent. Every
// sign-in fails until an operator repairs it.
var oauthConfigurationErrors = map[string]bool{
	"incorrect_client_credentials": true,
	"redirect_uri_mismatch":        true,
	"application_suspended":        true,
}

func upstream(reason, message string, cause error) *GitHubError {
	return &GitHubError{Upstream: true, Reason: reason, Message: message, Cause: cause}
}

// RetryUnrepresentable is GitHubError.RetryAfter for valid retry timing beyond
// time.Duration's range. time.Until saturates far HTTP dates and resets to it.
const RetryUnrepresentable = time.Duration(math.MaxInt64)

func rejectedBy(reason, message string) *GitHubError {
	return &GitHubError{Reason: reason, Message: message}
}

func (g GitHub) request(ctx context.Context, method, endpoint, token string, form url.Values, result any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return upstream("github_request_invalid", "GitHub request could not be prepared", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		// The transport cause (timeout, DNS, TLS) stays reachable for logs.
		return upstream("github_transport", "GitHub is unavailable; retry shortly", err)
	}
	defer resp.Body.Close()
	failed := func(e *GitHubError) *GitHubError {
		e.Status = resp.StatusCode
		retrySpecified := false
		// RFC 9110 permits only non-negative integer seconds or an HTTP date.
		if value := resp.Header.Get("Retry-After"); value != "" {
			if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
				e.RetryAfter = RetryUnrepresentable
				if err == nil && seconds <= uint64(RetryUnrepresentable/time.Second) {
					e.RetryAfter = time.Duration(seconds) * time.Second
				}
				retrySpecified = true
			} else if when, err := http.ParseTime(value); err == nil {
				e.RetryAfter = max(time.Until(when), 0)
				retrySpecified = true
			}
		}
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				retrySpecified = true
				if delay := time.Until(time.Unix(reset, 0)); delay > e.RetryAfter {
					e.RetryAfter = delay
				}
			}
		}
		// GitHub guidance is to wait at least a minute after a rate limit with
		// no retry timing. A bare 403 can also be a secondary rate limit.
		if !retrySpecified && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden) {
			e.RetryAfter = time.Minute
		}
		if id := resp.Header.Get("X-GitHub-Request-Id"); id != "" {
			e.RequestID = safeToken(id)
		}
		return e
	}
	if resp.StatusCode != http.StatusOK {
		message := fmt.Sprintf("GitHub request rejected (HTTP %d)", resp.StatusCode)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0":
			return failed(upstream("github_rate_limited", message, nil))
		case resp.StatusCode == http.StatusForbidden:
			// GitHub also reports secondary rate limits as a plain 403.
			return failed(upstream("github_forbidden", message, nil))
		case resp.StatusCode >= 500:
			return failed(upstream("github_unavailable", message, nil))
		case resp.StatusCode >= 400:
			return failed(rejectedBy("github_rejected", message))
		default:
			return failed(upstream("github_unexpected_status", message, nil))
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(raw) > 64*1024 || json.Unmarshal(raw, result) != nil {
		return failed(upstream("github_invalid_response", "GitHub returned an invalid response", err))
	}
	return nil
}

func (g GitHub) Lookup(ctx context.Context, name string) (User, error) {
	return g.LookupAccount(ctx, name, "User")
}

// LookupID resolves the current public username without trusting a mutable
// handle. The numeric account ID remains the authority after a rename.
func (g GitHub) LookupID(ctx context.Context, id int64) (User, error) {
	if id <= 0 {
		return User{}, rejectedBy("account_id_invalid", "a positive GitHub user ID is required")
	}
	var user User
	if err := g.request(ctx, "GET", fmt.Sprintf("%s/user/%d", g.APIURL, id), "", nil, &user); err != nil {
		return User{}, err
	}
	if user.ID != id || !user.valid() {
		return User{}, rejectedBy("account_not_user", "GitHub did not return the requested personal account")
	}
	return user, nil
}

// LookupAccount resolves only a public profile of the requested type. It does
// not prove organization membership or authority to create/install an App.
func (g GitHub) LookupAccount(ctx context.Context, name, kind string) (User, error) {
	var user User
	if !ValidUsername(name) {
		return user, rejectedBy("username_invalid", "enter a GitHub account name, not an email or URL")
	}
	if kind != "User" && kind != "Organization" {
		return user, rejectedBy("account_type_invalid", "choose a personal account or an organization")
	}
	if err := g.request(ctx, "GET", g.APIURL+"/users/"+name, "", nil, &user); err != nil {
		return user, err
	}
	if user.ID <= 0 || user.Type != kind || !ValidUsername(user.Login) || !strings.EqualFold(name, user.Login) {
		return User{}, rejectedBy("account_not_user", "GitHub account does not match the requested profile type")
	}
	return user, nil
}

func (u User) valid() bool { return u.ID > 0 && u.Type == "User" && ValidUsername(u.Login) }

func (g GitHub) Authorize(c Config, state, verifier string) string {
	v := url.Values{"client_id": {c.ClientID}, "redirect_uri": {c.Origin + "/auth/callback"}, "state": {state}, "code_challenge": {digest(verifier)}, "code_challenge_method": {"S256"}, "allow_signup": {"false"}}
	return g.OAuthURL + "/login/oauth/authorize?" + v.Encode()
}

func (g GitHub) Authenticate(ctx context.Context, c Config, code, verifier string) (User, error) {
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	logctx.Phase(ctx, "exchange_oauth_code")
	err := g.request(ctx, "POST", g.OAuthURL+"/login/oauth/access_token", "", url.Values{"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}, "redirect_uri": {c.Origin + "/auth/callback"}, "code": {code}, "code_verifier": {verifier}}, &token)
	if err != nil {
		return User{}, signInCallFailed(err)
	}
	if token.Error != "" {
		if oauthConfigurationErrors[token.Error] {
			// GitHub rejected this installation's OAuth client, not the code.
			e := rejectedBy("oauth_configuration_rejected", "GitHub sign-in is not configured correctly for this installation; ask your AWS operator to inspect the management logs")
			e.OperatorAction, e.OAuthError = true, safeToken(token.Error)
			return User{}, e
		}
		// GitHub rejected the code (for example bad_verification_code).
		e := rejectedBy("oauth_exchange_rejected", "GitHub authorization failed; start sign-in again")
		e.OAuthError = safeToken(token.Error)
		return User{}, e
	}
	if token.AccessToken == "" {
		return User{}, upstream("github_invalid_response", "GitHub authorization failed; start sign-in again", nil)
	}
	var user User
	if err = g.request(ctx, "GET", g.APIURL+"/user", token.AccessToken, nil, &user); err != nil {
		return User{}, signInCallFailed(err)
	}
	if !user.valid() {
		return User{}, rejectedBy("account_not_user", "GitHub did not identify a user account")
	}
	return user, nil // No user access or refresh token is retained.
}

// signInCallFailed reclassifies a GitHub HTTP rejection during sign-in. Only
// GitHub's OAuth error for the submitted code, or a non-user account, is the
// visitor's outcome; any other rejected sign-in call (for example /user
// answering 401 for a token GitHub just issued, or a 404 from the token
// endpoint) means sign-in itself is broken, so it is an upstream failure.
func signInCallFailed(err error) error {
	var g *GitHubError
	if errors.As(err, &g) && !g.Upstream {
		g.Upstream, g.Reason = true, "github_sign_in_rejected"
	}
	return err
}
