package prepare

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// PullIdentity is the small canonical GitHub identity needed before allocating
// a preparation container. Checkout and diff creation remain preparation work.
type PullIdentity struct {
	RepositoryID int64  `json:"repository_id"`
	Head         string `json:"head"`
	Base         string `json:"base"`
}

func ResolveIdentity(ctx context.Context, client *http.Client, apiURL, token, repository string, number int) (_ PullIdentity, retErr error) {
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
	c.Timeout = 10 * time.Second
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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return PullIdentity{}, githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, body, nil)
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
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&pull); err != nil {
		return PullIdentity{}, failure.New("invalid GitHub pull request response")
	}
	if pull.Number != number || pull.Base.Repo.ID < 1 || !strings.EqualFold(pull.Base.Repo.FullName, owner+"/"+name) || !validCommit(pull.Head.SHA) || !validCommit(pull.Base.SHA) || pull.Head.SHA == pull.Base.SHA {
		return PullIdentity{}, failure.New("GitHub pull request identity or commits are invalid")
	}
	return PullIdentity{RepositoryID: pull.Base.Repo.ID, Head: pull.Head.SHA, Base: pull.Base.SHA}, nil
}
