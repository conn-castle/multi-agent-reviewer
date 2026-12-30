package publish

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// DefaultTimeout bounds one publication attempt, including S3 verification,
// optional GitHub publication, and the PostgreSQL write.
const DefaultTimeout = 2 * time.Minute

// Database records immutable run history and GitHub publication identities.
type Database interface {
	LockPublication(context.Context, string) (func(), error)
	ExistingPublication(ctx context.Context, runID string) (*postgres.Publication, error)
	// Record returns the stored values after COMMIT. It calls beforeCommit
	// immediately before COMMIT and rolls back if it fails, returning its error unchanged.
	Record(ctx context.Context, rec postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error)
}

// Deps are the injected store, database, and publisher boundaries.
type Deps struct {
	Store     artifacts.Store
	DB        Database
	Publisher Publisher
	// AuthenticatePublisher obtains credentials only for a verified, publishable review.
	AuthenticatePublisher func(ctx context.Context, owner, repo string) error
	Now                   func() time.Time
	AfterGitHub           func() error
	FixturePublication    bool
	// AuthorizeWrite is the review's lifecycle write check
	// (maintenance.Store.AuthorizeWrite). It runs immediately before the
	// GitHub publication and inside the history transaction immediately
	// before COMMIT; neither passes through the AWS SDK's check. Nil only
	// where no lifecycle is configured.
	AuthorizeWrite func(context.Context) error
}

func (d Deps) defaults() Deps {
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	return d
}

// Result holds the facts available when a publication attempt returns.
type Result struct {
	RunID          string
	Outcome        string
	Classification string
	Publication    *postgres.Publication
	Reused         bool
	// Created reports that GitHub accepted this run's review POST. On a
	// failed run it stays true when the response could not be verified;
	// Publication then holds only the fields that could be read.
	Created                        bool
	Rendered                       *ReviewRequest
	SourceFindings, InlineComments *int
	HistoryRunID                   string
	// Recorded holds the database values once HistoryRunID confirms the commit.
	Recorded postgres.RecordedPublication
	// FidelityWarnings counts verified advisory warnings. They never change
	// the outcome or the published review.
	FidelityWarnings int
}

