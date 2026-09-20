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
	out, err := c.runner()(ctx, "gh", args, RunOpts{Env: Env(), Stdin: stdin})
	if err != nil {
		return out, err
	}
	return out, nil
}

func apiArgs(extra ...string) []string {
	args := []string{"api", "-H", acceptHeader, "-H", apiVersion}
	return append(args, extra...)
}

// Get fetches one GitHub REST resource.
func (c Client) Get(ctx context.Context, path string) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	out, err := c.read(ctx, "GET", path, apiArgs("--include", path))
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		body, _ := responseBody(out)
		return status, body, err
	}
	body, _ := responseBody(out)
	return 200, body, nil
}

// Slurp paginates a GitHub collection into one JSON document.
func (c Client) Slurp(ctx context.Context, path string) (int, []byte, error) {
	return c.slurp(ctx, path, nil)
}

// SlurpPages paginates a collection at 100 items per page.
func (c Client) SlurpPages(ctx context.Context, path string) (int, []byte, error) {
	return c.slurp(ctx, path, []string{"--method", "GET", "-F", "per_page=100"})
}

func (c Client) slurp(ctx context.Context, path string, options []string) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	args := append([]string{}, options...)
	args = append(args, "--include", "--paginate", "--slurp", path)
	out, err := c.read(ctx, "GET/paginate", path, apiArgs(args...))
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		body, _ := responseBody(out)
		return status, body, err
	}
	out, _ = responseBody(out)
	var pages []json.RawMessage
	if json.Unmarshal(bytes.TrimSpace(out), &pages) != nil {
		return 200, nil, InvalidResponse("GET/paginate", path, out, "GitHub collection was not a complete JSON document")
	}
	return 200, out, nil
}

// Post sends JSON on stdin to a GitHub REST path.
func (c Client) Post(ctx context.Context, path string, payload []byte) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	if len(payload) == 0 {
		return 0, nil, fmt.Errorf("GitHub request for %s failed", path)
	}
	out, err := c.invoke(ctx, apiArgs("--include", "--method", "POST", "--input", "-", path), payload)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		body, _ := responseBody(out)
		return status, body, requestFailure("POST", path, err, out)
	}
	body, _ := responseBody(out)
	return 201, body, nil
}

// Delete removes a GitHub REST resource.
func (c Client) Delete(ctx context.Context, path string) (int, []byte, error) {
	path, err := SafeAPIPath(path)
	if err != nil {
		return 0, nil, err
	}
	out, err := c.invoke(ctx, apiArgs("--include", "--method", "DELETE", path), nil)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		body, _ := responseBody(out)
		return status, body, requestFailure("DELETE", path, err, out)
	}
	body, _ := responseBody(out)
	return 204, body, nil
}

// GraphQL sends a JSON GraphQL document on stdin. HTTP 200 envelopes that
// contain errors are failures; transport success is not treated as data success.
func (c Client) GraphQL(ctx context.Context, payload []byte) (result []byte, retErr error) {
	var document struct {
		OperationName string `json:"operationName"`
	}
	_ = json.Unmarshal(payload, &document)
	operation := "POST/GraphQL"
	if name := clipToken(document.OperationName, 64); name != "" {
		operation += "/" + name
	}
	finish := requestTiming(ctx, operation, "graphql")
	var out []byte
	defer func() { finish(out, retErr) }()
	if len(payload) == 0 {
		return nil, fmt.Errorf("GitHub GraphQL request failed")
	}
	out, err := c.invoke(ctx, apiArgs("--include", "graphql", "--input", "-"), payload)
	body, _ := responseBody(out)
	if err != nil {
		failure := requestFailure(operation, "graphql", err, out).(*RequestError)
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && graphqlEnvelopeError(body) != nil {
			failure.Diagnostic = ParseGraphQLDiagnostic(body)
			failure.Diagnostic.Status = StatusFromError(err, out)
		}
		return body, failure
	}
	if gqlErr := graphqlEnvelopeError(body); gqlErr != nil {
		failure := requestFailure(operation, "graphql", gqlErr, out).(*RequestError)
		failure.Diagnostic = ParseGraphQLDiagnostic(body)
		failure.Diagnostic.Status = StatusFromError(gqlErr, out)
		return body, failure
	}
	if len(bytes.TrimSpace(body)) == 0 || !json.Valid(bytes.TrimSpace(body)) {
		return body, InvalidResponse(operation, "graphql", out, "GitHub GraphQL response was not valid JSON")
	}
	return body, nil
}

func graphqlEnvelopeError(body []byte) error {
	var env struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &env) != nil || len(env.Errors) == 0 {
		return nil
	}
	return fmt.Errorf("%s", ParseGraphQLDiagnostic(body).Error())
}

