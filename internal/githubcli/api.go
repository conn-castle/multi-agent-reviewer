package githubcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	acceptHeader = "Accept: application/vnd.github+json"
	apiVersion   = "X-GitHub-Api-Version: 2022-11-28"
)

// Client is the credential-safe gh api boundary. Tokens stay in gh.
type Client struct {
	Run Runner
}

func (c Client) runner() Runner {
	if c.Run != nil {
		return c.Run
	}
	return Run
}

func (c Client) invoke(ctx context.Context, args []string, stdin []byte) ([]byte, error) {
	return c.invokeAfter(ctx, args, stdin, nil)
}

func (c Client) invokeAfter(ctx context.Context, args []string, stdin []byte, before func(context.Context) error) ([]byte, error) {
	out, err := c.runner()(ctx, "gh", args, RunOpts{Env: Env(), Stdin: stdin, Before: before})
	if err != nil {
		return out, err
	}
	return out, nil
}

func apiArgs(extra ...string) []string {
	args := []string{"api", "-H", acceptHeader, "-H", apiVersion}
	return append(args, extra...)
}

// Get fetches one GitHub REST resource. A successful read reports the status
// of the included response frame, or 200 when the runner returned a plain body.
func (c Client) Get(ctx context.Context, path string) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.read(ctx, "GET", path, apiArgs("--include", path))
	if err != nil {
		return failedStatus(resp, err), resp.body, err
	}
	return resp.statusOr(200), resp.body, nil
}

// SlurpPages paginates a collection at 100 items per page. A successful read
// reports the last page's included status, or 200 without an included frame.
func (c Client) SlurpPages(ctx context.Context, path string) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	args := []string{"--method", "GET", "-F", "per_page=100", "--include", "--paginate", "--slurp", path}
	resp, err := c.read(ctx, "GET/paginate", path, apiArgs(args...))
	if err != nil {
		return failedStatus(resp, err), resp.body, err
	}
	var pages []json.RawMessage
	if json.Unmarshal(bytes.TrimSpace(resp.body), &pages) != nil {
		return resp.statusOr(200), nil, invalidResponse(ctx, "GET/paginate", path, resp, "GitHub collection was not a complete JSON document")
	}
	return resp.statusOr(200), resp.body, nil
}

// failedStatus is the HTTP status of a failed request, or 1 when none is known.
func failedStatus(resp response, err error) int {
	var status int
	var request *RequestError
	if errors.As(err, &request) {
		status = request.Diagnostic.Status
	} else {
		status = resp.failureStatus(err)
	}
	if status == 0 {
		return 1
	}
	return status
}

// Response is one GitHub REST POST response: the included status (or 201),
// the body without headers, and the parsed frame so a caller that rejects the
// body can still report the request identity.
type Response struct {
	Status int
	Body   []byte

	path  string
	frame response
}

// Invalid reports that GitHub accepted the request but its body failed the
// caller's validation. reason must be a trusted MAR message, never decoder or
// API text. The error keeps the request ID, HTTP status and response digest;
// the github_invalid_response record is logged with ctx for correlation.
func (r Response) Invalid(ctx context.Context, reason string) error {
	return invalidResponse(ctx, "POST", r.path, r.frame, reason)
}

// Post sends JSON on stdin to a GitHub REST path. Writes are never replayed:
// a lost response must be reconciled by the caller. before, when set, runs
// immediately before the gh process is started (RunOpts.Before), after the
// executable is resolved and the command built; if it fails, nothing is sent
// and its error is returned unchanged.
func (c Client) Post(ctx context.Context, path string, payload []byte, before func(context.Context) error) (Response, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return Response{}, err
	}
	if len(payload) == 0 {
		return Response{}, fmt.Errorf("GitHub request for %s failed", path)
	}
	finish := requestTiming(ctx, "POST", path)
	var refused error
	check := before
	if before != nil {
		check = func(ctx context.Context) error {
			refused = before(ctx)
			return refused
		}
	}
	out, err := c.invokeAfter(ctx, apiArgs("--include", "--method", "POST", "--input", "-", path), payload, check)
	if refused != nil {
		finish(response{}, refused)
		return Response{}, refused
	}
	resp := parseResponse(out)
	result := Response{Status: resp.statusOr(201), Body: resp.body, path: path, frame: resp}
	if err != nil {
		failure := requestFailure("POST", path, err, resp)
		finish(resp, failure)
		result.Status = failedStatus(resp, failure)
		return result, failure
	}
	finish(resp, nil)
	return result, nil
}

