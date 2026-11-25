package cloudstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Publish(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "finalize", raw, &outcome, &retErr) }()
	host = host.defaults()
	ctx, trace := telemetry.Collect(ctx, "finalize", StageRunID(raw))
	ctx = telemetry.WithPhaseLogging(ctx, logctx.PublishPhaseMessage)
	var cancel context.CancelFunc
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	stopResources := telemetry.MeasureTaskResources(ctx, StageLogAttrs(raw)...)
	var db *postgres.DB
	var writeResult func(map[string]any)
	defer func() {
		cleaned := telemetry.LogPhase(ctx, "cleanup_publish")
		if db != nil {
			db.Close()
		}
		resources := stopResources()
		cleaned(nil)
		if writeResult != nil && outcome.Status != "" {
			writeResult(resources)
		}
	}()
	inputReady := telemetry.LogPhase(ctx, "load_publish_input")
	defer func() {
		if inputReady != nil {
			err := retErr
			if err == nil {
				err = failure.New("Publish input preparation was interrupted")
			}
			inputReady(err)
		}
	}()
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodePublish(raw)
	phase(err)
	if err != nil {
		return publisherFailed("decode_request", err)
	}
	fromStoredInput := req.StoredInput != nil
	if req.SkipGitHub {
		defer func() { outcome.Publication = "skipped_fixture" }()
	}
	ctx, cancel = withStageTimeout(ctx, publish.DefaultTimeout)
	phase = telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		return publisherFailed("open_store", err)
	}
	generation, _ := req.generation() // Checked by DecodePublish, before any I/O.
	record := publish.TaskResult{
		SchemaVersion: publish.TaskResultSchema,
		RunID:         req.RunID, Generation: generation, RedriveCount: req.RedriveCount,
		TaskFacts: publish.TaskFacts{Fixture: req.SkipGitHub},
	}
	writeResult = func(resources map[string]any) {
		record.Measurements = trace.Measurements(ctx)
		record.Resources = resources
		record.Classification = outcome.Classification
		switch {
		case retErr != nil:
			record.Outcome = "failed"
			record.FailurePhase = withFailureDetail(outcome, retErr).Phase
		case record.GitHubReviewID > 0:
			record.Outcome = "published"
		default:
			record.Outcome = "skipped"
			if record.Classification == "" {
				record.Classification = "no_publishable_review"
			}
		}
		writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		writeCtx = artifacts.WithExpectedFailureLevel(writeCtx, slog.LevelDebug)
		finished := telemetry.LogPhase(writeCtx, "write_publish_result")
		err := publish.WriteTaskResult(writeCtx, store, req.Bucket, record)
		finished(err)
		if err != nil {
			outcome.DiagnosticsIncomplete = true
			slog.ErrorContext(writeCtx, "publish_result_storage_failed", "run_id", req.RunID,
				"key", publish.TaskResultKey(req.RunID, generation, req.RedriveCount),
				"generation", generation, "redrive_count", req.RedriveCount, "outcome", record.Outcome,
				"github_review_id", record.GitHubReviewID, "history_run_id", record.HistoryRunID, logctx.CauseOf(err).Attr())
		}
	}
	phase = telemetry.StartStage(ctx, "capture_task_metadata")
	err = trace.CaptureTask(ctx)
	phase(err)
	if err != nil {
		out, failed := publisherFailed("capture_task_metadata", err)
		out.DiagnosticsIncomplete = true
		return out, failed
	}
	logctx.Phase(ctx, "hydrate_finalization_input")
	phase = telemetry.StartStage(ctx, "hydrate_input")
	err = req.hydrate(ctx, store)
	phase(err)
	if err != nil {
		return publisherFailed("hydrate_input", err)
	}
	inputReady(nil)
	inputReady = nil
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	phase = telemetry.StartStagePhase(ctx, "resolve_finalization_artifacts")
	finalReq, err := RequestFromExactKeys(ctx, store, req)
	phase(err)
	if err != nil {
		return publisherFailed("resolve_finalization_artifacts", err)
	}
	logctx.Phase(ctx, "open_database")
	dbURL := postgres.URLFromEnv()
	if dbURL == "" {
		phase = telemetry.StartStage(ctx, "database_credentials")
		secretURL, secretErr := postgres.URLFromSecretEnv()
		phase(secretErr)
		if secretErr != nil {
			return publisherFailed("database_credentials", secretErr)
		}
		dbURL = secretURL
	}
	phase = telemetry.StartStagePhase(ctx, "database_connect_resume")
	db, err = postgres.OpenWithResume(ctx, dbURL, slog.Default())
	phase(err)
	if err != nil {
		return publisherFailed("database_connect_resume", err)
	}
	var publisher publish.Publisher
	if req.SkipGitHub {
		publisher = skipPublisher{runID: req.RunID}
	} else {
		publisherReady := telemetry.LogPhase(ctx, "prepare_publisher")
		defer func() {
			if publisherReady != nil {
				err := retErr
				if err == nil {
					err = failure.New("publisher preparation was interrupted")
				}
				publisherReady(err)
			}
		}()
		phase = telemetry.StartStage(ctx, "read_run_manifest")
		run, runErr := readRunManifest(ctx, store, req.Bucket, finalReq)
		phase(runErr)
		if runErr != nil {
			return publisherFailed("read_run_manifest", runErr)
		}
		var mintErr error
		phase = telemetry.StartStage(ctx, "prepare_publisher")
		publisher, mintErr = publicationPublisher(ctx, host, store, req.Bucket, run, finalReq)
		phase(mintErr)
		if mintErr != nil {
			return publisherFailed("prepare_publisher", mintErr)
		}
		publisherReady(nil)
		publisherReady = nil
	}
	phase = telemetry.StartStagePhase(ctx, "lifecycle_write_check_client")
	authorize, err := host.writeCheck(ctx)
	phase(err)
	if err != nil {
		return publisherFailed("lifecycle_write_check_client", err)
	}
	result, err := func() (publish.Result, error) {
		defer telemetry.MarkPart(ctx, "finalize")()
		return publish.Run(ctx, finalReq, publish.Deps{Store: store, DB: db, Publisher: publisher, FixturePublication: req.SkipGitHub, Now: host.Now, AuthorizeWrite: authorize})
	}()
	if result.Publication != nil && !req.SkipGitHub {
		record.GitHubReviewID = max(result.Publication.ReviewID, 0)
	}
	if result.Rendered != nil {
		record.Marker = publish.MarkerLine(req.RunID)
	}
	record.SourceFindings = result.SourceFindings
	record.InlineComments = result.InlineComments
	if result.RunID != "" {
		record.FidelityWarnings = &result.FidelityWarnings
	}
	record.HistoryRunID = result.HistoryRunID
	return publicationOutcome(result, err)
}