// Run verifies S3 evidence, publishes one review, and records history.
func Run(ctx context.Context, req Request, deps Deps) (result Result, retErr error) {
	historyRecorded := false
	defer func() {
		if retErr == nil {
			return
		}
		var reviewID int64
		if result.Publication != nil {
			reviewID = result.Publication.ReviewID
		}
		var phase string
		var failed *Error
		if errors.As(retErr, &failed) {
			phase = failed.Phase
		}
		deadline := ""
		switch ctx.Err() {
		case context.DeadlineExceeded:
			deadline = "stage_deadline"
		case context.Canceled:
			deadline = "task_canceled"
		}
		attrs := []any{"run_id", req.RunID,
			"review_classification", result.Classification, "failed", retErr != nil, "phase", phase, "failure", reviewer.FailureMessage(retErr),
			"publication_created", result.Created, "publication_reused", result.Reused, "review_id", reviewID,
			"fidelity_warnings", result.FidelityWarnings,
			"history_recorded", historyRecorded, "deadline", deadline}
		attrs = append(attrs, failureCategories(retErr)...)
		slog.ErrorContext(ctx, "finalization_completed", attrs...)
	}()
	deps = deps.defaults()
	if err := ValidateRequest(req); err != nil {
		return Result{}, err
	}
	ctx = logctx.With(ctx, logctx.RunID, req.RunID)
	if id := consolidationAttemptID(req); id != "" {
		ctx = logctx.With(ctx, "normalization_attempt_id", id)
	}
	if deps.Store == nil || deps.DB == nil {
		return Result{}, fail("request", "publish dependencies are missing")
	}
	if !publicationReserveOK() {
		return Result{}, fail("render", "publication marker reserve is insufficient")
	}
	phase := telemetry.StartPhase(ctx, "database_publication_lock")
	unlock, err := deps.DB.LockPublication(ctx, req.RunID)
	phase(err)
	if err != nil {
		return Result{}, failCause("database", "publication lock failed", err)
	}
	defer func() {
		released := telemetry.LogPhase(ctx, "release_publication_lock")
		unlock()
		released(nil)
	}()
	logctx.Phase(ctx, "verify_finalization_artifacts")
	phase = telemetry.StartPhase(ctx, "verify_artifacts")
	verified, err := verify(ctx, req, deps.Store)
	phase(err)
	if err != nil {
		return Result{}, err
	}
	result = Result{
		RunID:            req.RunID,
		Outcome:          terminalOutcome(verified),
		Classification:   terminalClassification(verified),
		FidelityWarnings: len(verified.Warnings),
		SourceFindings:   verified.SourceFindings,
	}
	if verified.Review != nil {
		count := len(verified.Review.InlineComments)
		result.InlineComments = &count
	}
	var publication *postgres.Publication
	if verified.Publishable {
		if deps.Publisher == nil || verified.Review == nil {
			return result, fail("request", "publisher is required for a successful review")
		}
		if deps.AuthenticatePublisher != nil {
			repo := verified.Run.Repository
			if err := deps.AuthenticatePublisher(ctx, repo.Owner, repo.Name); err != nil {
				return result, failCause("prepare_publisher", "GitHub publisher authentication failed", err)
			}
		}
		receipt := func(outcome string, publication *postgres.Publication) {
			if !deps.FixturePublication && publication != nil {
				attrs := []any{"operation", "publish_github_review", "outcome", outcome}
				if publication.ReviewID > 0 {
					attrs = append(attrs, "review_id", publication.ReviewID)
				}
				slog.InfoContext(ctx, "github_review_receipt", attrs...)
			}
		}
		if !deps.FixturePublication {
			logctx.Phase(ctx, "publish_github_review")
		}
		phase = telemetry.StartPhase(ctx, "github_publisher_identity")
		login, err := deps.Publisher.Identity(ctx)
		phase(err)
		if err != nil {
			return result, err
		}
		phase = telemetry.Start(ctx, "render_publication")
		rendered, err := RenderAttempt(req.RunID, verified.Run.HeadCommit, verified.Attribution, *verified.Review, verified.Run)
		phase(err)
		if err != nil {
			return result, err
		}
		result.Rendered = &rendered
		phase = telemetry.StartPhase(ctx, "database_publication_lookup")
		existing, err := deps.DB.ExistingPublication(ctx, req.RunID)
		phase(err)
		if err != nil {
			return result, failCause("database", "stored publication lookup failed", err)
		}
		if existing != nil {
			if err := requirePublication(existing, verified.Run.HeadCommit, login); err != nil {
				return result, err
			}
			publication = existing
			result.Publication = existing
			result.Reused = true
			receipt("reused", existing)
		} else {
			published, created, err := createOrReuseReview(ctx, deps, verified.Run, rendered, login)
			if created {
				receipt("created", published)
				// GitHub accepted the review even when its response then
				// failed verification; keep that fact for the summary.
				result.Publication = published
				result.Created = true
			}
			if err != nil {
				return result, err
			}
			publication = published
			if !created {
				result.Publication = published
				result.Reused = true
				receipt("reused", published)
			}
			if deps.AfterGitHub != nil {
				result.Publication = publication
				if err := deps.AfterGitHub(); err != nil {
					return result, err
				}
			}
		}
		result.Publication = publication
	}
	phase = telemetry.Start(ctx, "build_history_record")
	rec, err := buildRecord(req, verified, publication, deps.Now())
	phase(err)
	if err != nil {
		return result, err
	}
	phase = telemetry.StartPhase(ctx, "database_history_write")
	if ctx.Err() != nil {
		phase(context.Cause(ctx))
		return result, context.Cause(ctx)
	}
	// The lifecycle check runs inside the transaction, right before COMMIT, so
	// a review retired while its statements ran records nothing.
	check, refused, recordCheck := writeCheck(deps)
	logctx.Phase(ctx, "commit_review_history")
	recorded, err := deps.DB.Record(ctx, rec, check)
	recordCheck()
	if *refused != nil {
		phase(*refused)
		return result, *refused
	}
	phase(err)
	if err != nil {
		return result, failCause("database", "history write failed", err)
	}
	historyRecorded = true
	result.HistoryRunID = rec.Run.RunID
	result.Recorded = recorded
	return result, nil
}

