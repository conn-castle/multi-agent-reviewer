package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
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
	Actions         []Action `json:"actions"`
	PreserveActions bool     `json:"-"`
	StartedAt       string   `json:"started_at,omitempty"`
	Name            string   `json:"name"`
	Head            string   `json:"head_sha,omitempty"`
	RunID           string   `json:"external_id"`
	Status          string   `json:"status"`
	Conclusion      string   `json:"conclusion,omitempty"`
	DetailsURL      string   `json:"details_url,omitempty"`
	Output          Output   `json:"output"`
}

type Output struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Text    string `json:"text,omitempty"`
}

var errResponseTooLarge = failure.New("GitHub reporting response exceeds the size limit")

func (g GitHub) request(ctx context.Context, method, path string, body, result any) error {
	return g.requestWithLimit(ctx, method, path, body, result, 2<<20)
}

// Only reads and idempotent Check updates retry. Check/reaction creation is a
// single POST attempt; later invocations reconcile by exact external ID.
func (g GitHub) requestWithLimit(ctx context.Context, method, path string, body, result any, limit int64) error {
	if method == "GET" || method == "PATCH" {
		return retry.Do(ctx, "github_reporting_"+method, func() error {
			return g.requestOnce(ctx, method, path, body, result, limit)
		}, githubcli.TransientHTTPFailure)
	}
	return g.requestOnce(ctx, method, path, body, result, limit)
}

func (g GitHub) requestOnce(ctx context.Context, method, path string, body, result any, limit int64) error {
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
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if int64(len(body)) > limit {
			return errResponseTooLarge
		}
		// A complete answer stands even if the connection fails after it.
		if err := json.Unmarshal(body, result); err != nil {
			if readErr != nil {
				return githubcli.HTTPFailure(method, req.URL.Path, resp.StatusCode, resp.Header, nil, readErr)
			}
			return failure.New("GitHub reporting response is invalid")
		}
	}
	return nil
}

// FindCheck recovers a previously created Check after an ambiguous POST
// response. Its caller serializes reporting invocations; review workers remain parallel.
func (g GitHub) FindCheck(ctx context.Context, repository, head, run string) (*CheckIdentity, error) {
	found, err := g.checks(ctx, repository, head, func(c CheckIdentity) bool { return c.RunID == run })
	if err != nil || len(found) == 0 {
		return nil, err
	}
	if len(found) > 1 {
		return nil, failure.New("multiple Checks claim the same review identity")
	}
	return &found[0], nil
}

