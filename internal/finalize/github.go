package finalize

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

const (
	maxReviewListBytes = 8 << 20
	maxReviewPages     = 20
	reviewPageSize     = 100
	maxFileBlobBytes   = 1 << 20
	pendingState       = "PENDING"
	addFileThreadQuery = `mutation($input: AddPullRequestReviewThreadInput!) { addPullRequestReviewThread(input: $input) { thread { id } } }`
)

// Publisher looks up or creates one GitHub pull request review.
type Publisher interface {
	Identity(context.Context) (string, error)
	FindMarker(ctx context.Context, owner, repo string, pull int, marker string) (*postgres.Publication, error)
	Create(ctx context.Context, owner, repo string, pull int, review ReviewRequest) (*postgres.Publication, error)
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
		return "", fail("github", "GitHub publisher identity could not be verified")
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

func (p *GitHubPublisher) reviewItemPath(owner, repo string, pull int, id int64) (string, error) {
	base, err := p.reviewsPath(owner, repo, pull)
	if err != nil {
		return "", err
	}
	if id < 1 {
		return "", fail("github", "GitHub review identity is invalid")
	}
	return fmt.Sprintf("%s/%d", base, id), nil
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
		if review.UserLogin != login {
			continue
		}
		if strings.EqualFold(review.State, pendingState) || review.SubmittedAt == "" {
			continue
		}
		if !HasExactMarker(review.Body, marker) {
			continue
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
			return nil, fail("github", "GitHub authentication is required")
		}
		return nil, fail("github", "GitHub review listing failed")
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

// Create posts one review and requires a positive returned identity.
func (p *GitHubPublisher) Create(ctx context.Context, owner, repo string, pull int, review ReviewRequest) (*postgres.Publication, error) {
	login, err := p.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if len(review.FileComments) == 0 {
		return p.createDirect(ctx, owner, repo, pull, login, review)
	}
	return p.createWithFileComments(ctx, owner, repo, pull, login, review)
}

func (p *GitHubPublisher) createDirect(ctx context.Context, owner, repo string, pull int, login string, review ReviewRequest) (*postgres.Publication, error) {
	path, err := p.reviewsPath(owner, repo, pull)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(review)
	if err != nil {
		return nil, fail("github", "GitHub review request could not be encoded")
	}
	created, err := p.postReview(ctx, path, payload)
	if err != nil {
		return nil, err
	}
	if created.Login != "" && created.Login != login {
		return nil, fail("github", "GitHub review was not created by the configured publisher")
	}
	if created.Login == "" {
		created.Login = login
	}
	if created.Commit != review.CommitID {
		return nil, fail("github", "GitHub review commit does not match the reviewed head")
	}
	return created.publication(), nil
}

func (p *GitHubPublisher) createWithFileComments(ctx context.Context, owner, repo string, pull int, login string, review ReviewRequest) (*postgres.Publication, error) {
	marker := lastMarkerLine(review.Body)
	if marker == "" {
		return nil, fail("github", "GitHub review marker is invalid")
	}
	scan, err := p.scanOwnReviews(ctx, owner, repo, pull, login, marker, review.CommitID)
	if err != nil {
		return nil, err
	}
	if scan.submitted != nil {
		if err := requirePublication(scan.submitted, review.CommitID, login); err != nil {
			return nil, err
		}
		return scan.submitted, nil
	}
	if err := p.verifyFileCommentBlobs(ctx, owner, repo, review.FileComments); err != nil {
		return nil, err
	}
	if scan.pending != nil {
		if err := p.deleteMatchingPending(ctx, owner, repo, pull, login, marker, review.CommitID, *scan.pending); err != nil {
			return nil, err
		}
		if err := pauseGitHubWrites(ctx); err != nil {
			return nil, err
		}
	}
	path, err := p.reviewsPath(owner, repo, pull)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(pendingReviewPayload{
		CommitID: review.CommitID,
		Body:     review.Body,
		Comments: review.Comments,
	})
	if err != nil {
		return nil, fail("github", "GitHub review request could not be encoded")
	}
	created, err := p.postReview(ctx, path, payload)
	if err != nil {
		return nil, err
	}
	if created.Login != "" && created.Login != login {
		return nil, fail("github", "GitHub review was not created by the configured publisher")
	}
	if created.Login == "" {
		created.Login = login
	}
	if created.Commit != review.CommitID {
		return nil, fail("github", "GitHub review commit does not match the reviewed head")
	}
	if !validNodeID(created.NodeID) {
		return nil, fail("github", "GitHub review identity is invalid")
	}
	if created.State != pendingState {
		return nil, fail("github", "GitHub did not create a pending review")
	}
	for _, comment := range review.FileComments {
		if err := pauseGitHubWrites(ctx); err != nil {
			return nil, err
		}
		if err := p.addFileThread(ctx, created.NodeID, comment); err != nil {
			return nil, err
		}
	}
	itemPath, err := p.reviewItemPath(owner, repo, pull, created.ID)
	if err != nil {
		return nil, err
	}
	eventPayload, err := json.Marshal(map[string]string{"event": review.Event})
	if err != nil {
		return nil, fail("github", "GitHub review request could not be encoded")
	}
	if err := pauseGitHubWrites(ctx); err != nil {
		return nil, err
	}
	submitted, err := p.postReview(ctx, itemPath+"/events", eventPayload)
	if err != nil {
		return nil, err
	}
	if submitted.Login != "" && submitted.Login != login {
		return nil, fail("github", "GitHub review was not created by the configured publisher")
	}
	if submitted.Login == "" {
		submitted.Login = login
	}
	if submitted.Commit != review.CommitID {
		return nil, fail("github", "GitHub review commit does not match the reviewed head")
	}
	if strings.EqualFold(submitted.State, pendingState) {
		return nil, fail("github", "GitHub review submission did not complete")
	}
	if submitted.ID != created.ID {
		return nil, fail("github", "GitHub review identity is invalid")
	}
	return submitted.publication(), nil
}

func (p *GitHubPublisher) verifyFileCommentBlobs(ctx context.Context, owner, repo string, comments []FileComment) error {
	type blobKey struct {
		commit string
		path   string
	}
	counts := make(map[blobKey]int, len(comments))
	for _, comment := range comments {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !validCommit(comment.Commit) || comment.Path == "" || comment.Line < 1 {
			return fail("github", "file comment location is invalid")
		}
		key := blobKey{commit: comment.Commit, path: comment.Path}
		n, ok := counts[key]
		if !ok {
			var err error
			n, err = p.fileBlobLineCount(ctx, owner, repo, comment.Commit, comment.Path)
			if err != nil {
				return err
			}
			counts[key] = n
		}
		if comment.Line > n {
			return fail("github", "file comment location is invalid")
		}
	}
	return nil
}

func (p *GitHubPublisher) fileBlobLineCount(ctx context.Context, owner, repo, commit, path string) (int, error) {
	apiPath, err := p.contentsPath(owner, repo, commit, path)
	if err != nil {
		return 0, err
	}
	status, body, err := p.Client.Get(ctx, apiPath)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if status == 401 || status == 403 {
			return 0, fail("github", "GitHub authentication is required")
		}
		if status == 404 {
			return 0, fail("github", "file comment location is invalid")
		}
		return 0, fail("github", "file comment blob could not be read")
	}
	// Contents JSON includes base64 expansion and line wrapping.
	if len(body) > 2*maxFileBlobBytes {
		return 0, fail("github", "file comment blob could not be read")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '[' {
		return 0, fail("github", "file comment location is invalid")
	}
	var parsed struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     *int64 `json:"size"`
	}
	if json.Unmarshal(trimmed, &parsed) != nil {
		return 0, fail("github", "file comment blob could not be read")
	}
	if parsed.Type != "file" {
		return 0, fail("github", "file comment location is invalid")
	}
	if parsed.Size == nil || *parsed.Size < 0 || *parsed.Size > maxFileBlobBytes || parsed.Encoding != "base64" {
		return 0, fail("github", "file comment blob could not be read")
	}
	decoded, err := base64.StdEncoding.DecodeString(parsed.Content)
	if err != nil || int64(len(decoded)) != *parsed.Size {
		return 0, fail("github", "file comment blob could not be read")
	}
	return blobLineCount(decoded), nil
}

func (p *GitHubPublisher) contentsPath(owner, repo, commit, path string) (string, error) {
	if owner == "" || repo == "" || strings.Contains(owner, "/") || strings.Contains(repo, "/") {
		return "", fail("github", "GitHub review path is invalid")
	}
	if !validCommit(commit) || artifacts.ValidRelativePath(path) != nil {
		return "", fail("github", "file comment location is invalid")
	}
	return fmt.Sprintf("repos/%s/%s/contents/%s?ref=%s", owner, repo, escapeBlobPath(path), commit), nil
}

func blobLineCount(content []byte) int {
	if len(content) == 0 {
		return 0
	}
	n := bytes.Count(content, []byte{'\n'})
	if content[len(content)-1] != '\n' {
		n++
	}
	return n
}

type pendingReviewPayload struct {
	CommitID string          `json:"commit_id"`
	Body     string          `json:"body"`
	Comments []ReviewComment `json:"comments"`
}

type reviewScan struct {
	submitted *postgres.Publication
	pending   *listedReview
}

func (p *GitHubPublisher) scanOwnReviews(ctx context.Context, owner, repo string, pull int, login, marker, head string) (reviewScan, error) {
	reviews, err := p.listReviews(ctx, owner, repo, pull)
	if err != nil {
		return reviewScan{}, err
	}
	var submitted *postgres.Publication
	var pending *listedReview
	var unrelatedPending int64
	for _, review := range reviews {
		if review.UserLogin != login {
			continue
		}
		isPending := strings.EqualFold(review.State, pendingState) || review.SubmittedAt == ""
		if !HasExactMarker(review.Body, marker) {
			if isPending {
				unrelatedPending = review.ID
			}
			continue
		}
		if isPending {
			if !strings.EqualFold(review.State, pendingState) || review.SubmittedAt != "" {
				return reviewScan{}, fail("github", "GitHub pending review state is ambiguous")
			}
			if review.CommitID != head {
				return reviewScan{}, fail("github", "GitHub pending review commit does not match the reviewed head")
			}
			if pending != nil {
				return reviewScan{}, fail("github", "GitHub review marker matched more than one pending review")
			}
			match := review
			pending = &match
			continue
		}
		if submitted != nil {
			return reviewScan{}, fail("github", "GitHub review marker matched more than one review")
		}
		submitted = &postgres.Publication{
			ReviewID: review.ID,
			URL:      review.HTMLURL,
			Commit:   review.CommitID,
			Login:    review.UserLogin,
		}
	}
	if submitted != nil {
		return reviewScan{submitted: submitted}, nil
	}
	if pending != nil && unrelatedPending != 0 {
		return reviewScan{}, fail("github", "GitHub pending review state is ambiguous")
	}
	if pending == nil && unrelatedPending != 0 {
		return reviewScan{}, fail("github", fmt.Sprintf("unrelated unpublished review %d blocks publication; inspect that draft before retrying", unrelatedPending))
	}
	return reviewScan{pending: pending}, nil
}

// GitHub recommends at least one second between mutative requests. This pause
// is inside the existing finalization deadline and never retries a mutation.
func pauseGitHubWrites(ctx context.Context) error {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *GitHubPublisher) deleteMatchingPending(ctx context.Context, owner, repo string, pull int, login, marker, head string, review listedReview) error {
	if review.UserLogin != login || !strings.EqualFold(review.State, pendingState) || review.SubmittedAt != "" {
		return fail("github", "GitHub pending review is not eligible for replacement")
	}
	if !HasExactMarker(review.Body, marker) || review.CommitID != head {
		return fail("github", "GitHub pending review is not eligible for replacement")
	}
	path, err := p.reviewItemPath(owner, repo, pull, review.ID)
	if err != nil {
		return err
	}
	status, body, err := p.Client.Delete(ctx, path)
	if err != nil {
		diag := githubcli.ParseDiagnostic(status, body)
		if status == 401 {
			return fail("github", "GitHub authentication is required")
		}
		if status == 403 || status == 422 {
			return fail("github", diag.Error())
		}
		return fail("github", "GitHub pending review could not be replaced")
	}
	return nil
}

func (p *GitHubPublisher) addFileThread(ctx context.Context, reviewNodeID string, comment FileComment) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	payload, err := json.Marshal(map[string]any{
		"query": addFileThreadQuery,
		"variables": map[string]any{
			"input": map[string]any{
				"pullRequestReviewId": reviewNodeID,
				"path":                comment.Path,
				"body":                comment.Body,
				"subjectType":         "FILE",
			},
		},
	})
	if err != nil {
		return fail("github", "GitHub review request could not be encoded")
	}
	body, err := p.Client.GraphQL(ctx, payload)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(err.Error(), "GitHub authentication is required") {
			return fail("github", "GitHub authentication is required")
		}
		msg := err.Error()
		if msg == "" || msg == "GitHub GraphQL request failed" {
			return fail("github", "GitHub file comment could not be created")
		}
		return fail("github", msg)
	}
	var parsed struct {
		Data struct {
			AddPullRequestReviewThread *struct {
				Thread *struct {
					ID string `json:"id"`
				} `json:"thread"`
			} `json:"addPullRequestReviewThread"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return fail("github", "GitHub file comment response was not valid JSON")
	}
	if parsed.Data.AddPullRequestReviewThread == nil || parsed.Data.AddPullRequestReviewThread.Thread == nil || !validNodeID(parsed.Data.AddPullRequestReviewThread.Thread.ID) {
		return fail("github", "GitHub file comment could not be created")
	}
	return nil
}

func (p *GitHubPublisher) postReview(ctx context.Context, path string, payload []byte) (*createdReview, error) {
	status, body, err := p.Client.Post(ctx, path, payload)
	if err != nil {
		diag := githubcli.ParseDiagnostic(status, body)
		if status == 401 {
			return nil, fail("github", "GitHub authentication is required")
		}
		if status == 403 || status == 422 {
			return nil, fail("github", diag.Error())
		}
		return nil, fail("github", "GitHub review creation failed")
	}
	return parseCreatedReview(body)
}

type createdReview struct {
	ID     int64
	NodeID string
	URL    string
	Commit string
	Login  string
	State  string
}

func (c createdReview) publication() *postgres.Publication {
	return &postgres.Publication{
		ReviewID: c.ID,
		URL:      c.URL,
		Commit:   c.Commit,
		Login:    c.Login,
	}
}

func parseCreatedReview(body []byte) (*createdReview, error) {
	var parsed struct {
		ID       json.Number `json:"id"`
		NodeID   string      `json:"node_id"`
		HTMLURL  string      `json:"html_url"`
		State    string      `json:"state"`
		CommitID *string     `json:"commit_id"`
		User     *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fail("github", "GitHub review response was not valid JSON")
	}
	id, err := parsed.ID.Int64()
	if err != nil || id < 1 {
		return nil, fail("github", "GitHub review identity is invalid")
	}
	if !validPublicationURL(parsed.HTMLURL) {
		return nil, fail("github", "GitHub review URL is missing")
	}
	commit := ""
	if parsed.CommitID != nil {
		commit = strings.TrimSpace(*parsed.CommitID)
	}
	if !validCommit(commit) {
		return nil, fail("github", "GitHub review commit is missing")
	}
	login := ""
	if parsed.User != nil {
		login = parsed.User.Login
	}
	return &createdReview{
		ID:     id,
		NodeID: parsed.NodeID,
		URL:    parsed.HTMLURL,
		Commit: commit,
		Login:  login,
		State:  parsed.State,
	}, nil
}

func lastMarkerLine(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return ""
	}
	lines := strings.Split(body, "\n")
	marker := lines[len(lines)-1]
	const prefix = `<!-- mar-review run="`
	const suffix = `" -->`
	if !strings.HasPrefix(marker, prefix) || !strings.HasSuffix(marker, suffix) {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimPrefix(marker, prefix), suffix)
	if id == "" || strings.IndexFunc(id, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) >= 0 {
		return ""
	}
	return marker
}

func validNodeID(id string) bool {
	if id == "" || len(id) > 256 || strings.ContainsAny(id, " \t\r\n") {
		return false
	}
	return utf8.ValidString(id)
}
