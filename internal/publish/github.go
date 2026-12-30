package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

const (
	maxReviewListBytes = 8 << 20
	maxReviewPages     = 20
	reviewPageSize     = 100
	pendingState       = "PENDING"
)

// Publisher looks up or creates one GitHub pull request review.
//
// Create returns a non-nil publication together with an error when GitHub
// accepted the review but its returned identity is unusable or does not match
// the publisher or head: the review exists, so the caller must report it as
// published. Fields that could not be read are zero. A retry recovers the
// review by its marker.
//
// Create runs authorize, when set, as the last step before it sends the
// review, with no other I/O between them; if authorize fails, nothing is sent.
type Publisher interface {
	Identity(context.Context) (string, error)
	FindMarker(ctx context.Context, owner, repo string, pull int, marker string) (*postgres.Publication, error)
	Create(ctx context.Context, owner, repo string, pull int, review ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error)
}

// GitHubPublisher publishes through the extracted gh api boundary.
type GitHubPublisher struct {
	Client githubcli.Client

	mu    sync.Mutex
	login string
}

// NewGitHubPublisher returns a publisher that uses gh without extracting a token.
func NewGitHubPublisher(run githubcli.Runner) *GitHubPublisher {
	return &GitHubPublisher{Client: githubcli.Client{Run: run}}
}

// Identity returns the authenticated publisher login and retains it in memory.
func (p *GitHubPublisher) Identity(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.login != "" {
		return p.login, nil
	}
	login, err := p.Client.ViewerLogin(ctx)
	if err != nil {
		return "", failCause("github", "GitHub publisher identity could not be verified", err)
	}
	p.login = login
	return login, nil
}

func (p *GitHubPublisher) reviewsPath(owner, repo string, pull int) (string, error) {
	if owner == "" || repo == "" || pull < 1 || strings.Contains(owner, "/") || strings.Contains(repo, "/") {
		return "", fail("github", "GitHub review path is invalid")
	}
	return fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", owner, repo, pull), nil
}

// FindMarker paginates reviews and accepts only an exact marker from this publisher.
func (p *GitHubPublisher) FindMarker(ctx context.Context, owner, repo string, pull int, marker string) (*postgres.Publication, error) {
	login, err := p.Identity(ctx)
	if err != nil {
		return nil, err
	}
	reviews, err := p.listReviews(ctx, owner, repo, pull)
	if err != nil {
		return nil, err
	}
	var found *postgres.Publication
	for _, review := range reviews {
		if strings.EqualFold(review.State, pendingState) || review.SubmittedAt == "" {
			continue
		}
		if !HasExactMarker(review.Body, marker) {
			continue
		}
		// A marked submitted review from another identity may be an accepted
		// POST whose author differs from the viewer identity. Never create
		// another review while that ambiguity exists.
		if review.UserLogin != login {
			return nil, fail("github", "GitHub review marker belongs to another publisher")
		}
		if found != nil {
			return nil, fail("github", "GitHub review marker matched more than one review")
		}
		found = &postgres.Publication{
			ReviewID: review.ID,
			URL:      review.HTMLURL,
			Commit:   review.CommitID,
			Login:    review.UserLogin,
		}
	}
	return found, nil
}

type listedReview struct {
	ID          int64
	Body        string
	State       string
	HTMLURL     string
	CommitID    string
	SubmittedAt string
	UserLogin   string
}

func parseListedReview(raw json.RawMessage) (listedReview, bool, error) {
	var parsed struct {
		ID          json.Number `json:"id"`
		Body        string      `json:"body"`
		State       string      `json:"state"`
		HTMLURL     string      `json:"html_url"`
		CommitID    *string     `json:"commit_id"`
		SubmittedAt string      `json:"submitted_at"`
		User        *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return listedReview{}, false, fail("github", "GitHub review listing was not valid JSON")
	}
	id, err := parsed.ID.Int64()
	if err != nil || id < 1 {
		return listedReview{}, false, fail("github", "GitHub review identity is invalid")
	}
	login := ""
	if parsed.User != nil {
		login = parsed.User.Login
	}
	commit := ""
	if parsed.CommitID != nil {
		commit = *parsed.CommitID
	}
	return listedReview{
		ID:          id,
		Body:        parsed.Body,
		State:       parsed.State,
		HTMLURL:     parsed.HTMLURL,
		CommitID:    commit,
		SubmittedAt: parsed.SubmittedAt,
		UserLogin:   login,
	}, true, nil
}

func reviewPages(body []byte) (int, error) {
	var pages []json.RawMessage
	if err := json.Unmarshal(body, &pages); err != nil {
		return 0, fail("github", "GitHub review listing was not a complete JSON document")
	}
	if len(pages) > maxReviewPages {
		return 0, fail("github", "GitHub review listing exceeded the page bound")
	}
	if len(pages) == maxReviewPages {
		last := pages[len(pages)-1]
		var inner []json.RawMessage
		if json.Unmarshal(last, &inner) == nil && len(inner) >= reviewPageSize {
			return 0, fail("github", "GitHub review listing exceeded the page bound")
		}
	}
	return len(pages), nil
}

