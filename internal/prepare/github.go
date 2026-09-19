package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

type githubCLI struct {
	run Runner
}

type resolvedPR struct {
	Owner        string
	Name         string
	RepositoryID int64
	CommitCount  int
	BaseRef      string
	BaseCommit   string
	HeadCommit   string
	MergeBase    string
	RepoJSON     json.RawMessage
	PullJSON     json.RawMessage
}

func ghEnv() []string {
	return githubcli.Env()
}

func (h githubCLI) client() githubcli.Client {
	return githubcli.Client{Run: h.run}
}

func (h githubCLI) get(ctx context.Context, path string) (int, []byte, error) {
	return h.client().Get(ctx, path)
}

func (h githubCLI) slurp(ctx context.Context, path string) (int, []byte, error) {
	return h.client().Slurp(ctx, path)
}

func (h githubCLI) graphql(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, fmt.Errorf("GitHub GraphQL request could not be encoded")
	}
	out, err := h.client().GraphQL(ctx, payload)
	if err != nil {
		slog.WarnContext(ctx, "github_graphql_failed", "diagnostic", err.Error())
		var failure *githubcli.RequestError
		if errors.As(err, &failure) && (failure.Diagnostic.Status == 403 || failure.Diagnostic.Code == "FORBIDDEN") {
			return nil, errUnavailable{reason: "GitHub returned 403 for a permission-sensitive resource"}
		}
		return nil, err
	}
	return decodeGraphQL(out)
}

func decodeGraphQL(out []byte) ([]byte, error) {
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		return nil, fmt.Errorf("GitHub GraphQL response was not valid JSON")
	}
	if len(envelope.Errors) > 0 {
		typ := strings.ToUpper(envelope.Errors[0].Type)
		if typ == "FORBIDDEN" || strings.Contains(strings.ToLower(envelope.Errors[0].Message), "resource not accessible") {
			return nil, errUnavailable{reason: "GitHub returned 403 for a permission-sensitive resource"}
		}
		return nil, fmt.Errorf("GitHub GraphQL request failed")
	}
	if len(bytes.TrimSpace(envelope.Data)) == 0 {
		return nil, fmt.Errorf("GitHub GraphQL request failed")
	}
	return envelope.Data, nil
}

type errUnavailable struct{ reason string }

func (e errUnavailable) Error() string { return e.reason }

func statusFromError(err error, out []byte) int {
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

func safeAPIPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "resource"
	}
	if strings.Contains(path, "?") {
		path, _, _ = strings.Cut(path, "?")
	}
	return path
}

func resolvePullRequest(ctx context.Context, hub githubCLI, owner, name string, number int) (resolvedPR, error) {
	status, repoBody, err := hub.get(ctx, fmt.Sprintf("repos/%s/%s", owner, name))
	if err != nil {
		if status == 404 {
			return resolvedPR{}, fmt.Errorf("GitHub repository %s/%s was not found: %w", owner, name, err)
		}
		if status == 401 || status == 403 {
			return resolvedPR{}, fmt.Errorf("GitHub authentication is required: %w", err)
		}
		return resolvedPR{}, err
	}
	status, pullBody, err := hub.get(ctx, fmt.Sprintf("repos/%s/%s/pulls/%d", owner, name, number))
	if err != nil {
		if status == 404 {
			return resolvedPR{}, fmt.Errorf("GitHub pull request %s/%s#%d was not found: %w", owner, name, number, err)
		}
		if status == 401 || status == 403 {
			return resolvedPR{}, fmt.Errorf("GitHub authentication is required: %w", err)
		}
		return resolvedPR{}, err
	}

	var repo map[string]any
	if err := json.Unmarshal(repoBody, &repo); err != nil {
		return resolvedPR{}, fmt.Errorf("GitHub repository response was not valid JSON")
	}
	var pull map[string]any
	if err := json.Unmarshal(pullBody, &pull); err != nil {
		return resolvedPR{}, fmt.Errorf("GitHub pull request response was not valid JSON")
	}
	safeRepo, err := sanitizeGitHubResource(repoBody)
	if err != nil {
		return resolvedPR{}, fmt.Errorf("GitHub repository response was not valid JSON")
	}
	safePull, err := sanitizeGitHubResource(pullBody)
	if err != nil {
		return resolvedPR{}, fmt.Errorf("GitHub pull request response was not valid JSON")
	}

	base, _ := pull["base"].(map[string]any)
	head, _ := pull["head"].(map[string]any)
	baseSHA := lowerHex(jsonString(base["sha"]))
	headSHA := lowerHex(jsonString(head["sha"]))
	if !validCommit(baseSHA) || !validCommit(headSHA) || baseSHA == headSHA {
		return resolvedPR{}, fmt.Errorf("pull request %s/%s#%d does not have exact distinct base and head commits", owner, name, number)
	}
	id, ok := asInt64(repo["id"])
	if !ok || id < 1 {
		return resolvedPR{}, fmt.Errorf("GitHub repository response did not contain a canonical identity")
	}
	canonicalOwner, canonicalName, err := ParseRepository(jsonString(repo["full_name"]))
	if err != nil {
		return resolvedPR{}, fmt.Errorf("GitHub repository response did not contain a canonical identity")
	}
	commitCount, ok := asInt64(pull["commits"])
	if !ok || commitCount < 1 || commitCount > int64(^uint(0)>>1) {
		return resolvedPR{}, fmt.Errorf("GitHub pull request response did not contain a valid commit count")
	}
	return resolvedPR{
		Owner:        canonicalOwner,
		Name:         canonicalName,
		RepositoryID: id,
		CommitCount:  int(commitCount),
		BaseRef:      jsonString(base["ref"]),
		BaseCommit:   baseSHA,
		HeadCommit:   headSHA,
		RepoJSON:     safeRepo,
		PullJSON:     safePull,
	}, nil
}

var excludedGitHubControlFields = map[string]struct{}{
	"custom_properties":     {},
	"permissions":           {},
	"security_and_analysis": {},
	"temp_clone_token":      {},
}

// sanitizeGitHubResource removes credential-bearing and non-review
// administrative fields from repository objects while preserving user-authored
// content such as pull-request bodies verbatim.
func sanitizeGitHubResource(raw []byte) (json.RawMessage, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	var sanitize func(any)
	sanitize = func(current any) {
		switch item := current.(type) {
		case map[string]any:
			for key, child := range item {
				if _, excluded := excludedGitHubControlFields[key]; excluded {
					delete(item, key)
					continue
				}
				sanitize(child)
			}
		case []any:
			for _, child := range item {
				sanitize(child)
			}
		}
	}
	sanitize(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func jsonString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func flattenSlurp(body []byte) ([]json.RawMessage, error) {
	return githubcli.FlattenSlurp(body)
}

func collectionItems(body []byte) ([]json.RawMessage, error) {
	items, err := flattenSlurp(body)
	if err != nil {
		return nil, err
	}
	if len(items) > 0 && len(items[0]) > 0 && items[0][0] == '{' {
		var probe map[string]any
		if json.Unmarshal(items[0], &probe) == nil {
			if _, ok := probe["check_runs"]; ok {
				return nil, fmt.Errorf("GitHub collection was not a complete JSON document")
			}
		}
	}
	return items, nil
}