// ViewerLogin returns the authenticated GitHub actor login. GraphQL's viewer
// supports both user credentials and GitHub App installation tokens.
func (c Client) ViewerLogin(ctx context.Context) (string, error) {
	const operation, endpoint = "POST/viewer", "graphql"
	finish := requestTiming(ctx, operation, endpoint)
	out, err := c.invoke(ctx, apiArgs("--include", "graphql", "-f", "query=query { viewer { login } }"), nil)
	resp := parseResponse(out)
	if err != nil {
		failure := requestFailure(operation, endpoint, err, resp)
		finish(resp, failure)
		if status := failure.Diagnostic.Status; status == 401 || status == 403 {
			return "", fmt.Errorf("GitHub authentication is required: %w", failure)
		}
		return "", failure
	}
	var result struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.body, &result); err != nil || strings.TrimSpace(result.Data.Viewer.Login) == "" {
		err = invalidResponse(ctx, operation, endpoint, resp, "GitHub authenticated actor identity is missing")
		finish(resp, err)
		return "", err
	}
	if !validLogin(result.Data.Viewer.Login) {
		err = invalidResponse(ctx, operation, endpoint, resp, "GitHub authenticated actor identity is invalid")
		finish(resp, err)
		return "", err
	}
	finish(resp, nil)
	return result.Data.Viewer.Login, nil
}

func validLogin(login string) bool {
	if login == "" || len(login) > 100 || strings.ContainsAny(login, " \t\r\n") {
		return false
	}
	return utf8.ValidString(login)
}

// SafeAPIPath accepts a GitHub REST path without credentials or traversal.
func SafeAPIPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" || strings.Contains(path, "://") || strings.ContainsAny(path, " \t\r\n") {
		return "", fmt.Errorf("GitHub API path is invalid")
	}
	base := path
	if strings.Contains(path, "?") {
		base, _, _ = strings.Cut(path, "?")
	}
	if base == "" || strings.HasPrefix(base, "/") {
		return "", fmt.Errorf("GitHub API path is invalid")
	}
	for _, segment := range strings.Split(base, "/") {
		if segment == "." || segment == ".." {
			return "", fmt.Errorf("GitHub API path is invalid")
		}
	}
	return path, nil
}

func statusFromOutput(out []byte) int {
	text := string(out)
	if strings.HasPrefix(text, "HTTP/") {
		fields := strings.Fields(strings.SplitN(text, "\n", 2)[0])
		if len(fields) >= 2 {
			if status, err := strconv.Atoi(fields[1]); err == nil && status >= 100 && status <= 599 {
				return status
			}
		}
	}
	for _, prefix := range []string{"(HTTP ", "HTTP "} {
		if i := strings.Index(text, prefix); i >= 0 {
			j := i + len(prefix)
			k := j
			for k < len(text) && text[k] >= '0' && text[k] <= '9' {
				k++
			}
			if n, err := strconv.Atoi(text[j:k]); err == nil {
				return n
			}
		}
	}
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, `"not found"`) || strings.Contains(lower, "not found"):
		return 404
	case strings.Contains(lower, "bad credentials") || strings.Contains(lower, "requires authentication"):
		return 401
	case strings.Contains(lower, "resource not accessible") || strings.Contains(lower, "forbidden"):
		return 403
	}
	return 0
}

// FlattenSlurp flattens gh --paginate --slurp output into item documents.
func FlattenSlurp(body []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("GitHub collection was not a complete JSON document")
	}
	var pages []json.RawMessage
	if err := json.Unmarshal(trimmed, &pages); err != nil {
		return nil, fmt.Errorf("GitHub collection was not a complete JSON document")
	}
	var items []json.RawMessage
	for _, page := range pages {
		page = bytes.TrimSpace(page)
		if len(page) == 0 {
			continue
		}
		if page[0] == '[' {
			var inner []json.RawMessage
			if err := json.Unmarshal(page, &inner); err != nil {
				return nil, fmt.Errorf("GitHub collection was not a complete JSON document")
			}
			items = append(items, inner...)
			continue
		}
		items = append(items, page)
	}
	return items, nil
}

