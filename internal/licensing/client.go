// Package licensing keeps installation credentials in trusted customer control
// code. Review containers and agent inputs never receive these records.
package licensing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	Origin                = "https://multiagentreviewer.com"
	maxSafeGitHubID int64 = 9007199254740991
	DependabotID    int64 = 49699333
	DependabotLogin       = "dependabot[bot]"
	DependabotType        = "Bot"
)

// IsGenuineDependabot reports whether a PR author matches GitHub's canonical
// Dependabot bot user (numeric ID 49699333, type Bot, login dependabot[bot]).
func IsGenuineDependabot(authorID int64, authorType, authorLogin string) bool {
	return authorID == DependabotID && authorType == DependabotType && strings.EqualFold(authorLogin, DependabotLogin)
}

var uuidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
var credentialPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{20,512}$`)
var dashboardURLPattern = regexp.MustCompile(`^https://[a-z0-9]+\.lambda-url\.[a-z]+-[a-z]+-[0-9]+\.on\.aws/$`)
var githubLoginPattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)
var codePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Error struct {
	Status                   int
	Code, Message, RequestID string
	RetryAfter               int
}

func (e *Error) Error() string { return e.Message }

func (e *Error) IsPermanentRevocation() bool {
	if e == nil {
		return false
	}
	return (e.Status == 401 && (e.Code == "invalid_installation_key" || e.Code == "invalid_credentials")) ||
		(e.Status == 403 && (e.Code == "installation_disconnected" || e.Code == "installation_scope_required"))
}

func (e *Error) IsUseRequired() bool {
	return e != nil && e.Status == 409 && e.Code == "use_required"
}

func (e *Error) IsCommercialUseRequired() bool {
	return e != nil && e.Status == 409 && e.Code == "commercial_use_required"
}

func (e *Error) IsTransient() bool {
	return e != nil && (e.Status == 429 || e.Status >= 500)
}

func IsPermanentRevocation(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.IsPermanentRevocation()
}

func IsUseRequired(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.IsUseRequired()
}

func IsCommercialUseRequired(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.IsCommercialUseRequired()
}

func IsIdempotencyConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == 409 && e.Code == "idempotency_conflict"
}

