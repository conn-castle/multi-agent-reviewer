package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"golang.org/x/sync/singleflight"
)

// Pull request metadata shown beside reviews is cached per management
// instance. Within pullFresh a repeated row or poll makes no GitHub request;
// after it the entry is revalidated with its ETag, and an authorized 304 does
// not count against the installation's primary rate limit. Callers still check
// current repository authorization on every request; access decisions are never
// cached here.
const (
	pullFresh   = 60 * time.Second
	pullExpiry  = 15 * time.Minute
	pullEntries = 256
)

// PullClient uses selected-repository, read-only installation tokens. Tokens
// stay in trusted memory and never reach the browser, URLs or diagnostic text.
type PullClient struct {
	AppID, InstallationID int64
	PrivateKey            func(context.Context) (string, error)
	HTTP                  *http.Client
	APIURL                string
	Now                   func() time.Time
	mu                    sync.Mutex
	tokens                map[string]pullToken
	pulls                 map[string]cachedPull
	flight, minting       singleflight.Group
}
type pullToken struct {
	value   string
	expires time.Time
}
type cachedPull struct {
	pull      PullRequest
	etag      string
	validated time.Time
}
type githubPull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

// errPullNotModified is internal: a conditional read found the cached ETag current.
var errPullNotModified = errors.New("pull request not modified")

func (c *PullClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *PullClient) token(ctx context.Context, repository string) (string, error) {
	if c.PrivateKey == nil || c.HTTP == nil {
		return "", errors.New("GitHub pull request client is not configured")
	}
	owner, repo, err := prepare.ParseRepository(repository)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	cached, ok := c.tokens[repository]
	c.mu.Unlock()
	if ok && c.now().Before(cached.expires) {
		return cached.value, nil
	}
	// Mint outside the cache lock so metadata reads never wait on SSM or
	// GitHub; concurrent requests for one repository share a single mint.
	shared := c.minting.DoChan(repository, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		key, err := c.PrivateKey(ctx)
		if err != nil {
			return "", err
		}
		token, err := (githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: c.AppID, InstallationID: c.InstallationID}, HTTP: c.HTTP, APIURL: c.APIURL}).Mint(ctx, repo, key)
		if err != nil {
			return "", err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.tokens) >= 32 {
			clear(c.tokens)
		}
		if c.tokens == nil {
			c.tokens = map[string]pullToken{}
		}
		c.tokens[repository] = pullToken{token, c.now().Add(5 * time.Minute)}
		return token, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-shared:
		if result.Err != nil {
			return "", result.Err
		}
		return result.Val.(string), nil
	}
}

