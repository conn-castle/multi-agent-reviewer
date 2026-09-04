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
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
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
	out, err := c.invoke(ctx, apiArgs(path), nil)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		return status, out, fmt.Errorf("GitHub request for %s failed", path)
	}
	return 200, out, nil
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
	args = append(args, "--paginate", "--slurp", path)
	out, err := c.invoke(ctx, apiArgs(args...), nil)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		return status, out, fmt.Errorf("GitHub collection for %s failed", path)
	}
	var pages []json.RawMessage
	if json.Unmarshal(bytes.TrimSpace(out), &pages) != nil {
		return 200, nil, fmt.Errorf("GitHub collection for %s was not a complete JSON document", path)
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
	out, err := c.invoke(ctx, apiArgs("--method", "POST", "--input", "-", path), payload)
	if err != nil {
		status := StatusFromError(err, out)
		if status == 0 {
			status = 1
		}
		return status, out, fmt.Errorf("GitHub request for %s failed", path)
	}
	return 201, out, nil
}

// ViewerLogin returns the authenticated GitHub actor login. GraphQL's viewer
// supports both user credentials and GitHub App installation tokens.
func (c Client) ViewerLogin(ctx context.Context) (string, error) {
	body, err := c.invoke(ctx, apiArgs("graphql", "-f", "query=query { viewer { login } }"), nil)
	if err != nil {
		status := StatusFromError(err, body)
		if status == 401 || status == 403 {
			return "", fmt.Errorf("GitHub authentication is required")
		}
		return "", fmt.Errorf("GitHub authenticated actor identity request failed")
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
	if base == "" || strings.Contains(base, "..") || strings.HasPrefix(base, "/") {
		return "", fmt.Errorf("GitHub API path is invalid")
	}
	return path, nil
}

// StatusFromError extracts an HTTP status from a secret-safe command failure.
func StatusFromError(err error, out []byte) int {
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
// text is never returned.
func ParseDiagnostic(status int, body []byte) Diagnostic {
	diag := Diagnostic{Status: status, Message: "GitHub request failed"}
	var parsed struct {
		Message string `json:"message"`
		Errors  []struct {
			Resource string `json:"resource"`
			Field    string `json:"field"`
			Code     string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return diag
	}
	if msg := clipRunes(parsed.Message, maxDiagnosticRunes); msg != "" && utf8.ValidString(msg) {
		diag.Message = msg
	}
	if len(parsed.Errors) > 0 {
		diag.Resource = clipToken(parsed.Errors[0].Resource, 64)
		diag.Field = clipToken(parsed.Errors[0].Field, 64)
		diag.Code = clipToken(parsed.Errors[0].Code, 64)
	}
	return diag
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
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit || strings.ContainsAny(value, " \t\r\n") {
		return ""
	}
	if !utf8.ValidString(value) {
		return ""
	}
	return value
}
