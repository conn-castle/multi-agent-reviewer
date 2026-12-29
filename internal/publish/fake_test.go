package publish

import (
	"context"
	"fmt"
	"sync"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

// MemoryDB is an in-memory Database used by tests.
type MemoryDB struct {
	publication sync.Mutex
	mu          sync.Mutex
	Runs        map[string]postgres.RunRow
	Attempts    map[string]postgres.AttemptRow
	FailCommit  bool
	RecordCalls int
}

// NewMemoryDB returns an empty in-memory history store.
func NewMemoryDB() *MemoryDB {
	return &MemoryDB{
		Runs:     map[string]postgres.RunRow{},
		Attempts: map[string]postgres.AttemptRow{},
	}
}

func attemptKey(row postgres.AttemptRow) string {
	return row.RunID + "/" + row.Scope + "/" + row.Stage + "/" + row.AttemptID
}

// ExistingPublication implements Database.
func (db *MemoryDB) ExistingPublication(_ context.Context, runID string) (*postgres.Publication, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	row, ok := db.Runs[runID]
	if !ok || row.GitHubReviewID == nil {
		return nil, nil
	}
	return &postgres.Publication{
		ReviewID: *row.GitHubReviewID,
		URL:      row.GitHubReviewURL,
		Commit:   row.GitHubReviewCommit,
		Login:    row.PublisherLogin,
	}, nil
}

// Record implements Database.
func (db *MemoryDB) Record(ctx context.Context, rec postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.RecordCalls++
	// Nothing is applied until every check passes, as with a rolled-back COMMIT.
	if beforeCommit != nil {
		if err := beforeCommit(ctx); err != nil {
			return postgres.RecordedPublication{}, err
		}
	}
	if db.FailCommit {
		return postgres.RecordedPublication{}, fmt.Errorf("database transaction could not commit")
	}
	if existing, ok := db.Runs[rec.Run.RunID]; ok {
		if !sameMemoryRunIdentity(existing, rec.Run) {
			return postgres.RecordedPublication{}, fmt.Errorf("review run %s already exists with a different identity", rec.Run.RunID)
		}
		if existing.GitHubReviewID != nil {
			if rec.Run.GitHubReviewID != nil && *rec.Run.GitHubReviewID != *existing.GitHubReviewID {
				return postgres.RecordedPublication{}, fmt.Errorf("review run already has a different GitHub identity")
			}
			rec.Run.GitHubReviewID = existing.GitHubReviewID
			rec.Run.GitHubReviewURL = existing.GitHubReviewURL
			rec.Run.GitHubReviewCommit = existing.GitHubReviewCommit
			rec.Run.PublisherLogin = existing.PublisherLogin
			rec.Run.PublishCompletedAt = existing.PublishCompletedAt
		}
	}
	for _, attempt := range rec.Attempts {
		key := attemptKey(attempt)
		if existing, ok := db.Attempts[key]; ok {
			if existing.Outcome != attempt.Outcome || existing.Classification != attempt.Classification || existing.ManifestSHA256 != attempt.ManifestSHA256 {
				return postgres.RecordedPublication{}, fmt.Errorf("stage attempt %s already exists with a different identity", attempt.AttemptID)
			}
			continue
		}
		db.Attempts[key] = attempt
	}
	db.Runs[rec.Run.RunID] = rec.Run
	recorded := postgres.RecordedPublication{FinalizedAt: rec.Run.PublishCompletedAt}
	if rec.Run.GitHubReviewID != nil {
		recorded.Publication = &postgres.Publication{
			ReviewID: *rec.Run.GitHubReviewID, URL: rec.Run.GitHubReviewURL,
			Commit: rec.Run.GitHubReviewCommit, Login: rec.Run.PublisherLogin,
		}
	}
	return recorded, nil
}

func sameMemoryRunIdentity(a, b postgres.RunRow) bool {
	if a.RunID != b.RunID || a.RepositoryOwner != b.RepositoryOwner || a.RepositoryName != b.RepositoryName ||
		a.RepositoryID != b.RepositoryID || a.PullRequest != b.PullRequest || a.BaseCommit != b.BaseCommit ||
		a.HeadCommit != b.HeadCommit || a.MergeBaseCommit != b.MergeBaseCommit ||
		a.RunManifestSHA256 != b.RunManifestSHA256 || a.RunManifestSize != b.RunManifestSize {
		return false
	}
	aReviewers, bReviewers := a.SelectedReviewers, b.SelectedReviewers
	if len(aReviewers) != len(bReviewers) {
		return false
	}
	for i := range aReviewers {
		if aReviewers[i] != bReviewers[i] {
			return false
		}
	}
	return true
}

// FakePublisher is an in-memory GitHub publisher for tests.
type FakePublisher struct {
	mu           sync.Mutex
	Login        string
	Reviews      []storedReview
	Identities   int
	Creates      int
	LastCreate   ReviewRequest
	CreateErr    error
	FindErr      error
	NextID       int64
	CreateCommit string
}

type storedReview struct {
	ID      int64
	Body    string
	State   string
	URL     string
	Commit  string
	Login   string
	Pending bool
}

// Identity implements Publisher.
func (p *FakePublisher) Identity(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Identities++
	if p.Login == "" {
		return "", fail("github", "GitHub publisher identity could not be verified")
	}
	return p.Login, nil
}

// FindMarker implements Publisher.
func (p *FakePublisher) FindMarker(_ context.Context, _, _ string, _ int, marker string) (*postgres.Publication, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.FindErr != nil {
		return nil, p.FindErr
	}
	var found *postgres.Publication
	for _, review := range p.Reviews {
		if review.Login != p.Login || review.Pending {
			continue
		}
		if !HasExactMarker(review.Body, marker) {
			continue
		}
		if found != nil {
			return nil, fail("github", "GitHub review marker matched more than one review")
		}
		match := postgres.Publication{ReviewID: review.ID, URL: review.URL, Commit: review.Commit, Login: review.Login}
		found = &match
	}
	return found, nil
}

// Create implements Publisher.
func (p *FakePublisher) Create(ctx context.Context, _, _ string, _ int, review ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.CreateErr != nil {
		return nil, p.CreateErr
	}
	p.Creates++
	p.LastCreate = review
	if p.NextID == 0 {
		p.NextID = 1000
	}
	p.NextID++
	id := p.NextID
	url := fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", id)
	commit := review.CommitID
	if p.CreateCommit != "" {
		commit = p.CreateCommit
	}
	p.Reviews = append(p.Reviews, storedReview{
		ID:     id,
		Body:   review.Body,
		State:  review.Event,
		URL:    url,
		Commit: commit,
		Login:  p.Login,
	})
	return &postgres.Publication{ReviewID: id, URL: url, Commit: commit, Login: p.Login}, nil
}

// AddReview installs a pre-existing review for marker lookup tests.
func (p *FakePublisher) AddReview(body, login, state, commit string, id int64, pending bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Reviews = append(p.Reviews, storedReview{
		ID:      id,
		Body:    body,
		State:   state,
		URL:     fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", id),
		Commit:  commit,
		Login:   login,
		Pending: pending,
	})
}

func (db *MemoryDB) LockPublication(context.Context, string) (func(), error) {
	db.publication.Lock()
	return db.publication.Unlock, nil
}
