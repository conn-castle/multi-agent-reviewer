package cloudstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log/slog"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Publish(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "finalize", raw, &outcome, &retErr) }()
	host = host.defaults()
	ctx = telemetry.Local(ctx, "finalize", StageRunID(raw))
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
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, publish.DefaultTimeout)
	defer cancel()
	phase = telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		return publisherFailed("open_store", err)
	}
	logctx.Phase(ctx, "hydrate_finalization_input")
	phase = telemetry.StartStage(ctx, "hydrate_input")
	err = req.hydrate(ctx, store)
	phase(err)
	if err != nil {
		return publisherFailed("hydrate_input", err)
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	phase = telemetry.StartStage(ctx, "initialize_durable_timing")
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/finalization/timing")
	phase(err)
	if err != nil {
		out, failed := publisherFailed("initialize_durable_timing", err)
		out.DiagnosticsIncomplete = true
		return out, failed
	}
	defer finishStageTrace(ctx, &outcome, &retErr, trace)
	phase = telemetry.StartStage(ctx, "resolve_finalization_artifacts")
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
	phase = telemetry.StartStage(ctx, "database_connect_resume")
	db, err := postgres.OpenWithResume(ctx, dbURL, slog.Default())
	phase(err)
	if err != nil {
		return publisherFailed("database_connect_resume", err)
	}
	defer db.Close()
	var publisher publish.Publisher
	if req.SkipGitHub {
		publisher = skipPublisher{runID: req.RunID}
	} else {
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
	}
	phase = telemetry.StartStage(ctx, "lifecycle_write_check_client")
	authorize, err := host.writeCheck(ctx)
	phase(err)
	if err != nil {
		return publisherFailed("lifecycle_write_check_client", err)
	}
	result, err := func() (publish.Result, error) {
		defer telemetry.MarkPart(ctx, "finalize")()
		return publish.Run(ctx, finalReq, publish.Deps{Store: store, DB: db, Publisher: publisher, FixturePublication: req.SkipGitHub, Now: host.Now, AuthorizeWrite: authorize})
	}()
	return publicationOutcome(result, err)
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
		providerPath := manifests.ProviderAttemptPath(item.Provider, item.ProviderAttemptID)
		providerKey, err := artifacts.RunKey(runID, providerPath)
		if err != nil {
			return publish.Request{}, err
		}
		providerRaw, providerSize, providerSHA, err := getCommittedBytes(ctx, store, req.Bucket, providerKey, "provider completion manifest")
		if err != nil {
			return publish.Request{}, err
		}
		provider, err := manifests.DecodeProviderAttempt(providerRaw)
		if err != nil {
			return publish.Request{}, failure.Wrap("provider completion manifest is invalid", err)
		}
		if provider.Outcome == "success" {
			anySuccess = true
		}
		out.ProviderAttempts = append(out.ProviderAttempts, publish.ProviderAttemptRef{
			ReviewerID: item.ReviewerID,
			Provider:   item.Provider,
			Attempt: manifests.ObjectIdentity{
				Path:      providerPath,
				SizeBytes: providerSize,
				SHA256:    providerSHA,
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