// Stop replay attempts early enough to read back a lost response and record
// the review in PostgreSQL within the original task context.
const (
	reviewHistoryReserve = 5 * time.Second
	reviewLookupReserve  = 10 * time.Second
	reviewRecheckDelay   = 5 * time.Second
)

// createOrReuseReview runs under the publication lock. A replay requires two
// fresh, empty marker lookups, separated by a short visibility delay.
func createOrReuseReview(ctx context.Context, deps Deps, run prepare.Manifest, review ReviewRequest, login string) (*postgres.Publication, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	lookupDeadline := deadline.Add(-reviewHistoryReserve)
	lookupCtx, stopLookup := context.WithDeadline(ctx, lookupDeadline)
	defer stopLookup()
	postCtx, stopPost := context.WithDeadline(lookupCtx, lookupDeadline.Add(-reviewLookupReserve))
	defer stopPost()

	owner, repo, pull := run.Repository.Owner, run.Repository.Name, run.PullRequest
	marker := MarkerLine(run.RunID)
	lookup := func(readCtx context.Context) (*postgres.Publication, error) {
		finish := telemetry.StartPhase(readCtx, "github_marker_lookup")
		found, err := deps.Publisher.FindMarker(readCtx, owner, repo, pull, marker)
		if err == nil && found != nil {
			err = requirePublication(found, review.CommitID, login)
		}
		finish(err)
		return found, err
	}
	if found, err := lookup(ctx); found != nil || err != nil {
		return found, false, err
	}

	var postErr error
	for attempt := 1; ; attempt++ {
		writeCtx := ctx
		if attempt > 1 {
			if postCtx.Err() != nil {
				return nil, false, postErr
			}
			writeCtx = postCtx
		}
		finish := telemetry.StartPhase(writeCtx, "github_publication")
		check, refused, recordCheck := writeCheck(deps)
		created, err := deps.Publisher.Create(writeCtx, owner, repo, pull, review, check)
		recordCheck()
		if *refused != nil {
			finish(*refused)
			return nil, false, *refused
		}
		if err == nil {
			err = requirePublication(created, review.CommitID, login)
		}
		finish(err)
		request := reviewPostForReconciliation(err)
		if request == nil {
			// The deadline can expire before Create starts its next POST.
			if created == nil && attempt > 1 && postCtx.Err() != nil && errors.Is(err, context.Cause(postCtx)) {
				return nil, false, postErr
			}
			if attempt == 1 && ctx.Err() != nil && errors.Is(err, context.Cause(ctx)) {
				err = failCause("github", "GitHub review creation failed", err)
			}
			return created, created != nil, err
		}
		if attempt > 1 && postCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			// Keep the POST diagnostic without classifying the retry cutoff
			// as a deadline of the publication task.
			diagnostic := *request
			diagnostic.Cause = nil
			err = failCause("github", "GitHub review retry reached its time limit", &diagnostic)
		}
		postErr = err
		accepted := created != nil
		retryAt := time.Now().Add(request.RetryDelay())
		replay := !accepted && attempt < retry.Attempts &&
			waitBeforeReview(postCtx, max(time.Second<<(attempt-1), time.Until(retryAt)))
		if !replay {
			// A readback can still use the lookup reserve. Retry-After delays
			// a replay but cannot prevent the last readback of this POST.
			waitBeforeReview(postCtx, time.Until(retryAt))
		}
		readCtx := lookupCtx
		if lookupCtx.Err() != nil {
			// A first POST can run even when the reserves have elapsed.
			readCtx = ctx
		}
		found, lookupErr := lookup(readCtx)
		if found == nil && lookupErr == nil {
			waitCtx := readCtx
			if cutoff, _ := postCtx.Deadline(); replay && time.Until(cutoff) > reviewRecheckDelay {
				waitCtx = postCtx
			} else {
				replay = false
			}
			if waitBeforeReview(waitCtx, reviewRecheckDelay) {
				found, lookupErr = lookup(readCtx)
			} else {
				lookupErr = failCause("github", "GitHub review visibility recheck did not complete", context.Cause(waitCtx))
			}
		}
		if lookupErr != nil {
			return created, accepted, reviewReconciliationFailure(postErr, lookupErr)
		}
		if found != nil {
			if accepted && created.ReviewID > 0 && found.ReviewID != created.ReviewID {
				mismatch := fail("github", "marker review ID does not match the accepted POST review ID")
				return created, true, reviewReconciliationFailure(postErr, mismatch)
			}
			return found, accepted, nil
		}
		if !replay {
			return created, accepted, postErr
		}
	}
}