// The Resume execution points at recovery/<generation>/execution-input.json.
// Read the number before hydration so a failed input read can also be recorded.
// Hydration verifies the path against the immutable input's Recovery reference.
func (req PublishRequest) generation() (int64, error) {
	if req.StoredInput != nil && req.StoredInputPath != "" && req.StoredInputPath != StoredInputPath {
		number := strings.TrimSuffix(strings.TrimPrefix(req.StoredInputPath, "recovery/"), "/execution-input.json")
		generation, err := strconv.ParseInt(number, 10, 64)
		if err != nil || generation < 1 || req.StoredInputPath != RecoveryInputPath(generation) {
			return 0, failure.New("publish recovery input path is invalid")
		}
		return generation, nil
	}
	return 0, nil
}

// readRunManifest re-reads the run manifest by the identity resolved earlier,
// so the publisher is chosen from exactly the bytes publish.Run verifies.
func readRunManifest(ctx context.Context, store artifacts.Store, bucket string, req publish.Request) (prepare.Manifest, error) {
	raw, err := getObject(ctx, store, bucket, req.RunID, req.RunManifest, "run manifest")
	if err != nil {
		return prepare.Manifest{}, err
	}
	var run prepare.Manifest
	if err := jsonUnmarshal(raw, &run); err != nil {
		return prepare.Manifest{}, err
	}
	return run, nil
}

