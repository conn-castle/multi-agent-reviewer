package prepare

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// NoChanges asks GitHub for the exact diff between two reviewed commits.
// An empty, successful diff is the only evidence accepted for a silent skip.
func NoChanges(ctx context.Context, client *http.Client, apiURL, token, repository, previous, head string) (_ bool, retErr error) {
	owner, name, err := ParseRepository(repository)
	if err != nil || !identifier.ValidCommit(previous) || !identifier.ValidCommit(head) || previous == head {
		return false, failure.New("invalid review comparison")
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	path := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, name, previous, head)
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "github_query", Operation: "GET", Resource: path})
	var response telemetry.Event
	defer func() { finish(response, retErr) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+path, nil)
	if err != nil {
		return false, failure.New("invalid GitHub API URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github.diff")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	c := http.Client{}
	if client != nil {
		c = *client
	}
	c.Timeout = 10 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return false, githubcli.HTTPFailure("GET", path, 0, nil, nil, err)
	}
	defer resp.Body.Close()
	response.HTTPStatus = resp.StatusCode
	diagnostic := githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, nil, nil).(*githubcli.RequestError)
	response.RequestID = diagnostic.RequestID
	// A force-push can remove the old checkpoint commit from the repository.
	// Preparation already falls back to a full review in that case.
	if resp.StatusCode == http.StatusNotFound {
		slog.InfoContext(ctx, "review_comparison_unavailable", "reason", "checkpoint_not_found", "head_commit", head, "checkpoint_commit", previous)
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return false, githubcli.HTTPFailure("GET", path, resp.StatusCode, resp.Header, body, nil)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/vnd.github.diff" {
		return false, failure.New("GitHub review comparison did not return a diff")
	}
	var first [1]byte
	_, err = io.ReadFull(resp.Body, first[:])
	if err == io.EOF {
		return true, nil
	}
	if err != nil {
		return false, failure.Wrap("GitHub review comparison could not be read", err)
	}
	return false, nil
}