// checks lists this App's review Checks on head that match.
func (g GitHub) checks(ctx context.Context, repository, head string, match func(CheckIdentity) bool) ([]CheckIdentity, error) {
	var found []CheckIdentity
	for offset, size := 0, 100; ; {
		var list struct {
			Runs []CheckIdentity `json:"check_runs"`
		}
		path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?check_name=%s&filter=all&per_page=%d&page=%d", repository, head, url.QueryEscape(CheckName), size, offset/size+1)
		err := g.requestWithLimit(ctx, "GET", path, nil, &list, 16<<20)
		if err == errResponseTooLarge && size > 1 {
			// Each smaller size divides the previous one, so the next
			// request starts at the same run even after several full pages.
			size /= 10
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, item := range list.Runs {
			if item.Head == head && item.App.ID == g.AppID && match(item) {
				found = append(found, item)
			}
		}
		if len(list.Runs) < size {
			return found, nil
		}
		offset += size
	}
}

// Upsert uses the mutation response directly: a successful POST must not be
// retried merely because a subsequent list has not caught up with creation.
func (g GitHub) Upsert(ctx context.Context, repository string, check Check, knownID int64) (CheckIdentity, error) {
	if check.Actions == nil {
		check.Actions = []Action{}
	}
	var found *CheckIdentity
	var err error
	if knownID > 0 {
		var stored CheckIdentity
		stored, err = g.ReadCheck(ctx, repository, knownID)
		if err == nil && (stored.ID != knownID || stored.RunID != check.RunID || stored.Head != check.Head || stored.App.ID != g.AppID) {
			err = failure.New("recorded Check differs from this attempt")
		}
		found = &stored
	} else {
		found, err = g.FindCheck(ctx, repository, check.Head, check.RunID)
	}
	if err != nil {
		return CheckIdentity{}, err
	}
	if found != nil && found.Status == "completed" && check.Status != "completed" {
		checkReceipt(ctx, "skipped", *found, "already_completed")
		return *found, nil
	}
	head := check.Head
	var result CheckIdentity
	logctx.Phase(ctx, "write_github_check")
	outcome := "created"
	if found != nil {
		check.Head = ""
		outcome = "updated"
		var payload any = check
		if check.PreserveActions {
			payload = struct {
				StartedAt  string `json:"started_at,omitempty"`
				Name       string `json:"name"`
				Head       string `json:"head_sha,omitempty"`
				RunID      string `json:"external_id"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion,omitempty"`
				DetailsURL string `json:"details_url,omitempty"`
				Output     Output `json:"output"`
			}{
				StartedAt:  check.StartedAt,
				Name:       check.Name,
				Head:       check.Head,
				RunID:      check.RunID,
				Status:     check.Status,
				Conclusion: check.Conclusion,
				DetailsURL: check.DetailsURL,
				Output:     check.Output,
			}
		}
		err = g.request(ctx, "PATCH", fmt.Sprintf("/repos/%s/check-runs/%d", repository, found.ID), payload, &result)
	} else {
		err = g.request(ctx, "POST", "/repos/"+repository+"/check-runs", check, &result)
	}
	if err != nil {
		return result, err
	}
	if result.ID <= 0 || result.App.ID != g.AppID || result.Head != head || result.RunID != check.RunID || (found != nil && result.ID != found.ID) {
		return result, failure.New("GitHub Check response has an unexpected identity")
	}
	checkReceipt(ctx, outcome, result, "")
	return result, nil
}

func checkReceipt(ctx context.Context, outcome string, check CheckIdentity, reason string) {
	attrs := []any{"operation", "github_check", "outcome", outcome}
	if check.ID > 0 {
		attrs = append(attrs, "check_id", check.ID)
	}
	// These are the documented GitHub response enums. Keep unknown response
	// values out of logs, including arbitrary text from erroring proxies.
	switch check.Status {
	case "queued", "in_progress", "completed", "requested", "waiting", "pending":
		attrs = append(attrs, "status", check.Status)
	}
	switch check.Conclusion {
	case "action_required", "cancelled", "failure", "neutral", "success", "skipped", "stale", "timed_out", "startup_failure":
		attrs = append(attrs, "conclusion", check.Conclusion)
	}
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	slog.InfoContext(ctx, "github_check_receipt", attrs...)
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

// SupersedePrevious preserves the old outcome as history. The caller has
// confirmed the replacement Check exists before removing the previous action.
func (g GitHub) SupersedePrevious(ctx context.Context, repository, head, run string, generation, currentID int64) error {
	previous, err := g.FindCheck(ctx, repository, head, CheckExternalID(run, generation-1))
	if err != nil {
		return err
	}
	if previous == nil || previous.ID <= 0 || previous.ID == currentID || previous.Status != "completed" {
		return failure.New("previous recovery Check is missing or not completed")
	}
	title := fmt.Sprintf("Superseded by recovery attempt %d", generation)
	if previous.Output.Title == title {
		checkReceipt(ctx, "skipped", *previous, "already_superseded")
		return nil
	}
	output := Output{Title: title, Summary: fmt.Sprintf("**[Recovery attempt %d](https://github.com/%s/runs/%d) continues this review.** This attempt retains its original failure below; use the linked Check for current status and Resume review.\n\n%s", generation, repository, currentID, previous.Output.Summary)}
	// Do not send status or conclusion: changing history to neutral could hide
	// an unresolved failure in GitHub's required-check evaluation.
	logctx.Phase(ctx, "supersede_github_check", "check_id", previous.ID)
	err = g.request(ctx, "PATCH", fmt.Sprintf("/repos/%s/check-runs/%d", repository, previous.ID), struct {
		Actions []Action `json:"actions"`
		Output  Output   `json:"output"`
	}{Actions: []Action{}, Output: output}, nil)
	if err != nil {
		return err
	}
	// Supersession needs only GitHub's acknowledgment, so its response body
	// is not read. The PATCH leaves status and conclusion unchanged.
	checkReceipt(ctx, "superseded", *previous, "")
	return nil
}