// read returns the response ETag. A non-empty etag makes the request
// conditional; a 304 then returns errPullNotModified without decoding.
func (c *PullClient) read(ctx context.Context, repository, path, etag string, target any) (string, error) {
	token, err := c.token(ctx, repository)
	if err != nil {
		return "", err
	}
	base := c.APIURL
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/repos/"+repository+path, nil)
	if err != nil {
		return "", errors.New("pull request query could not be prepared")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return "", failure.Wrap("GitHub pull request transport failed", err)
	}
	defer response.Body.Close()
	if etag != "" && response.StatusCode == http.StatusNotModified {
		return etag, errPullNotModified
	}
	if response.StatusCode != 200 {
		return "", fmt.Errorf("GitHub pull request read rejected (HTTP %d)", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil || len(body) > 2<<20 {
		return "", errors.New("GitHub pull request response exceeded its limit")
	}
	if json.Unmarshal(body, target) != nil {
		return "", errors.New("GitHub pull request response is invalid")
	}
	return response.Header.Get("ETag"), nil
}
func (c *PullClient) List(ctx context.Context, repository string) ([]PullRequest, error) {
	rows := []PullRequest{}
	// Explicitly bounded; the dialog explains its 100 most recently updated
	// open pull requests. It never presents a truncated list as exhaustive.
	var pulls []githubPull
	if _, err := c.read(ctx, repository, "/pulls?state=open&sort=updated&direction=desc&per_page=100", "", &pulls); err != nil {
		return nil, err
	}
	for _, pr := range pulls {
		if pr.Number < 1 || pr.Title == "" || pr.State != "open" {
			return nil, errors.New("GitHub returned an invalid open pull request")
		}
		rows = append(rows, PullRequest{pr.Number, pr.Title, repository, pr.User.Login, pr.Head.Ref, pr.State})
	}
	return rows, nil
}

// Get returns display metadata, possibly up to pullFresh old. Concurrent
// identical requests share one GitHub read.
func (c *PullClient) Get(ctx context.Context, repository string, number int) (PullRequest, error) {
	return c.get(ctx, repository, number, false)
}

// Current always confirms the pull request with GitHub (conditionally when
// cached). Use it where the current state gates an action.
func (c *PullClient) Current(ctx context.Context, repository string, number int) (PullRequest, error) {
	return c.get(ctx, repository, number, true)
}

func (c *PullClient) get(ctx context.Context, repository string, number int, current bool) (PullRequest, error) {
	if number < 1 {
		return PullRequest{}, errors.New("pull request number is invalid")
	}
	if _, _, err := prepare.ParseRepository(repository); err != nil {
		return PullRequest{}, err
	}
	key := repository + "#" + strconv.Itoa(number)
	if !current {
		c.mu.Lock()
		cached, ok := c.pulls[key]
		c.mu.Unlock()
		if ok && c.now().Sub(cached.validated) < pullFresh {
			return cached.pull, nil
		}
	}
	// A shared read must not be cancelled by whichever caller started it;
	// each caller still stops waiting when its own request ends.
	shared := c.flight.DoChan(key, func() (any, error) {
		return c.fetch(context.WithoutCancel(ctx), repository, number, key)
	})
	select {
	case <-ctx.Done():
		return PullRequest{}, ctx.Err()
	case result := <-shared:
		if result.Err != nil {
			return PullRequest{}, result.Err
		}
		return result.Val.(PullRequest), nil
	}
}

func (c *PullClient) fetch(ctx context.Context, repository string, number int, key string) (PullRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c.mu.Lock()
	cached, ok := c.pulls[key]
	if ok && c.now().Sub(cached.validated) >= pullExpiry {
		delete(c.pulls, key)
		ok = false
	}
	c.mu.Unlock()
	etag := ""
	if ok {
		etag = cached.etag
	}
	var pr githubPull
	etag, err := c.read(ctx, repository, "/pulls/"+strconv.Itoa(number), etag, &pr)
	if errors.Is(err, errPullNotModified) {
		c.store(key, cached.pull, cached.etag)
		return cached.pull, nil
	}
	if err != nil {
		// Never serve an unconfirmed entry after a failed read.
		c.mu.Lock()
		delete(c.pulls, key)
		c.mu.Unlock()
		return PullRequest{}, err
	}
	if pr.Number != number || pr.Title == "" {
		return PullRequest{}, errors.New("GitHub returned a different pull request")
	}
	result := PullRequest{pr.Number, pr.Title, repository, pr.User.Login, pr.Head.Ref, pr.State}
	// Without an ETag the entry still serves its fresh window; afterwards it
	// is refetched unconditionally.
	c.store(key, result, etag)
	return result, nil
}

func (c *PullClient) store(key string, pull PullRequest, etag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pulls == nil {
		c.pulls = map[string]cachedPull{}
	}
	if _, exists := c.pulls[key]; !exists && len(c.pulls) >= pullEntries {
		oldest := ""
		for candidate, entry := range c.pulls {
			if oldest == "" || entry.validated.Before(c.pulls[oldest].validated) {
				oldest = candidate
			}
		}
		delete(c.pulls, oldest)
	}
	c.pulls[key] = cachedPull{pull: pull, etag: etag, validated: c.now()}
}
