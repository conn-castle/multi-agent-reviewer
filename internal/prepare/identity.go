package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const maxSafeGitHubID int64 = 9007199254740991

// PullAuthor is the GitHub account that opened the pull request.
type PullAuthor struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Valid reports whether the author carries a positive safe-integer GitHub ID.
func (a PullAuthor) Valid() bool {
	return a.ID >= 1 && a.ID <= maxSafeGitHubID
}

// IsGenuineDependabot reports whether a GitHub PR author matches GitHub's
// canonical Dependabot bot account.
func IsGenuineDependabot(authorID int64, authorType, authorLogin string) bool {
	return licensing.IsGenuineDependabot(authorID, authorType, authorLogin)
}

// PullIdentity is the small canonical GitHub identity needed before allocating
// a preparation container. Checkout and diff creation remain preparation work.
type PullIdentity struct {
	RepositoryID int64       `json:"repository_id"`
	Head         string      `json:"head"`
	Base         string      `json:"base"`
	Author       *PullAuthor `json:"author,omitempty"`
}

// identityReadLimit bounds the whole read, attempts and waits together, so
// repeating the read adds no time to admission.
const identityReadLimit = 10 * time.Second

// ResolveIdentity reads the pull request, repeating the read after a
// transient server error, timeout or connection failure.
func ResolveIdentity(ctx context.Context, client *http.Client, apiURL, token, repository string, number int) (PullIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, identityReadLimit)
	defer cancel()
	var identity PullIdentity
	var lastResponse error
	err := retry.Do(ctx, "github_pull_identity", func() error {
		var err error
		identity, err = resolveIdentityOnce(ctx, client, apiURL, token, repository, number)
		var request *githubcli.RequestError
		if errors.As(err, &request) && request.Diagnostic.Status > 0 {
			lastResponse = err
		}
		return err
	}, githubcli.TransientHTTPFailure)
	if err != nil && err != lastResponse && lastResponse != nil && ctx.Err() != nil {
		// The read was cut short after GitHub had answered: report its last
		// answer with what ended the read.
		err = errors.Join(lastResponse, err)
	}
	return identity, err
}

func resolveIdentityOnce(ctx context.Context, client *http.Client, apiURL, token, repository string, number int) (_ PullIdentity, retErr error) {
	owner, name, err := ParseRepository(repository)
	if err != nil || number < 1 {
		return PullIdentity{}, failure.New("invalid pull request identity")
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number)
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "github_query", Operation: "GET", Resource: path})
	var response telemetry.Event
	defer func() { finish(response, retErr) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+path, nil)
	if err != nil {
		return PullIdentity{}, failure.New("invalid GitHub API URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	c := http.Client{}
	if client != nil {
		c = *client
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return PullIdentity{}, githubcli.HTTPFailure("GET", path, 0, nil, nil, err)
	}
	defer resp.Body.Close()
	response.HTTPStatus = resp.StatusCode
	// Reuse the direct-HTTP diagnostic allowlist, not arbitrary response headers.
	diagnostic := githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, nil, nil).(*githubcli.RequestError)
	response.RequestID = diagnostic.RequestID
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return PullIdentity{}, githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, body, err)
	}
	// A body that cannot be read is a failed request, not an invalid answer.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return PullIdentity{}, githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, nil, err)
	}
	var pull struct {
		Number int `json:"number"`
		Base   struct {
			SHA  string `json:"sha"`
			Repo struct {
				ID       int64  `json:"id"`
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		User *struct {
			ID    *int64 `json:"id"`
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&pull); err != nil {
		return PullIdentity{}, failure.New("invalid GitHub pull request response")
	}
	if pull.Number != number || pull.Base.Repo.ID < 1 || !strings.EqualFold(pull.Base.Repo.FullName, owner+"/"+name) || !validCommit(pull.Head.SHA) || !validCommit(pull.Base.SHA) || pull.Head.SHA == pull.Base.SHA {
		return PullIdentity{}, failure.New("GitHub pull request identity or commits are invalid")
	}
	var author *PullAuthor
	if pull.User != nil {
		if pull.User.ID == nil || *pull.User.ID < 1 || *pull.User.ID > maxSafeGitHubID {
			return PullIdentity{}, failure.New("GitHub pull request author identity is invalid")
		}
		author = &PullAuthor{
			ID:    *pull.User.ID,
			Login: strings.TrimSpace(pull.User.Login),
			Type:  strings.TrimSpace(pull.User.Type),
		}
	}
	return PullIdentity{RepositoryID: pull.Base.Repo.ID, Head: pull.Head.SHA, Base: pull.Base.SHA, Author: author}, nil
}
