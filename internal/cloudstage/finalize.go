package cloudstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Finalize(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("finalize", raw, &outcome, &retErr)
	host = host.defaults()
	req, err := DecodeFinalize(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Classification: StatusFinalizerFailed}, err
	}
	if req.SkipGitHub {
		defer func() { outcome.Publication = "skipped_fixture" }()
	}
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, finalize.DefaultTimeout)
	defer cancel()
	store, err := host.loadStore(ctx)
	if err != nil {
		return finalizerFailed(req, host, err)
	}
	if err := req.hydrate(ctx, store); err != nil {
		return finalizerFailed(req, host, err)
	}
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/finalization/timing")
	if err != nil {
		return finalizerFailed(req, host, err)
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	finalReq, err := RequestFromExactKeys(ctx, store, req)
	if err != nil {
		return finalizerFailed(req, host, err)
	}
	dbURL := postgres.URLFromEnv()
	if dbURL == "" {
		secretURL, secretErr := postgres.URLFromSecretEnv()
		if secretErr != nil {
			return finalizerFailed(req, host, secretErr)
		}
		dbURL = secretURL
	}
	phase := telemetry.Start(ctx, "database_connect_resume")
	db, err := postgres.OpenWithResume(ctx, dbURL)
	phase(err)
	if err != nil {
		return finalizerFailed(req, host, err)
	}
	defer db.Close()
	var publisher finalize.Publisher
	if req.SkipGitHub {
		publisher = skipPublisher{runID: req.RunID}
	} else {
		runRaw, getErr := getObject(ctx, store, req.Bucket, req.RunID, finalReq.RunManifest)
		if getErr != nil {
			return finalizerFailed(req, host, getErr)
		}
		var run prepare.Manifest
		if jsonErr := jsonUnmarshal(runRaw, &run); jsonErr != nil {
			return finalizerFailed(req, host, jsonErr)
		}
		var mintErr error
		publisher, mintErr = publicationPublisher(ctx, host, store, req.Bucket, run, finalReq)
		if mintErr != nil {
			return finalizerFailed(req, host, mintErr)
		}
	}
	result, err := finalize.Run(ctx, finalReq, finalize.Deps{Store: store, DB: db, Publisher: publisher, Now: host.Now})
	if err != nil {
		out, failed := finalizerFailed(req, host, err)
		if result.Reused || result.Created {
			if result.Publication != nil {
				out.Publication = "published"
				out.History = "not_recorded"
			}
		}
		return out, failed
	}
	out := Outcome{Status: StatusRecorded, Classification: result.Classification}
	if result.Publication != nil && !req.SkipGitHub {
		if err := completeCoverage(ctx, host, store, finalReq); err != nil {
			return Outcome{Status: StatusFinalizerFailed, Classification: StatusFinalizerFailed, History: "recorded", Publication: "published"}, err
		}
	}
	out.History = "recorded"
	out.Publication = "not_published"
	if result.Publication != nil {
		out.Publication = "published"
	}
	return out, nil
}

func RequestFromExactKeys(ctx context.Context, store artifacts.Store, req FinalizeRequest) (finalize.Request, error) {
	runID := req.RunID
	runKey, err := artifacts.ManifestKey(runID)
	if err != nil {
		return finalize.Request{}, err
	}
	runRaw, runSize, runSHA, err := getExactBytes(ctx, store, req.Bucket, runKey)
	if err != nil {
		return finalize.Request{}, err
	}
	var run prepare.Manifest
	if err := jsonUnmarshal(runRaw, &run); err != nil {
		return finalize.Request{}, err
	}
	if err := prepare.ValidateStandaloneManifest(run); err != nil {
		return finalize.Request{}, err
	}
	if len(req.Providers) < 1 {
		return finalize.Request{}, fmt.Errorf("provider completion manifest is missing")
	}
	out := finalize.Request{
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
			return finalize.Request{}, err
		}
		providerRaw, providerSize, providerSHA, err := getExactBytes(ctx, store, req.Bucket, providerKey)
		if err != nil {
			return finalize.Request{}, fmt.Errorf("provider completion manifest is missing")
		}
		provider, err := manifests.DecodeProviderAttempt(providerRaw)
		if err != nil {
			return finalize.Request{}, err
		}
		if provider.Outcome == "success" {
			anySuccess = true
		}
		out.ProviderAttempts = append(out.ProviderAttempts, finalize.ProviderAttemptRef{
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
		if !artifacts.ValidID(req.NormalizationAttemptID) {
			return finalize.Request{}, fmt.Errorf("normalization completion manifest was not committed")
		}
		normPath := manifests.NormalizationAttemptPath(req.NormalizationAttemptID)
		normKey, err := artifacts.RunKey(runID, normPath)
		if err != nil {
			return finalize.Request{}, err
		}
		_, normSize, normSHA, err := getExactBytes(ctx, store, req.Bucket, normKey)
		if err != nil {
			return finalize.Request{}, fmt.Errorf("normalization completion manifest was not committed")
		}
		id := manifests.ObjectIdentity{Path: normPath, SizeBytes: normSize, SHA256: normSHA}
		out.NormalizationAttempt = &id
	}
	if err := finalize.ValidateRequest(out); err != nil {
		return finalize.Request{}, err
	}
	return out, nil
}

func publicationPublisher(ctx context.Context, host Host, store artifacts.Store, bucket string, run prepare.Manifest, req finalize.Request) (finalize.Publisher, error) {
	if req.NormalizationAttempt == nil {
		return nil, nil
	}
	normRaw, err := getObject(ctx, store, bucket, req.RunID, *req.NormalizationAttempt)
	if err != nil {
		return nil, err
	}
	norm, err := manifests.DecodeNormalizationAttempt(normRaw)
	if err != nil {
		return nil, err
	}
	if norm.Outcome != "success" {
		return nil, nil
	}
	token, err := host.mintToken(ctx, run.Repository.Owner, run.Repository.Name, true)
	if err != nil {
		return nil, err
	}
	if err := writeGHToken(token); err != nil {
		return nil, err
	}
	return finalize.NewGitHubPublisher(githubcli.Run), nil
}

func getExactBytes(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, int64, string, error) {
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if err != nil {
		return nil, 0, "", err
	}
	return buf.Bytes(), size, sum, nil
}

func getObject(ctx context.Context, store artifacts.Store, bucket, runID string, id manifests.ObjectIdentity) ([]byte, error) {
	key, err := artifacts.RunKey(runID, id.Path)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &buf, id.SizeBytes, id.SHA256); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func jsonUnmarshal(raw []byte, dest any) error {
	if err := json.Unmarshal(raw, dest); err != nil {
		return fmt.Errorf("run manifest was not valid JSON")
	}
	return nil
}

func finalizerFailed(req FinalizeRequest, host Host, err error) (Outcome, error) {
	out := Outcome{Status: StatusFinalizerFailed, Classification: StatusFinalizerFailed}
	if err == nil {
		err = fmt.Errorf("finalizer failed")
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

func (p skipPublisher) Create(_ context.Context, _, _ string, _ int, review finalize.ReviewRequest) (*postgres.Publication, error) {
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