// publicationOutcome maps a publish.Run result onto the stage outcome. A
// failed run whose review GitHub accepted (created now, or found by marker)
// still reports publication=published, with history not recorded, so the
// operator knows the review exists on the pull request. A publish.Error
// names its own phase; any other Run failure reports phase "finalize".
func publicationOutcome(result publish.Result, err error) (Outcome, error) {
	if err != nil {
		out, failed := publisherFailed("finalize", err)
		if (result.Reused || result.Created) && result.Publication != nil {
			out.Publication = "published"
			out.History = "not_recorded"
		}
		return out, failed
	}
	out := Outcome{Status: StatusRecorded, Classification: result.Classification}
	out.History = "recorded"
	out.Publication = "not_published"
	if result.Publication != nil {
		out.Publication = "published"
	}
	return out, nil
}

func RequestFromExactKeys(ctx context.Context, store artifacts.Store, req PublishRequest) (publish.Request, error) {
	runID := req.RunID
	runKey, err := artifacts.ManifestKey(runID)
	if err != nil {
		return publish.Request{}, err
	}
	runRaw, runSize, runSHA, err := getExactBytes(ctx, store, req.Bucket, runKey)
	if err != nil {
		return publish.Request{}, failure.Wrap("run manifest could not be read", err)
	}
	var run prepare.Manifest
	if err := jsonUnmarshal(runRaw, &run); err != nil {
		return publish.Request{}, err
	}
	if err := prepare.ValidateStandaloneManifest(run); err != nil {
		return publish.Request{}, err
	}
	if len(req.Providers) < 1 {
		return publish.Request{}, failure.New("provider completion manifest is missing")
	}
	out := publish.Request{
		Bucket: req.Bucket,
		RunID:  runID,
		RunManifest: manifests.ObjectIdentity{
			Path:      "run-manifest.json",
			SizeBytes: runSize,
			SHA256:    runSHA,
		},
	}
	anySuccess := false
	for _, item := range req.Providers {
		loaded, err := stage.LoadProviderAttempt(ctx, store, req.Bucket, runID, stage.ProviderAttemptIdentity{
			Provider: item.Provider, ReviewerID: item.ReviewerID, AttemptID: item.ProviderAttemptID,
		})
		if err != nil {
			switch {
			case errors.Is(err, stage.ErrMissing):
				return publish.Request{}, failure.Wrap("provider completion manifest was not committed", err)
			case errors.Is(err, stage.ErrInvalidProviderCommit):
				return publish.Request{}, failure.Wrap("provider completion manifest is invalid", err)
			default:
				return publish.Request{}, failure.Wrap("provider completion manifest could not be read", err)
			}
		}
		provider := loaded.Manifest
		if provider.Outcome == "success" {
			anySuccess = true
		}
		out.ProviderAttempts = append(out.ProviderAttempts, publish.ProviderAttemptRef{
			ReviewerID: item.ReviewerID,
			Provider:   item.Provider,
			Attempt: manifests.ObjectIdentity{
				Path:      loaded.ManifestPath,
				SizeBytes: loaded.ManifestSize,
				SHA256:    loaded.ManifestSHA256,
			},
		})
	}
	if anySuccess {
		if !artifacts.ValidID(req.ConsolidationAttemptID) {
			return publish.Request{}, failure.New("consolidation completion manifest was not committed")
		}
		normPath := manifests.ConsolidationAttemptPath(req.ConsolidationAttemptID)
		normKey, err := artifacts.RunKey(runID, normPath)
		if err != nil {
			return publish.Request{}, err
		}
		_, normSize, normSHA, err := getCommittedBytes(ctx, store, req.Bucket, normKey, "consolidation completion manifest")
		if err != nil {
			return publish.Request{}, err
		}
		id := manifests.ObjectIdentity{Path: normPath, SizeBytes: normSize, SHA256: normSHA}
		out.ConsolidationAttempt = &id
	}
	if err := publish.ValidateRequest(out); err != nil {
		return publish.Request{}, err
	}
	return out, nil
}