// waitBeforeReview returns false without waiting if the delay cannot fit.
func waitBeforeReview(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if delay <= 0 {
		return true
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func reviewPostForReconciliation(err error) *githubcli.RequestError {
	var request *githubcli.RequestError
	if !errors.As(err, &request) || request.Operation != "POST" || request.Transport == "response_validation" {
		return nil
	}
	switch status := request.Diagnostic.Status; {
	case status/100 == 2, status/100 == 5:
		return request
	case status != 0:
		return nil
	}
	switch request.Transport {
	case "timeout", "dns", "connection_reset", "connection_refused", "connection_closed", "tls":
		return request
	default:
		return nil
	}
}

// failureCategories returns the stable categories a failure carries beyond
// its phase: the database reason and SQLSTATE, and the GitHub reason slug.
// Each is present only when known.
func failureCategories(err error) []any {
	var attrs []any
	if reason := postgres.Reason(err); reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	if code := postgres.SQLState(err); code != "" {
		attrs = append(attrs, "sqlstate", code)
	}
	var request *githubcli.RequestError
	if errors.As(err, &request) && request.Diagnostic.Reason != "" {
		attrs = append(attrs, "github_reason", request.Diagnostic.Reason)
	}
	return attrs
}

func terminalOutcome(v verified) string {
	if v.Consolidation != nil {
		return v.Consolidation.Outcome
	}
	return "failed"
}

func terminalClassification(v verified) string {
	if v.Consolidation != nil {
		return v.Consolidation.Classification
	}
	if len(v.Providers) == 1 {
		return v.Providers[0].Classification
	}
	// Mixed all-failed runs skip consolidation; outcome is failed, but there is
	// no closed aggregate classification to report.
	return ""
}

func buildRecord(req Request, v verified, pub *postgres.Publication, now time.Time) (postgres.Record, error) {
	preparedAt, err := time.Parse(time.RFC3339, v.Run.PreparedAt)
	if err != nil {
		return postgres.Record{}, fail("verify", "run manifest timestamp is invalid")
	}
	rec := postgres.Record{
		Run: postgres.RunRow{
			RunID:              v.Run.RunID,
			RepositoryOwner:    v.Run.Repository.Owner,
			RepositoryName:     v.Run.Repository.Name,
			RepositoryID:       v.Run.Repository.ID,
			PullRequest:        int64(v.Run.PullRequest),
			BaseCommit:         v.Run.BaseCommit,
			HeadCommit:         v.Run.HeadCommit,
			MergeBaseCommit:    v.Run.MergeBaseCommit,
			SelectedReviewers:  append([]string(nil), v.Run.ReviewerIDs()...),
			PreparedAt:         preparedAt.UTC(),
			RunManifestPath:    req.RunManifest.Path,
			RunManifestSize:    req.RunManifest.SizeBytes,
			RunManifestSHA256:  req.RunManifest.SHA256,
			PublishCompletedAt: now.UTC().Truncate(time.Microsecond),
		},
	}
	for i, provider := range v.Providers {
		// History names the configured selection for an attempt that failed
		// before resolving its settings (see prepare.Manifest.AttemptSelection).
		model, reasoning, _ := v.Run.AttemptSelection(provider)
		commit := req.ProviderAttempts[i].Attempt
		native := retainedMeta(provider.NativeOutput)
		if native.Size != nil {
			native.Path = commit.Path
		}
		providerAttempt, err := attemptRow(req.RunID, provider.Provider, provider.ReviewerKey(), "provider", provider.ProviderAttemptID, provider.Outcome, provider.Classification, model, reasoning, provider.StartedAt, provider.CompletedAt, provider.ElapsedMS, commit, native, discardedMeta(provider.DiscardedNativeOutput))
		if err != nil {
			return postgres.Record{}, err
		}
		rec.Attempts = append(rec.Attempts, providerAttempt)
	}
	if v.Consolidation != nil {
		normAttempt, err := attemptRow(req.RunID, manifests.ScopeAggregate, "", "normalization", v.Consolidation.ConsolidationAttemptID, v.Consolidation.Outcome, v.Consolidation.Classification, v.Consolidation.Model, v.Consolidation.Reasoning, v.Consolidation.StartedAt, v.Consolidation.CompletedAt, v.Consolidation.ElapsedMS, *req.ConsolidationAttempt, retainedMeta(v.Consolidation.ConsolidatedOutput), discardedMeta(v.Consolidation.DiscardedConsolidatedOutput))
		if err != nil {
			return postgres.Record{}, err
		}
		rec.Attempts = append(rec.Attempts, normAttempt)
		rec.Run.ConsolidationAttemptID = v.Consolidation.ConsolidationAttemptID
		rec.Run.ConsolidationOutcome = v.Consolidation.Outcome
		rec.Run.ConsolidationClassification = v.Consolidation.Classification
	}
	if pub != nil {
		id := pub.ReviewID
		rec.Run.GitHubReviewID = &id
		rec.Run.GitHubReviewURL = pub.URL
		rec.Run.GitHubReviewCommit = pub.Commit
		rec.Run.PublisherLogin = pub.Login
	}
	return rec, nil
}

func attemptRow(runID, scope, reviewerID, stage, attemptID, outcome, classification, model, reasoning, started, completed string, elapsed int64, ident manifests.ObjectIdentity, retained retained, discarded discarded) (postgres.AttemptRow, error) {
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
		Scope:           scope,
		ReviewerID:      reviewerID,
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
	if !identifier.ValidCommit(pub.Commit) || pub.Commit != headCommit {
		return fail("github", "GitHub review commit does not match the reviewed head")
	}
	return nil
}

func validPublicationURL(url string) bool {
	return strings.HasPrefix(url, "https://") && !strings.ContainsAny(url, " \t\r\n")
}

// writeCheck returns check, which refuses a write whose review may no longer
// write (its registration is finished or the writer gate is closed for an
// update) and keeps that refusal in refused. The caller runs check as the last
// step before the protected write and calls record once that write returns.
// The recorded duration includes the guarded write.
func writeCheck(deps Deps) (check func(context.Context) error, refused *error, record func()) {
	refused = new(error)
	var finish func(error)
	check = func(ctx context.Context) error {
		if deps.AuthorizeWrite == nil {
			return nil
		}
		finish = telemetry.Start(ctx, "lifecycle_write_check")
		if err := deps.AuthorizeWrite(ctx); err != nil {
			message := "the review's lifecycle check failed, so this write was not made"
			if errors.Is(err, maintenance.ErrPaused) || errors.Is(err, maintenance.ErrRefused) {
				message = "the review's lifecycle registration refused this write"
			}
			*refused = failCause("lifecycle", message, err)
		}
		return *refused
	}
	record = func() {
		if finish != nil {
			finish(*refused)
		}
	}
	return check, refused, record
}
