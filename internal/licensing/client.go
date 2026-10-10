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

const Origin = "https://multiagentreviewer.com"

var uuidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
var credentialPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{20,512}$`)
var codePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Error struct {
	Status                   int
	Code, Message, RequestID string
	RetryAfter               int
}

func (e *Error) Error() string { return e.Message }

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
		if id <= 0 || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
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
type Client struct {
	http   *http.Client
	origin string
}

func NewClient() *Client {
	return &Client{origin: Origin, http: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("licensing redirects are not allowed") }}}
}
func (c *Client) call(ctx context.Context, method, path, credential, operation string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		raw, e := json.Marshal(input)
		if e != nil {
			return 0, errors.New("licensing request could not be encoded")
		}
		body = bytes.NewReader(raw)
	}
	req, e := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if e != nil {
		return 0, errors.New("licensing request is invalid")
	}
	if credential != "" {
		if !credentialPattern.MatchString(credential) {
			return 0, errors.New("the saved licensing credential is invalid")
		}
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if operation != "" {
		if !uuidPattern.MatchString(operation) {
			return 0, errors.New("the saved trial operation is invalid")
		}
		req.Header.Set("Idempotency-Key", operation)
	}
	response, e := c.http.Do(req)
	if e != nil {
		return 0, errors.New("the MAR licensing service could not be reached; retry shortly")
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 65537))
	if e != nil || len(raw) > 65536 {
		return response.StatusCode, errors.New("the MAR licensing response is invalid")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var value struct {
			Code      string `json:"error"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal(raw, &value) != nil || value.Code == "" || value.Message == "" {
			return response.StatusCode, errors.New("the MAR licensing service returned an invalid error")
		}
		retry, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return response.StatusCode, &Error{Status: response.StatusCode, Code: value.Code, Message: value.Message, RequestID: value.RequestID, RetryAfter: retry}
	}
	if !strings.Contains(strings.ToLower(response.Header.Get("Cache-Control")), "no-store") {
		return response.StatusCode, errors.New("the MAR licensing response is missing its cache policy")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(output) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return response.StatusCode, errors.New("the MAR licensing response is invalid")
	}
	return response.StatusCode, nil
}
func (c *Client) Start(ctx context.Context, id, label string) (Attempt, error) {
	units := 0
	for _, char := range label {
		units++
		if char > 0xffff {
			units++
		}
	}
	if !uuidPattern.MatchString(id) || !utf8.ValidString(label) || units > 80 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return Attempt{}, errors.New("the installation identity or label is invalid")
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
		return Attempt{}, errors.New("the MAR connection attempt is invalid")
	}
	return attempt, nil
}
func (c *Client) Claim(ctx context.Context, attempt Attempt) (Claim, error) {
	if !uuidPattern.MatchString(attempt.ID) {
		return Claim{}, errors.New("the saved connection attempt is invalid")
	}
	var value Claim
	status, e := c.call(ctx, "POST", "/api/installation-links/"+attempt.ID+"/claim", attempt.Secret, "", nil, &value)
	if e != nil {
		return Claim{}, e
	}
	if (status == 202 && value.Status == "pending" && value.Key == "") || (status == 200 && value.Status == "approved" && credentialPattern.MatchString(value.Key)) {
		return value, nil
	}
	return Claim{}, errors.New("the MAR key claim response is invalid")
}
func (c *Client) License(ctx context.Context, key string) (License, error) {
	var value License
	status, e := c.call(ctx, "GET", "/api/license", key, "", nil, &value)
	if e != nil {
		return License{}, e
	}
	if status != 200 || !value.Valid() {
		return License{}, errors.New("the MAR license response is invalid")
	}
	return value, nil
}
func (c *Client) StartTrial(ctx context.Context, key, operation string, started time.Time) (License, error) {
	if started.IsZero() || started.After(time.Now()) {
		return License{}, errors.New("the original commercial review start is invalid")
	}
	var value License
	status, e := c.call(ctx, "POST", "/api/license/trial-start", key, operation, struct {
		Started string `json:"started_at"`
	}{started.UTC().Format(time.RFC3339)}, &value)
	if e != nil {
		return License{}, e
	}
	if status != 200 || !value.Valid() {
		return License{}, errors.New("the MAR trial response is invalid")
	}
	return value, nil
}