func (p *GitHubPublisher) listReviews(ctx context.Context, owner, repo string, pull int) ([]listedReview, error) {
	path, err := p.reviewsPath(owner, repo, pull)
	if err != nil {
		return nil, err
	}
	status, body, err := p.Client.SlurpPages(ctx, path)
	if err != nil {
		if status == 401 || status == 403 {
			return nil, failCause("github", "GitHub authentication is required", err)
		}
		return nil, failCause("github", "GitHub review listing failed", err)
	}
	if len(body) > maxReviewListBytes {
		return nil, fail("github", "GitHub review listing exceeded the capture limit")
	}
	if _, err := reviewPages(body); err != nil {
		return nil, err
	}
	items, err := githubcli.FlattenSlurp(body)
	if err != nil {
		return nil, fail("github", "GitHub review listing was not a complete JSON document")
	}
	reviews := make([]listedReview, 0, len(items))
	for _, item := range items {
		review, ok, err := parseListedReview(item)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		reviews = append(reviews, review)
	}
	return reviews, nil
}

// Create posts one review and requires a positive returned identity. After
// GitHub accepts the POST, every rejection returns the partial publication
// (see Publisher) so the created review is never reported as absent.
func (p *GitHubPublisher) Create(ctx context.Context, owner, repo string, pull int, review ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	login, err := p.Identity(ctx)
	if err != nil {
		return nil, err
	}
	path, err := p.reviewsPath(owner, repo, pull)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(review)
	if err != nil {
		return nil, fail("github", "GitHub review request could not be encoded")
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	created, err := p.postReview(ctx, path, payload, authorize)
	if err != nil {
		return created.publication(), err
	}
	if created.Login != "" && created.Login != login {
		return created.publication(), fail("github", "GitHub review was not created by the configured publisher")
	}
	if created.Login == "" {
		created.Login = login
	}
	if created.Commit != review.CommitID {
		return created.publication(), fail("github", "GitHub review commit does not match the reviewed head")
	}
	return created.publication(), nil
}

// postReview returns nil only when GitHub did not accept the POST (or its
// outcome is unknown). An accepted POST whose body fails validation returns
// the fields read so far with an invalid-response error that keeps the GitHub
// request ID, HTTP status and response digest.
func (p *GitHubPublisher) postReview(ctx context.Context, path string, payload []byte, authorize func(context.Context) error) (*createdReview, error) {
	var refused error
	check := authorize
	if authorize != nil {
		check = func(ctx context.Context) error {
			refused = authorize(ctx)
			return refused
		}
	}
	resp, err := p.Client.Post(ctx, path, payload, check)
	if refused != nil {
		// No POST was sent: this is the lifecycle's refusal, not a GitHub failure.
		return nil, refused
	}
	if err != nil {
		if resp.Status/100 == 2 {
			created, _ := parseCreatedReview(resp.Body)
			return created, failCause("github", "GitHub accepted the review but its response could not be verified", err)
		}
		if resp.Status == 401 {
			return nil, failCause("github", "GitHub authentication is required", err)
		}
		if resp.Status == 403 || resp.Status == 422 {
			return nil, failCause("github", "GitHub review rejected", err)
		}
		return nil, failCause("github", "GitHub review creation failed", err)
	}
	created, reason := parseCreatedReview(resp.Body)
	if reason != "" {
		return created, failCause("github", "GitHub accepted the review but its response could not be verified", resp.Invalid(ctx, reason))
	}
	return created, nil
}

type createdReview struct {
	ID     int64
	URL    string
	Commit string
	Login  string
}

func (c *createdReview) publication() *postgres.Publication {
	if c == nil {
		return nil
	}
	return &postgres.Publication{
		ReviewID: c.ID,
		URL:      c.URL,
		Commit:   c.Commit,
		Login:    c.Login,
	}
}

// parseCreatedReview reads an accepted review response. It always returns the
// fields it could read; reason is a fixed MAR message naming the first
// validation failure, or "" when the response is usable.
func parseCreatedReview(body []byte) (*createdReview, string) {
	created := &createdReview{}
	var parsed struct {
		ID       json.Number `json:"id"`
		HTMLURL  string      `json:"html_url"`
		CommitID *string     `json:"commit_id"`
		User     *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return created, "GitHub review response was not valid JSON"
	}
	if parsed.User != nil {
		created.Login = parsed.User.Login
	}
	id, err := parsed.ID.Int64()
	if err != nil || id < 1 {
		return created, "GitHub review identity is invalid"
	}
	created.ID = id
	if !validPublicationURL(parsed.HTMLURL) {
		return created, "GitHub review URL is missing"
	}
	created.URL = parsed.HTMLURL
	commit := ""
	if parsed.CommitID != nil {
		commit = strings.TrimSpace(*parsed.CommitID)
	}
	if !identifier.ValidCommit(commit) {
		return created, "GitHub review commit is missing"
	}
	created.Commit = commit
	return created, ""
}