func publicationPublisher(ctx context.Context, host Host, store artifacts.Store, bucket string, run prepare.Manifest, req publish.Request) (publish.Publisher, error) {
	if req.ConsolidationAttempt == nil {
		return nil, nil
	}
	normRaw, err := getObject(ctx, store, bucket, req.RunID, *req.ConsolidationAttempt, "consolidation completion manifest")
	if err != nil {
		return nil, err
	}
	norm, err := manifests.DecodeConsolidationAttempt(normRaw)
	if err != nil {
		return nil, failure.Wrap("consolidation completion manifest is invalid", err)
	}
	if norm.Outcome != "success" {
		return nil, nil
	}
	logctx.Phase(ctx, "mint_github_token")
	token, err := host.mintToken(ctx, run.Repository.Owner, run.Repository.Name, true)
	if err != nil {
		return nil, err
	}
	if err := writeGHToken(token); err != nil {
		return nil, err
	}
	return publish.NewGitHubPublisher(githubcli.Run), nil
}

func getExactBytes(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, int64, string, error) {
	var buf bytes.Buffer
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "download_manifest", Resource: key})
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	finish(telemetry.Event{ResponseBytes: size, ResponseSHA256: sum}, err)
	if err != nil {
		return nil, 0, "", err
	}
	return buf.Bytes(), size, sum, nil
}

// getCommittedBytes reads a completion manifest that an earlier stage must
// have committed. An absent manifest is reported as not committed, never as
// the read failure: with s3:ListBucket conditioned, S3 answers a read of an
// absent key with 403, which would otherwise read as a permission denial. The
// store's exact-key probe (when it has one) runs first, so an absent manifest
// logs no failed read; a failed probe is a failure, never evidence of absence.
// Without a probe only an authoritative not-found means absent.
func getCommittedBytes(ctx context.Context, store artifacts.Store, bucket, key, kind string) ([]byte, int64, string, error) {
	notCommitted := failure.New(kind + " was not committed")
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil {
		return nil, 0, "", failure.Wrap(kind+" could not be read", err)
	}
	if probed && !found {
		return nil, 0, "", notCommitted
	}
	raw, size, sum, err := getExactBytes(ctx, store, bucket, key)
	if err == nil {
		return raw, size, sum, nil
	}
	if !probed && artifacts.IsNotFound(err) {
		return nil, 0, "", notCommitted
	}
	return nil, 0, "", failure.Wrap(kind+" could not be read", err)
}

func getObject(ctx context.Context, store artifacts.Store, bucket, runID string, id manifests.ObjectIdentity, kind string) ([]byte, error) {
	key, err := artifacts.RunKey(runID, id.Path)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "verify_manifest_download", Resource: key})
	err = store.GetVerified(ctx, bucket, key, &buf, id.SizeBytes, id.SHA256)
	finish(telemetry.Event{}, err)
	if err != nil {
		return nil, failure.Wrap(kind+" could not be re-verified", err)
	}
	return buf.Bytes(), nil
}

func jsonUnmarshal(raw []byte, dest any) error {
	if err := json.Unmarshal(raw, dest); err != nil {
		return failure.New("run manifest was not valid JSON")
	}
	return nil
}

// publisherFailed records the telemetry phase that failed; describeStage
// keeps it unless a publish.Error names its own phase.
func publisherFailed(phase string, err error) (Outcome, error) {
	out := Outcome{Status: StatusStageFailed, Classification: StatusStageFailed, Phase: phase}
	if err == nil {
		err = failure.New("Publish task failed")
	}
	return out, err
}

const fixtureReviewIDBase int64 = 1 << 62

type skipPublisher struct {
	runID string
}

func (skipPublisher) Identity(context.Context) (string, error) { return "fixture", nil }

func (skipPublisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return nil, nil
}

func (p skipPublisher) Create(ctx context.Context, _, _ string, _ int, review publish.ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
	return p.publication(review.CommitID), nil
}

func (p skipPublisher) publication(commit string) *postgres.Publication {
	return &postgres.Publication{
		ReviewID: fixtureReviewID(p.runID),
		URL:      "https://example.invalid/reviews/" + p.runID,
		Commit:   commit,
		Login:    "fixture",
	}
}

func fixtureReviewID(runID string) int64 {
	digest := sha256.Sum256([]byte(runID))
	n := binary.BigEndian.Uint64(digest[:8]) & ((1 << 61) - 1)
	id := fixtureReviewIDBase + int64(n)
	if id <= fixtureReviewIDBase {
		return fixtureReviewIDBase + 1
	}
	return id
}
