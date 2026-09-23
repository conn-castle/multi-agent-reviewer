package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

const CheckName = "Multi-Agent Review"

// GitHub is used only by the trusted reporting Lambda. Errors never include
// response bodies, authorization headers, or native agent output.
type GitHub struct {
	HTTP  *http.Client
	URL   string
	Token string
	AppID int64
}

type Check struct {
	StartedAt  string `json:"started_at,omitempty"`
	Name       string `json:"name"`
	Head       string `json:"head_sha,omitempty"`
	RunID      string `json:"external_id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	DetailsURL string `json:"details_url,omitempty"`
	Output     Output `json:"output"`
}

type Output struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

func (g GitHub) request(ctx context.Context, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return failure.New("GitHub reporting request could not be encoded")
		}
		reader = bytes.NewReader(raw)
	}
	base := g.URL
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return failure.New("GitHub reporting URL is invalid")
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := http.Client{Timeout: 10 * time.Second}
	if g.HTTP != nil {
		client = *g.HTTP
	}
	client.Timeout = 10 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return githubcli.HTTPFailure(method, req.URL.Path, 0, nil, nil, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return githubcli.HTTPFailure(method, req.URL.Path, resp.StatusCode, resp.Header, body, nil)
	}
	if result != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(result); err != nil {
			return failure.New("GitHub reporting response is invalid")
		}
	}
	return nil
}

// Upsert recovers a previously created Check after an ambiguous POST response.
// Its caller serializes reporting invocations; review workers remain parallel.
func (g GitHub) Upsert(ctx context.Context, repository string, check Check) error {
	for page := 1; ; page++ {
		var list struct {
			Runs []struct {
				ID    int64  `json:"id"`
				RunID string `json:"external_id"`
				Head  string `json:"head_sha"`
				App   struct {
					ID int64 `json:"id"`
				} `json:"app"`
			} `json:"check_runs"`
		}
		path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?check_name=%s&filter=all&per_page=100&page=%d", repository, check.Head, url.QueryEscape(CheckName), page)
		if err := g.request(ctx, "GET", path, nil, &list); err != nil {
			return err
		}
		for _, item := range list.Runs {
			if item.RunID == check.RunID && item.Head == check.Head && item.App.ID == g.AppID {
				update := check
				update.Head = "" // The update endpoint cannot change a Check's commit.
				return g.request(ctx, "PATCH", fmt.Sprintf("/repos/%s/check-runs/%d", repository, item.ID), update, nil)
			}
		}
		if len(list.Runs) < 100 {
			break
		}
	}
	return g.request(ctx, "POST", "/repos/"+repository+"/check-runs", check, nil)
}

func (g GitHub) Eyes(ctx context.Context, repository string, pr int) error {
	return g.request(ctx, "POST", fmt.Sprintf("/repos/%s/issues/%d/reactions", repository, pr), map[string]string{"content": "eyes"}, nil)
}

func (g GitHub) Head(ctx context.Context, repository string, pr int) (string, error) {
	var result struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	err := g.request(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", repository, pr), nil, &result)
	if err != nil {
		return "", err
	}
	if !validHead(result.Head.SHA) {
		return "", failure.New("GitHub PR head is invalid")
	}
	return result.Head.SHA, nil
}

func validHead(head string) bool {
	if len(head) != 40 {
		return false
	}
	for _, c := range head {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}
