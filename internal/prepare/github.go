package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	BaseCommit   string
	HeadCommit   string
	MergeBase    string
	RepoJSON     json.RawMessage
	PullJSON     json.RawMessage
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

func (h githubCLI) graphql(ctx context.Context, operation, query string, vars map[string]any) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{"query": query, "variables": vars, "operationName": operation})
	if err != nil {
		return nil, fmt.Errorf("GitHub GraphQL request could not be encoded")
	}
	out, err := h.client().GraphQLRead(ctx, payload)
	if err != nil {
		slog.WarnContext(ctx, "github_graphql_failed", "diagnostic", err.Error())
		var failure *githubcli.RequestError
		if errors.As(err, &failure) && (failure.Diagnostic.Status == 403 || failure.Diagnostic.Code == "FORBIDDEN") {
			return nil, errUnavailable{reason: "GitHub returned 403 for a permission-sensitive resource"}
		}
		return nil, err
	}
	// The shared client has already rejected GraphQL error envelopes. This
	// layer only extracts the data needed by preparation.
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil || len(bytes.TrimSpace(envelope.Data)) == 0 {
		return nil, githubcli.InvalidResponse("POST/GraphQL/"+operation, "graphql", out, "GitHub GraphQL response did not contain usable data")
	}
	return envelope.Data, nil
}

type errUnavailable struct{ reason string }

func (e errUnavailable) Error() string { return e.reason }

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
	invalidRepo := func(reason string) error {
		return githubcli.InvalidResponse("GET", fmt.Sprintf("repos/%s/%s", owner, name), repoBody, reason)
	}
	invalidPull := func(reason string) error {
		return githubcli.InvalidResponse("GET", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, name, number), pullBody, reason)
	}
	if err := json.Unmarshal(repoBody, &repo); err != nil {
		return resolvedPR{}, invalidRepo("GitHub repository response was not a JSON object")
	}
	var pull map[string]any
	if err := json.Unmarshal(pullBody, &pull); err != nil {
		return resolvedPR{}, invalidPull("GitHub pull request response was not a JSON object")
	}
	safeRepo, err := sanitizeGitHubResource(repoBody)
	if err != nil {
		return resolvedPR{}, invalidRepo("GitHub repository response was not valid JSON")
	}
	safePull, err := sanitizeGitHubResource(pullBody)
	if err != nil {
		return resolvedPR{}, invalidPull("GitHub pull request response was not valid JSON")
	}

	base, _ := pull["base"].(map[string]any)
	head, _ := pull["head"].(map[string]any)
	baseSHA := lowerHex(jsonString(base["sha"]))
	headSHA := lowerHex(jsonString(head["sha"]))
	if !validCommit(baseSHA) || !validCommit(headSHA) || baseSHA == headSHA {
		return resolvedPR{}, invalidPull("pull request does not have exact distinct base and head commits")
	}
	id, ok := asInt64(repo["id"])
	if !ok || id < 1 {
		return resolvedPR{}, invalidRepo("GitHub repository response did not contain a canonical identity")
	}
	canonicalOwner, canonicalName, err := ParseRepository(jsonString(repo["full_name"]))
	if err != nil {
		return resolvedPR{}, invalidRepo("GitHub repository response did not contain a canonical identity")
	}
	commitCount, ok := asInt64(pull["commits"])
	if !ok || commitCount < 1 || commitCount > int64(^uint(0)>>1) {
		return resolvedPR{}, invalidPull("GitHub pull request response did not contain a valid commit count")
	}
	return resolvedPR{
		Owner:        canonicalOwner,
		Name:         canonicalName,
		RepositoryID: id,
		CommitCount:  int(commitCount),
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

func collectionItems(body []byte) ([]json.RawMessage, error) {
	items, err := githubcli.FlattenSlurp(body)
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
