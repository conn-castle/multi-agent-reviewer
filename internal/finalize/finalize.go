package finalize

import (
	"context"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

// DefaultTimeout bounds one finalization attempt, including S3 verification,
// optional GitHub publication, and the PostgreSQL write.
const DefaultTimeout = 2 * time.Minute

// Database records immutable run history and GitHub publication identities.
type Database interface {
	ExistingPublication(ctx context.Context, runID, provider string) (*postgres.Publication, error)
	Record(ctx context.Context, rec postgres.Record) error
}

// Deps are the injected store, database, and publisher boundaries.
type Deps struct {
	Store       artifacts.Store
	DB          Database
	Publisher   Publisher
	Now         func() time.Time
	AfterGitHub func() error
}

func (d Deps) defaults() Deps {
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	return d
}

// Result is one successful finalization of a provider branch.
type Result struct {
	RunID          string
	Provider       string
	Outcome        string
	Classification string
	Publication    *postgres.Publication
	Reused         bool
	Created        bool
	Rendered       *ReviewRequest
}

// Run verifies S3 evidence, publishes a successful review, and records history.
func Run(ctx context.Context, req Request, deps Deps) (Result, error) {
	deps = deps.defaults()
	if err := ValidateRequest(req); err != nil {
		return Result{}, err
	}
	if deps.Store == nil || deps.DB == nil {
		return Result{}, fail("request", "finalizer dependencies are missing")
	}
	if !publicationReserveOK() {
		return Result{}, fail("render", "publication marker reserve is insufficient")
	}
	verified, err := verify(ctx, req, deps.Store)
	if err != nil {
		return Result{}, err
	}
	result := Result{
		RunID:          req.RunID,
		Provider:       req.Provider,
		Outcome:        terminalOutcome(verified),
		Classification: terminalClassification(verified),
	}
	var publication *postgres.Publication
	if verified.Publishable {
		if deps.Publisher == nil || verified.Review == nil {
			return Result{}, fail("request", "publisher is required for a successful review")
		}
		login, err := deps.Publisher.Identity(ctx)
		if err != nil {
			return Result{}, err
		}
		rendered, err := Render(req.RunID, req.Provider, verified.Run.HeadCommit, *verified.Review)
		if err != nil {
			return Result{}, err
		}
		result.Rendered = &rendered
		existing, err := deps.DB.ExistingPublication(ctx, req.RunID, req.Provider)
		if err != nil {
			return Result{}, err
		}
		if existing != nil {
			if err := requirePublication(existing, verified.Run.HeadCommit, login); err != nil {
				return Result{}, err
			}
			publication = existing
			result.Reused = true
		} else {
			found, err := deps.Publisher.FindMarker(ctx, verified.Run.Repository.Owner, verified.Run.Repository.Name, verified.Run.PullRequest, MarkerLine(req.RunID, req.Provider))
			if err != nil {
				return Result{}, err
			}
			if found != nil {
				if err := requirePublication(found, verified.Run.HeadCommit, login); err != nil {
					return Result{}, err
				}
				publication = found
				result.Reused = true
			} else {
				created, err := deps.Publisher.Create(ctx, verified.Run.Repository.Owner, verified.Run.Repository.Name, verified.Run.PullRequest, rendered)
				if err != nil {
					return Result{}, err
				}
				if err := requirePublication(created, verified.Run.HeadCommit, login); err != nil {
					return Result{}, err
				}
				publication = created
				result.Created = true
			}
			if deps.AfterGitHub != nil {
				if err := deps.AfterGitHub(); err != nil {
					return Result{}, err
				}
			}
		}
		result.Publication = publication
	}
	rec, err := buildRecord(req, verified, publication, deps.Now())
	if err != nil {
		return Result{}, err
	}
	if err := deps.DB.Record(ctx, rec); err != nil {
		return Result{}, fail("database", err.Error())
	}
	return result, nil
}

func terminalOutcome(v verified) string {
	if v.Normalization != nil {
		return v.Normalization.Outcome
	}
	return v.Provider.Outcome
}

func terminalClassification(v verified) string {
	if v.Normalization != nil {
		return v.Normalization.Classification
	}
	return v.Provider.Classification
}

func buildRecord(req Request, v verified, pub *postgres.Publication, now time.Time) (postgres.Record, error) {
	preparedAt, err := time.Parse(time.RFC3339, v.Run.PreparedAt)
	if err != nil {
		return postgres.Record{}, fail("verify", "run manifest timestamp is invalid")
	}
	rec := postgres.Record{
		Run: postgres.RunRow{
			RunID:             v.Run.RunID,
			RepositoryOwner:   v.Run.Repository.Owner,
			RepositoryName:    v.Run.Repository.Name,
			RepositoryID:      v.Run.Repository.ID,
			PullRequest:       int64(v.Run.PullRequest),
			BaseCommit:        v.Run.BaseCommit,
			HeadCommit:        v.Run.HeadCommit,
			MergeBaseCommit:   v.Run.MergeBaseCommit,
			SelectedProviders: append([]string(nil), v.Run.SelectedProviders...),
			PreparedAt:        preparedAt.UTC(),
			RunManifestPath:   req.RunManifest.Path,
			RunManifestSize:   req.RunManifest.SizeBytes,
			RunManifestSHA256: req.RunManifest.SHA256,
		},
	}
	providerAttempt, err := attemptRow(req.RunID, req.Provider, "provider", v.Provider.ProviderAttemptID, v.Provider.Outcome, v.Provider.Classification, v.Provider.Model, v.Provider.Reasoning, v.Provider.StartedAt, v.Provider.CompletedAt, v.Provider.ElapsedMS, req.ProviderAttempt, retainedMeta(v.Provider.NativeOutput), discardedMeta(v.Provider.DiscardedNativeOutput))
	if err != nil {
		return postgres.Record{}, err
	}
	rec.Attempts = append(rec.Attempts, providerAttempt)
	provider := postgres.ProviderRow{
		RunID:                  req.RunID,
		Provider:               req.Provider,
		ProviderAttemptID:      v.Provider.ProviderAttemptID,
		ProviderOutcome:        v.Provider.Outcome,
		ProviderClassification: v.Provider.Classification,
		ReviewedCommit:         v.Run.HeadCommit,
		FinalizedAt:            now.UTC(),
	}
	if v.Normalization != nil {
		normAttempt, err := attemptRow(req.RunID, req.Provider, "normalization", v.Normalization.NormalizationAttemptID, v.Normalization.Outcome, v.Normalization.Classification, v.Normalization.Model, v.Normalization.Reasoning, v.Normalization.StartedAt, v.Normalization.CompletedAt, v.Normalization.ElapsedMS, *req.NormalizationAttempt, retainedMeta(v.Normalization.NormalizedOutput), discardedMeta(v.Normalization.DiscardedNormalizedOutput))
		if err != nil {
			return postgres.Record{}, err
		}
		rec.Attempts = append(rec.Attempts, normAttempt)
		provider.NormalizationAttemptID = v.Normalization.NormalizationAttemptID
		provider.NormalizationOutcome = v.Normalization.Outcome
		provider.NormalizationClassification = v.Normalization.Classification
	}
	if pub != nil {
		id := pub.ReviewID
		provider.GitHubReviewID = &id
		provider.GitHubReviewURL = pub.URL
		provider.GitHubReviewCommit = pub.Commit
		provider.PublisherLogin = pub.Login
	}
	rec.Provider = provider
	return rec, nil
}

func attemptRow(runID, provider, stage, attemptID, outcome, classification, model, reasoning, started, completed string, elapsed int64, ident manifests.ObjectIdentity, retained retained, discarded discarded) (postgres.AttemptRow, error) {
	startTime, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return postgres.AttemptRow{}, fail("verify", "attempt timestamps are invalid")
	}
	endTime, err := time.Parse(time.RFC3339, completed)
	if err != nil {
		return postgres.AttemptRow{}, fail("verify", "attempt timestamps are invalid")
	}
	return postgres.AttemptRow{
		RunID:           runID,
		Provider:        provider,
		Stage:           stage,
		AttemptID:       attemptID,
		Outcome:         outcome,
		Classification:  classification,
		Model:           model,
		Reasoning:       reasoning,
		StartedAt:       startTime.UTC(),
		CompletedAt:     endTime.UTC(),
		ElapsedMS:       elapsed,
		ManifestPath:    ident.Path,
		ManifestSize:    ident.SizeBytes,
		ManifestSHA256:  ident.SHA256,
		RetainedPath:    retained.Path,
		RetainedSize:    retained.Size,
		RetainedSHA256:  retained.SHA256,
		DiscardedSHA256: discarded.SHA256,
		DiscardedReason: discarded.Reason,
	}, nil
}