// ViewerLogin returns the authenticated GitHub actor login. GraphQL's viewer
// supports both user credentials and GitHub App installation tokens.
func (c Client) ViewerLogin(ctx context.Context) (string, error) {
	out, err := c.invoke(ctx, apiArgs("--include", "graphql", "-f", "query=query { viewer { login } }"), nil)
	body, _ := responseBody(out)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 401 || status == 403 {
			return "", fmt.Errorf("GitHub authentication is required: %w", requestFailure("POST/viewer", "graphql", err, out))
		}
		return "", requestFailure("POST/viewer", "graphql", err, out)
	}
	var result struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil || strings.TrimSpace(result.Data.Viewer.Login) == "" {
		return "", fmt.Errorf("GitHub authenticated actor identity is missing")
	}
	if !validLogin(result.Data.Viewer.Login) {
		return "", fmt.Errorf("GitHub authenticated actor identity is invalid")
	}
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

// StatusFromError extracts an HTTP status from a secret-safe command failure.
func StatusFromError(err error, out []byte) int {
	if _, headers := responseBody(out); headers != nil {
		if status, e := strconv.Atoi(headers.Get("X-Mar-HTTP-Status")); e == nil {
			return status
		}
	}
	var ce *CommandError
	blob := append([]byte{}, out...)
	if errors.As(err, &ce) {
		blob = append(blob, ce.Stderr...)
		blob = append(blob, ce.Stdout...)
	}
	return statusFromOutput(blob)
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

// Diagnostic is an allowlisted, bounded GitHub API error.
type Diagnostic struct {
	Status   int
	Message  string
	Resource string
	Field    string
	Code     string
}

func (d Diagnostic) Error() string {
	msg := d.Message
	if msg == "" {
		msg = "GitHub request failed"
	}
	if d.Resource != "" || d.Field != "" || d.Code != "" {
		return fmt.Sprintf("%s (%s %s %s)", msg, d.Resource, d.Field, d.Code)
	}
	if d.Status > 0 {
		return fmt.Sprintf("%s (HTTP %d)", msg, d.Status)
	}
	return msg
}

const maxDiagnosticRunes = 200

// ParseDiagnostic extracts allowlisted GitHub error fields. Arbitrary response
// text is never returned. Object and string error arrays are both accepted.
func ParseDiagnostic(status int, body []byte) Diagnostic {
	diag := Diagnostic{Status: status, Message: "GitHub request failed"}
	var parsed struct {
		Message string          `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return diag
	}
	if msg := safeDiagText(parsed.Message, maxDiagnosticRunes); msg != "" {
		diag.Message = msg
	}
	errors := bytes.TrimSpace(parsed.Errors)
	if len(errors) == 0 {
		return diag
	}
	var objects []struct {
		Resource string `json:"resource"`
		Field    string `json:"field"`
		Code     string `json:"code"`
	}
	if json.Unmarshal(errors, &objects) == nil && len(objects) > 0 {
		diag.Resource = clipToken(objects[0].Resource, 64)
		diag.Field = clipToken(objects[0].Field, 64)
		diag.Code = clipToken(objects[0].Code, 64)
		return diag
	}
	var msgs []string
	if json.Unmarshal(errors, &msgs) == nil && len(msgs) > 0 {
		if extra := safeDiagText(msgs[0], maxDiagnosticRunes); extra != "" {
			if diag.Message == "GitHub request failed" {
				diag.Message = extra
			} else if extra != diag.Message {
				diag.Message = clipRunes(diag.Message+": "+extra, maxDiagnosticRunes)
			}
		}
	}
	return diag
}

// ParseGraphQLDiagnostic extracts a bounded GraphQL error message and type.
func ParseGraphQLDiagnostic(body []byte) Diagnostic {
	diag := Diagnostic{Message: "GitHub GraphQL request failed"}
	var env struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &env) != nil || len(env.Errors) == 0 {
		return diag
	}
	var obj struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(env.Errors[0], &obj) == nil {
		if msg := safeDiagText(obj.Message, maxDiagnosticRunes); msg != "" {
			diag.Message = msg
		}
		diag.Code = clipToken(obj.Type, 64)
		return diag
	}
	var msg string
	if json.Unmarshal(env.Errors[0], &msg) == nil {
		if clipped := safeDiagText(msg, maxDiagnosticRunes); clipped != "" {
			diag.Message = clipped
		}
	}
	return diag
}

func safeDiagText(value string, limit int) string {
	if !utf8.ValidString(value) || reviewer.ContainsCredential([]byte(value)) {
		return ""
	}
	return clipRunes(value, limit)
}

func clipRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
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
