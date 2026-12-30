package prepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
)

type resolvedPR struct {
	Owner        string
	Name         string
	RepositoryID int64
	BaseCommit   string
	HeadCommit   string
	MergeBase    string
	Author       *PullAuthor
}

// githubReadFailure authors message and appends the request's allowlisted
// diagnostics (endpoint, status, request ID), which githubcli already screens.
func githubReadFailure(message string, err error) error {
	var request *githubcli.RequestError
	if errors.As(err, &request) {
		message += ": " + request.Error()
	}
	return failure.Wrap(message, err)
}

func resolvePullRequest(ctx context.Context, hub githubcli.Client, owner, name string, number int) (resolvedPR, error) {
	status, repoBody, err := hub.Get(ctx, fmt.Sprintf("repos/%s/%s", owner, name))
	if err != nil {
		if status == 404 {
			return resolvedPR{}, githubReadFailure(fmt.Sprintf("GitHub repository %s/%s was not found", owner, name), err)
		}
		if status == 401 || status == 403 {
			return resolvedPR{}, githubReadFailure("GitHub authentication is required", err)
		}
		return resolvedPR{}, err
	}
	status, pullBody, err := hub.Get(ctx, fmt.Sprintf("repos/%s/%s/pulls/%d", owner, name, number))
	if err != nil {
		if status == 404 {
			return resolvedPR{}, githubReadFailure(fmt.Sprintf("GitHub pull request %s/%s#%d was not found", owner, name, number), err)
		}
		if status == 401 || status == 403 {
			return resolvedPR{}, githubReadFailure("GitHub authentication is required", err)
		}
		return resolvedPR{}, err
	}

	var repo map[string]any
	invalidRepo := func(reason string) error {
		return githubcli.InvalidResponseContext(ctx, "GET", fmt.Sprintf("repos/%s/%s", owner, name), repoBody, reason)
	}
	invalidPull := func(reason string) error {
		return githubcli.InvalidResponseContext(ctx, "GET", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, name, number), pullBody, reason)
	}
	if err := json.Unmarshal(repoBody, &repo); err != nil {
		return resolvedPR{}, invalidRepo("GitHub repository response was not a JSON object")
	}
	var pull map[string]any
	if err := json.Unmarshal(pullBody, &pull); err != nil {
		return resolvedPR{}, invalidPull("GitHub pull request response was not a JSON object")
	}
	base, _ := pull["base"].(map[string]any)
	head, _ := pull["head"].(map[string]any)
	baseSHA := lowerHex(jsonString(base["sha"]))
	headSHA := lowerHex(jsonString(head["sha"]))
	if !identifier.ValidCommit(baseSHA) || !identifier.ValidCommit(headSHA) || baseSHA == headSHA {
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
	var author *PullAuthor
	if rawUser, present := pull["user"]; present && rawUser != nil {
		userObj, ok := rawUser.(map[string]any)
		if !ok {
			return resolvedPR{}, invalidPull("pull request author is invalid")
		}
		authorID, ok := asSafeGitHubID(userObj["id"])
		if !ok {
			return resolvedPR{}, invalidPull("pull request author identity is invalid")
		}
		if loginVal, has := userObj["login"]; has && loginVal != nil {
			if _, isStr := loginVal.(string); !isStr {
				return resolvedPR{}, invalidPull("pull request author is invalid")
			}
		}
		if typeVal, has := userObj["type"]; has && typeVal != nil {
			if _, isStr := typeVal.(string); !isStr {
				return resolvedPR{}, invalidPull("pull request author is invalid")
			}
		}
		author = &PullAuthor{
			ID:    authorID,
			Login: jsonString(userObj["login"]),
			Type:  jsonString(userObj["type"]),
		}
	}
	observePullDescription(ctx, pull)
	return resolvedPR{
		Owner:        canonicalOwner,
		Name:         canonicalName,
		RepositoryID: id,
		BaseCommit:   baseSHA,
		HeadCommit:   headSHA,
		Author:       author,
	}, nil
}

func jsonString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func asSafeGitHubID(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n < 1 || n > float64(maxSafeGitHubID) || float64(int64(n)) != n {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil && i >= 1 && i <= maxSafeGitHubID
	case int64:
		return n, n >= 1 && n <= maxSafeGitHubID
	case int:
		i := int64(n)
		return i, i >= 1 && i <= maxSafeGitHubID
	default:
		return 0, false
	}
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
