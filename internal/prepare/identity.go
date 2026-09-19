package prepare

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

// PullIdentity is the small canonical GitHub identity needed before allocating
// a preparation container. Review context and checkout remain preparation work.
type PullIdentity struct {
	RepositoryID int64  `json:"repository_id"`
	Head         string `json:"head"`
	Base         string `json:"base"`
}

func ResolveIdentity(ctx context.Context, client *http.Client, apiURL, token, repository string, number int) (PullIdentity, error) {
	owner, name, err := ParseRepository(repository)
	if err != nil || number < 1 {
		return PullIdentity{}, fmt.Errorf("invalid pull request identity")
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+path, nil)
	if err != nil {
		return PullIdentity{}, fmt.Errorf("invalid GitHub API URL")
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
		return PullIdentity{}, fmt.Errorf("invalid GitHub pull request response")
	}
	if pull.Number != number || pull.Base.Repo.ID < 1 || !strings.EqualFold(pull.Base.Repo.FullName, owner+"/"+name) || !validCommit(pull.Head.SHA) || !validCommit(pull.Base.SHA) || pull.Head.SHA == pull.Base.SHA {
		return PullIdentity{}, fmt.Errorf("GitHub pull request identity or commits are invalid")
	}
	return PullIdentity{RepositoryID: pull.Base.Repo.ID, Head: pull.Head.SHA, Base: pull.Base.SHA}, nil
}