// Diagnostic is an allowlisted, bounded GitHub API error. Message is always
// MAR-authored: GitHub's own message text is never retained. A recognized
// actionable GitHub message is kept only as the stable Reason slug.
type Diagnostic struct {
	Status   int
	Message  string
	Reason   string
	Resource string
	Field    string
	Code     string
}

func (d Diagnostic) Error() string { return d.render(func(value string) string { return value }) }

// render formats the diagnosis, passing the resource, field and code GitHub
// sent through screen.
func (d Diagnostic) render(screen func(string) string) string {
	msg := d.Message
	if msg == "" {
		msg = "GitHub request failed"
	}
	resource, field, code := screen(d.Resource), screen(d.Field), screen(d.Code)
	var details []string
	if resource != "" || field != "" || code != "" {
		details = append(details, fmt.Sprintf("%s %s %s", resource, field, code))
	} else if d.Status > 0 {
		details = append(details, fmt.Sprintf("HTTP %d", d.Status))
	}
	if d.Reason != "" {
		details = append(details, "github_reason="+d.Reason)
	}
	if len(details) == 0 {
		return msg
	}
	return msg + " (" + strings.Join(details, "; ") + ")"
}

// githubReasons maps the few actionable GitHub error messages to a stable
// slug and a MAR-authored message, most specific first. Matching is on
// lower-cased substrings of the message and string errors; nothing else from
// the response survives.
var githubReasons = []struct {
	match   []string
	reason  string
	message string
}{
	{[]string{"line could not be resolved", "must be part of the diff"}, "review_line_unresolved", "GitHub could not resolve a review comment line in the pull request diff"},
	{[]string{"secondary rate limit"}, "secondary_rate_limited", "GitHub secondary rate limit exceeded"},
	{[]string{"rate limit exceeded"}, "rate_limited", "GitHub API rate limit exceeded"},
	{[]string{"resource not accessible by integration"}, "integration_permission_missing", "GitHub App installation lacks permission for this resource"},
	{[]string{"resource not accessible"}, "resource_not_accessible", "GitHub credential lacks permission for this resource"},
	{[]string{"bad credentials"}, "bad_credentials", "GitHub rejected the credentials"},
	{[]string{"requires authentication"}, "authentication_required", "GitHub requires authentication"},
	{[]string{"not found"}, "not_found", "GitHub resource was not found"},
	{[]string{"validation failed"}, "validation_failed", "GitHub rejected the request as invalid"},
}

// ParseDiagnostic extracts allowlisted GitHub error fields. GitHub's message
// text is never returned: a recognized message becomes Reason with a
// MAR-authored Message, and object errors keep only their bounded
// resource/field/code tokens.
func ParseDiagnostic(status int, body []byte) Diagnostic {
	diag := Diagnostic{Status: status, Message: "GitHub request failed"}
	var parsed struct {
		Message string          `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return diag
	}
	texts := []string{parsed.Message}
	errs := bytes.TrimSpace(parsed.Errors)
	var objects []struct {
		Resource string `json:"resource"`
		Field    string `json:"field"`
		Code     string `json:"code"`
		Message  string `json:"message"`
	}
	var msgs []string
	if len(errs) > 0 && json.Unmarshal(errs, &objects) == nil && len(objects) > 0 {
		diag.Resource = clipToken(objects[0].Resource, 64)
		diag.Field = clipToken(objects[0].Field, 64)
		diag.Code = clipToken(objects[0].Code, 64)
		texts = append(texts, objects[0].Message)
	} else if len(errs) > 0 && json.Unmarshal(errs, &msgs) == nil {
		texts = append(texts, msgs...)
	}
	diag.Reason, diag.Message = githubReason(texts, diag.Message)
	return diag
}

func githubReason(texts []string, fallback string) (string, string) {
	lower := make([]string, 0, len(texts))
	for _, text := range texts {
		if utf8.ValidString(text) {
			lower = append(lower, strings.ToLower(text))
		}
	}
	for _, known := range githubReasons {
		for _, text := range lower {
			for _, match := range known.match {
				if strings.Contains(text, match) {
					return known.reason, known.message
				}
			}
		}
	}
	return "", fallback
}

func clipToken(value string, limit int) string {
	if reviewer.ContainsCredential([]byte(value)) {
		return ""
	}
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit || strings.ContainsAny(value, " \t\r\n") {
		return ""
	}
	if !utf8.ValidString(value) {
		return ""
	}
	return value
}