type retained struct {
	Path   string
	Size   *int64
	SHA256 string
}

type discarded struct {
	SHA256 string
	Reason string
}

func retainedMeta(obj *manifests.RetainedObject) retained {
	if obj == nil {
		return retained{}
	}
	size := obj.SizeBytes
	return retained{Path: obj.Path, Size: &size, SHA256: obj.SHA256}
}

func discardedMeta(obj *manifests.DiscardedObject) discarded {
	if obj == nil {
		return discarded{}
	}
	return discarded{SHA256: obj.SHA256, Reason: obj.Reason}
}

func requirePublication(pub *postgres.Publication, headCommit, login string) error {
	if pub == nil {
		return fail("github", "GitHub review identity is missing")
	}
	if pub.ReviewID < 1 {
		return fail("github", "GitHub review identity is invalid")
	}
	if !validPublicationURL(pub.URL) {
		return fail("github", "GitHub review URL is missing")
	}
	if pub.Login == "" || pub.Login != login {
		return fail("github", "GitHub review was not created by the configured publisher")
	}
	if !validCommit(pub.Commit) || pub.Commit != headCommit {
		return fail("github", "GitHub review commit does not match the reviewed head")
	}
	return nil
}

func validPublicationURL(url string) bool {
	return strings.HasPrefix(url, "https://") && !strings.ContainsAny(url, " \t\r\n")
}