func IsTransient(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.IsTransient()
	}
	var ce *ClientError
	if errors.As(err, &ce) {
		switch ce.Category {
		case "transport", "response_read", "invalid_error_response", "cache_policy", "response_json", "response_schema", "invalid_response":
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// explanations are MAR's own fixed explanations of every error code the MAR
// account service returns on the routes this client calls, so logs never need
// the service's message.
var explanations = map[string]string{
	"invalid_request":              "the MAR account service rejected the request as incomplete or unsupported",
	"content_type":                 "the MAR account service requires a JSON request",
	"request_too_large":            "the MAR account service rejected the request as too large",
	"request_timeout":              "the request body took too long to reach the MAR account service",
	"method_not_allowed":           "the MAR account service operation uses a different HTTP method",
	"not_found":                    "the MAR account service operation does not exist",
	"licensing_unavailable":        "the MAR account service is temporarily unavailable",
	"invalid_credentials":          "the installation's account credential is malformed; reconnect the installation",
	"invalid_installation_key":     "the MAR account service did not accept this installation's key",
	"installation_disconnected":    "the MAR account service reports that this installation is disconnected",
	"installation_scope_required":  "the MAR account connection lacks the installation scope; the owner must reconnect MAR",
	"installation_region_mismatch": "the dashboard address does not match this installation's AWS region",
	"use_required":                 "the installation's use has not been chosen in the MAR account",
	"commercial_use_required":      "the installation must be declared commercial before a trial starts",
	"idempotency_conflict":         "the trial operation was already used with a different start time",
	"connection_changed":           "the account connection changed during the request",
	"connection_busy":              "the account connection is being updated",
	"request_limit":                "the MAR account service rate limit was reached",
	"claim_limit":                  "the account connection is waiting for its next status check",
	"invalid_claim":                "the private account connection claim was not accepted",
	"link_not_found":               "the account connection attempt does not exist",
	"link_expired":                 "the account connection link expired",
	"link_denied":                  "the account connection was denied",
	"key_delivery_interrupted":     "the installation key delivery was interrupted",
	"setup_removed":                "the setup was removed from the MAR account",
	"different_account":            "the installation belongs to a different MAR account",
	"connection_pending":           "another account connection attempt is still pending",
	"connection_request":           "the MAR account service rejected the installation connection request",
	"connection_credentials":       "the MAR account service requires private setup authorization",
	"connection_binding":           "the setup authorization does not match this installation, release or account",
	"connection_aws_identity":      "the MAR account service could not verify this setup in the selected AWS account",
	"connection_aws_unavailable":   "the MAR account service could not verify this installation's AWS account",
}

// Explanation is MAR's fixed explanation of an account service error code,
// with one fixed sentence for any code MAR does not recognize; the code itself
// is never part of it. Logs use it instead of the service's own Message.
func Explanation(code string) string {
	if explanation, ok := explanations[code]; ok {
		return explanation
	}
	return "the MAR account service returned an error MAR does not recognize"
}

// ClientError retains safe diagnostics without exposing response bodies,
// headers, credentials, or a transport's raw error text.
type ClientError struct {
	Operation, Category string
	Status              int
	message             string
	cause               error
}

func (e *ClientError) Error() string    { return e.message }
func (e *ClientError) Unwrap() error    { return e.cause }
func (e *ClientError) AuthoredFailure() {}

func clientFailure(operation, category string, status int, message string, cause error) error {
	return &ClientError{Operation: operation, Category: category, Status: status, message: message, cause: cause}
}

type License struct {
	AccountID      string  `json:"account_id"`
	Use            string  `json:"use"`
	Status         string  `json:"status"`
	TrialStartedAt string  `json:"trial_started_at,omitempty"`
	TrialEndsAt    string  `json:"trial_ends_at,omitempty"`
	PaidThrough    string  `json:"paid_through,omitempty"`
	RecoveryEndsAt string  `json:"recovery_ends_at,omitempty"`
	GitHubIDs      []int64 `json:"licensed_github_ids,omitempty"`
}

func (l License) Valid() bool {
	if !uuidPattern.MatchString(l.AccountID) || (l.Use != "commercial" && l.Use != "noncommercial") {
		return false
	}
	timestamp := func(s string) bool { _, e := time.Parse(time.RFC3339Nano, s); return e == nil && len(s) > 0 }
	if l.Use == "noncommercial" {
		return l.Status == "noncommercial" && l.TrialStartedAt == "" && l.TrialEndsAt == "" && l.PaidThrough == "" && l.RecoveryEndsAt == "" && len(l.GitHubIDs) == 0
	}
	switch l.Status {
	case "trial_not_started":
		return l.TrialStartedAt == "" && l.TrialEndsAt == "" && l.PaidThrough == "" && l.RecoveryEndsAt == "" && len(l.GitHubIDs) == 0
	case "trial_active", "trial_expired":
		start, e1 := time.Parse(time.RFC3339Nano, l.TrialStartedAt)
		end, e2 := time.Parse(time.RFC3339Nano, l.TrialEndsAt)
		return e1 == nil && e2 == nil && end.Equal(start.Add(14*24*time.Hour)) && l.PaidThrough == "" && l.RecoveryEndsAt == "" && len(l.GitHubIDs) == 0
	case "paid", "subscription_expired":
		if !timestamp(l.PaidThrough) || l.TrialStartedAt != "" || l.TrialEndsAt != "" || l.RecoveryEndsAt != "" {
			return false
		}
	case "payment_recovery", "payment_paused":
		if !timestamp(l.RecoveryEndsAt) || l.TrialStartedAt != "" || l.TrialEndsAt != "" || l.PaidThrough != "" {
			return false
		}
	default:
		return false
	}
	if (l.Status == "subscription_expired" || l.Status == "payment_paused") && len(l.GitHubIDs) > 0 {
		return false
	}
	seen := map[int64]bool{}
	for _, id := range l.GitHubIDs {
		if id <= 0 || id > maxSafeGitHubID || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// EvaluationInput provides the locally verified PR author identity for license evaluation.
type EvaluationInput struct {
	AuthorID    int64
	AuthorType  string
	AuthorLogin string
}

// Evaluation is the deterministic commercial admission outcome for one License state.
type Evaluation struct {
	Allowed           bool
	NeedsTrialStart   bool
	PaymentWarning    bool
	GenuineDependabot bool
	Reason            string
}

// Evaluate applies the frozen Commercial v1 rules for all eight License statuses.
func (l License) Evaluate(in EvaluationInput) Evaluation {
	if !l.Valid() {
		return Evaluation{Reason: "license_invalid"}
	}
	dependabot := IsGenuineDependabot(in.AuthorID, in.AuthorType, in.AuthorLogin)
	switch l.Status {
	case "noncommercial", "trial_active":
		return Evaluation{Allowed: true, GenuineDependabot: dependabot, Reason: "allowed"}
	case "trial_not_started":
		return Evaluation{NeedsTrialStart: true, GenuineDependabot: dependabot, Reason: "trial_not_started"}
	case "paid":
		if dependabot || hasLicensedAuthor(l.GitHubIDs, in.AuthorID) {
			return Evaluation{Allowed: true, GenuineDependabot: dependabot, Reason: "allowed"}
		}
		return Evaluation{Reason: "author_not_licensed"}
	case "payment_recovery":
		if dependabot || hasLicensedAuthor(l.GitHubIDs, in.AuthorID) {
			return Evaluation{Allowed: true, PaymentWarning: true, GenuineDependabot: dependabot, Reason: "allowed"}
		}
		return Evaluation{PaymentWarning: true, Reason: "author_not_licensed"}
	case "trial_expired", "payment_paused", "subscription_expired":
		return Evaluation{GenuineDependabot: dependabot, Reason: l.Status}
	default:
		return Evaluation{Reason: "license_invalid"}
	}
}

func hasLicensedAuthor(ids []int64, authorID int64) bool {
	if authorID <= 0 || authorID > maxSafeGitHubID {
		return false
	}
	for _, id := range ids {
		if id == authorID {
			return true
		}
	}
	return false
}

type Attempt struct {
	ID      string `json:"link_id"`
	URL     string `json:"approval_url"`
	Expires string `json:"expires_at"`
	Poll    int    `json:"poll_interval_seconds"`
	Secret  string `json:"claim_secret"`
}
type Claim struct {
	Status string `json:"status"`
	Key    string `json:"installation_key,omitempty"`
}

// InstallationDetails contains display metadata only, never GitHub credentials or repositories.
type InstalledAccount struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}
type UpdateDetails struct {
	LifecycleURL     string `json:"lifecycle_url,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	AvailableVersion string `json:"available_version,omitempty"`
	VersionChecked   string `json:"version_checked,omitempty"`
}
type InstallationDetails struct {
	UpdateDetails
	Account      InstalledAccount `json:"github_account"`
	DashboardURL string           `json:"dashboard_url"`
}

func (c *Client) ReportInstallation(ctx context.Context, key string, details InstallationDetails) error {
	if (details.LifecycleURL != "" && !dashboardURLPattern.MatchString(details.LifecycleURL)) || len(details.InstalledVersion) > 128 || len(details.AvailableVersion) > 128 || len(details.VersionChecked) > 40 || len(details.DashboardURL) > 256 || !dashboardURLPattern.MatchString(details.DashboardURL) ||
		details.Account.ID <= 0 || details.Account.ID > 9007199254740991 || !githubLoginPattern.MatchString(details.Account.Login) || strings.Contains(details.Account.Login, "--") ||
		(details.Account.Type != "User" && details.Account.Type != "Organization") {
		return clientFailure("installation_details", "invalid_request", 0, "Verified installed-account details and a public dashboard origin are required. Reload the workspace to retry.", nil)
	}
	var result struct {
		Accepted bool `json:"accepted"`
	}
	status, err := c.call(ctx, "POST", "/api/license/installation", key, "", details, &result)
	if err != nil {
		return err
	}
	if status != 200 || !result.Accepted {
		return clientFailure("installation_details", "response_schema", status, "MAR did not accept the installation details. Reload the workspace to retry.", nil)
	}
	return nil
}

type Client struct {
	http   *http.Client
	origin string
}

func NewClient() *Client {
	return &Client{origin: Origin, http: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("licensing redirects are not allowed") }}}
}
func (c *Client) call(ctx context.Context, method, path, credential, operation string, input, output any) (int, error) {
	action := "license"
	switch {
	case path == "/api/installation-downloads/connect":
		action = "setup_connect"
	case path == "/api/installation-links":
		action = "create_link"
	case strings.HasSuffix(path, "/claim"):
		action = "claim"
	case path == "/api/license/installation":
		action = "installation_details"
	case path == "/api/license/trial-start":
		action = "trial_start"
	}
	var body io.Reader
	if input != nil {
		raw, e := json.Marshal(input)
		if e != nil {
			return 0, clientFailure(action, "request_encode", 0, "licensing request could not be encoded", e)
		}
		body = bytes.NewReader(raw)
	}
	req, e := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if e != nil {
		return 0, clientFailure(action, "invalid_request", 0, "licensing request is invalid", e)
	}
	if credential != "" {
		if !credentialPattern.MatchString(credential) {
			return 0, clientFailure(action, "invalid_request", 0, "the saved licensing credential is invalid", nil)
		}
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if operation != "" {
		if !uuidPattern.MatchString(operation) {
			return 0, clientFailure(action, "invalid_request", 0, "the saved trial operation is invalid", nil)
		}
		req.Header.Set("Idempotency-Key", operation)
	}
	response, e := c.http.Do(req)
	if e != nil {
		return 0, clientFailure(action, "transport", 0, "the MAR licensing service could not be reached; retry shortly", e)
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 65537))
	if e != nil || len(raw) > 65536 {
		return response.StatusCode, clientFailure(action, "response_read", response.StatusCode, "the MAR licensing response is invalid", e)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var value struct {
			Code      string `json:"error"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal(raw, &value) != nil || value.Code == "" || value.Message == "" {
			return response.StatusCode, clientFailure(action, "invalid_error_response", response.StatusCode, "the MAR licensing service returned an invalid error", nil)
		}
		if !hasNoStore(response.Header.Values("Cache-Control")) {
			return response.StatusCode, clientFailure(action, "cache_policy", response.StatusCode, "the MAR licensing response is missing its cache policy", nil)
		}
		retry, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return response.StatusCode, &Error{Status: response.StatusCode, Code: value.Code, Message: value.Message, RequestID: value.RequestID, RetryAfter: retry}
	}
	if !hasNoStore(response.Header.Values("Cache-Control")) {
		return response.StatusCode, clientFailure(action, "cache_policy", response.StatusCode, "the MAR licensing response is missing its cache policy", nil)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if e := decoder.Decode(output); e != nil {
		return response.StatusCode, clientFailure(action, "response_json", response.StatusCode, "the MAR licensing response is invalid", e)
	}
	if e := decoder.Decode(&struct{}{}); e != io.EOF {
		return response.StatusCode, clientFailure(action, "response_json", response.StatusCode, "the MAR licensing response is invalid", e)
	}
	return response.StatusCode, nil
}

// ValidLabel matches the browser's UTF-16 maxlength and rejects invalid text.
func ValidLabel(label string) bool {
	if !utf8.ValidString(label) || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return false
	}
	units := 0
	for _, char := range label {
		units++
		if char > 0xffff {
			units++
		}
		if units > 80 {
			return false
		}
	}
	return true
}
func (c *Client) Start(ctx context.Context, id, label string) (Attempt, error) {
	if !uuidPattern.MatchString(id) || !ValidLabel(label) {
		return Attempt{}, clientFailure("create_link", "invalid_request", 0, "the installation identity or label is invalid", nil)
	}
	var attempt Attempt
	status, e := c.call(ctx, "POST", "/api/installation-links", "", "", struct {
		ID    string `json:"installation_id"`
		Label string `json:"label,omitempty"`
	}{id, label}, &attempt)
	if e != nil {
		return Attempt{}, e
	}
	u, err := url.Parse(attempt.URL)
	expiry, xerr := time.Parse(time.RFC3339Nano, attempt.Expires)
	expected, _ := url.Parse(c.origin)
	if status != 201 || !uuidPattern.MatchString(attempt.ID) || !credentialPattern.MatchString(attempt.Secret) || err != nil || u.Scheme != expected.Scheme || u.Host != expected.Host || u.User != nil || u.Path != "/connect" || u.Fragment != "" || len(u.Query()) != 1 || len(u.Query()["code"]) != 1 || !codePattern.MatchString(u.Query().Get("code")) || xerr != nil || !expiry.After(time.Now()) || expiry.After(time.Now().Add(16*time.Minute)) || attempt.Poll != 2 {
		return Attempt{}, clientFailure("create_link", "response_schema", status, "the MAR connection attempt is invalid", nil)
	}
	return attempt, nil
}
func (c *Client) Claim(ctx context.Context, attempt Attempt) (Claim, error) {
	if !uuidPattern.MatchString(attempt.ID) {
		return Claim{}, clientFailure("claim", "invalid_request", 0, "the saved connection attempt is invalid", nil)
	}
	var value Claim
	status, e := c.call(ctx, "POST", "/api/installation-links/"+attempt.ID+"/claim", attempt.Secret, "", nil, &value)
	if e != nil {
		return Claim{}, e
	}
	if (status == 202 && value.Status == "pending" && value.Key == "") || (status == 200 && value.Status == "approved" && credentialPattern.MatchString(value.Key)) {
		return value, nil
	}
	return Claim{}, clientFailure("claim", "response_schema", status, "the MAR key claim response is invalid", nil)
}
func (c *Client) License(ctx context.Context, key string) (License, error) {
	var value License
	status, e := c.call(ctx, "GET", "/api/license", key, "", nil, &value)
	if e != nil {
		return License{}, e
	}
	if status != 200 || !value.Valid() {
		return License{}, clientFailure("license", "response_schema", status, "the MAR license response is invalid", nil)
	}
	return value, nil
}
func hasNoStore(headers []string) bool {
	for _, value := range headers {
		for _, directive := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
				return true
			}
		}
	}
	return false
}

