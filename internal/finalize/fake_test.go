package finalize

import (
	"context"
	"fmt"
	"sync"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

// MemoryDB is an in-memory Database used by tests.
type MemoryDB struct {
	mu         sync.Mutex
	Runs       map[string]postgres.RunRow
	Attempts   map[string]postgres.AttemptRow
	Providers  map[string]postgres.ProviderRow
	FailCommit bool
}

// NewMemoryDB returns an empty in-memory history store.
func NewMemoryDB() *MemoryDB {
	return &MemoryDB{
		Runs:      map[string]postgres.RunRow{},
		Attempts:  map[string]postgres.AttemptRow{},
		Providers: map[string]postgres.ProviderRow{},
	}
}

func attemptKey(row postgres.AttemptRow) string {
	return row.RunID + "/" + row.Provider + "/" + row.Stage + "/" + row.AttemptID
}

func providerKey(runID, provider string) string {
	return runID + "/" + provider
}

// ExistingPublication implements Database.
func (db *MemoryDB) ExistingPublication(_ context.Context, runID, provider string) (*postgres.Publication, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	row, ok := db.Providers[providerKey(runID, provider)]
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
func (db *MemoryDB) Record(_ context.Context, rec postgres.Record) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.FailCommit {
		return fmt.Errorf("database transaction could not commit")
	}
	if existing, ok := db.Runs[rec.Run.RunID]; ok {
		if !sameMemoryRun(existing, rec.Run) {
			return fmt.Errorf("review run %s already exists with a different identity", rec.Run.RunID)
		}
	} else {
		db.Runs[rec.Run.RunID] = rec.Run
	}
	for _, attempt := range rec.Attempts {
		key := attemptKey(attempt)
		if existing, ok := db.Attempts[key]; ok {
			if existing.Outcome != attempt.Outcome || existing.Classification != attempt.Classification || existing.ManifestSHA256 != attempt.ManifestSHA256 {
				return fmt.Errorf("stage attempt %s already exists with a different identity", attempt.AttemptID)
			}
			continue
		}
		db.Attempts[key] = attempt
	}
	key := providerKey(rec.Provider.RunID, rec.Provider.Provider)
	if existing, ok := db.Providers[key]; ok {
		if existing.ReviewedCommit != rec.Provider.ReviewedCommit {
			return fmt.Errorf("provider review already exists with a different reviewed commit")
		}
		if existing.GitHubReviewID != nil {
			if rec.Provider.GitHubReviewID != nil && *rec.Provider.GitHubReviewID != *existing.GitHubReviewID {
				return fmt.Errorf("provider review already has a different GitHub identity")
			}
			rec.Provider.GitHubReviewID = existing.GitHubReviewID
			rec.Provider.GitHubReviewURL = existing.GitHubReviewURL
			rec.Provider.GitHubReviewCommit = existing.GitHubReviewCommit
			rec.Provider.PublisherLogin = existing.PublisherLogin
		}
	}
	db.Providers[key] = rec.Provider
	return nil
}

func sameMemoryRun(a, b postgres.RunRow) bool {
	if a.RunID != b.RunID || a.RepositoryOwner != b.RepositoryOwner || a.RepositoryName != b.RepositoryName ||
		a.RepositoryID != b.RepositoryID || a.PullRequest != b.PullRequest || a.BaseCommit != b.BaseCommit ||
		a.HeadCommit != b.HeadCommit || a.MergeBaseCommit != b.MergeBaseCommit ||
		a.RunManifestSHA256 != b.RunManifestSHA256 || a.RunManifestSize != b.RunManifestSize {
		return false
	}
	if len(a.SelectedProviders) != len(b.SelectedProviders) {
		return false
	}
	for i := range a.SelectedProviders {
		if a.SelectedProviders[i] != b.SelectedProviders[i] {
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
func (p *FakePublisher) Create(_ context.Context, _, _ string, _ int, review ReviewRequest) (*postgres.Publication, error) {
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