func (c *Client) StartTrial(ctx context.Context, key, operation string, started time.Time) (License, error) {
	if !uuidPattern.MatchString(operation) {
		return License{}, clientFailure("trial_start", "invalid_request", 0, "the saved trial operation is invalid", nil)
	}
	if started.IsZero() || started.After(time.Now().Add(5*time.Minute)) {
		return License{}, clientFailure("trial_start", "invalid_request", 0, "the original commercial review start is invalid", nil)
	}
	var value License
	status, e := c.call(ctx, "POST", "/api/license/trial-start", key, operation, struct {
		Started string `json:"started_at"`
	}{started.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)}, &value)
	if e != nil {
		return License{}, e
	}
	if status != 200 || !value.Valid() {
		return License{}, clientFailure("trial_start", "response_schema", status, "the MAR trial response is invalid", nil)
	}
	return value, nil
}

// ApproveSetup uses only the original installation's scoped setup capability.
// A status/download/renewal token cannot approve a licensing connection.
func (c *Client) ApproveSetup(ctx context.Context, proof, installation, release, link string, identity map[string]string) error {
	if !uuidPattern.MatchString(installation) || !uuidPattern.MatchString(link) || len(release) != 64 {
		return clientFailure("setup_connect", "invalid_request", 0, "The setup connection binding is invalid.", nil)
	}
	var result struct {
		Status string `json:"status"`
	}
	_, err := c.call(ctx, "POST", "/api/installation-downloads/connect", proof, "", struct {
		Installation string            `json:"installation_id"`
		Release      string            `json:"release_id"`
		Link         string            `json:"link_id"`
		Identity     map[string]string `json:"aws_identity"`
	}{installation, release, link, identity}, &result)
	if err != nil {
		return err
	}
	if result.Status != "approved" && result.Status != "ready" && result.Status != "issuing" {
		return clientFailure("setup_connect", "invalid_response", 0, "The setup connection was not approved.", nil)
	}
	return nil
}
