package stage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestLoadNormalizationSeparatesStorageFailureFromInvalidRecord(t *testing.T) {
	base := newMemStore()
	ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
	committed := normalize(t, base, ids[0], reviewAgent)
	if committed.Status != manifests.NormalizationRecorded {
		t.Fatalf("Normalize: %v", committed.Err)
	}
	run, err := LoadRunManifest(context.Background(), base, testBucket, testRun)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadProviderAttempts(context.Background(), base, testBucket, testRun, ids)
	if err != nil {
		t.Fatal(err)
	}

	failRead := func(api testevidence.APIError) *artifactstest.Store {
		store := &artifactstest.Store{Objects: base.Objects}
		store.OnGetExact = func(ctx context.Context, key string) error {
			if strings.HasSuffix(key, committed.ManifestPath) {
				return artifacts.ServiceFailure(ctx, "S3", "GetObject", key, api)
			}
			return nil
		}
		store.OnGetVerified = store.OnGetExact
		return store
	}
	for _, api := range []testevidence.APIError{
		{Code: "SlowDown", Status: 503, RequestID: "req-1"},
		{Code: "AccessDenied", Status: 403, RequestID: "req-1"},
	} {
		t.Run(api.Code, func(t *testing.T) {
			_, err := LoadNormalization(context.Background(), failRead(api), testBucket, run, loaded[0], testNorm)
			var loadErr *NormalizationLoadError
			if !errors.As(err, &loadErr) || loadErr.Reason != NormalizationTransfer || loadErr.Classification != ClassificationArtifactTransfer {
				t.Fatalf("err=%v", err)
			}
			if failure.Message(loadErr.Err) != "the Normalize result could not be read from S3" {
				t.Fatalf("detail=%q", failure.Message(loadErr.Err))
			}
			if d, ok := artifacts.ServiceDetails(err); !ok || d.Code != api.Code {
				t.Fatalf("service metadata lost: %+v", d)
			}
			if strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("SDK text escaped: %v", err)
			}
		})
	}

	t.Run("corrupt document", func(t *testing.T) {
		corrupt := newMemStoreFrom(base)
		for k, v := range base.Objects {
			corrupt.Objects[k] = v
		}
		corrupt.Objects[corrupt.key(committed.ManifestPath)] = []byte("PRIVATE altered bytes")
		_, err := LoadNormalization(context.Background(), corrupt, testBucket, run, loaded[0], testNorm)
		var loadErr *NormalizationLoadError
		if !errors.As(err, &loadErr) || loadErr.Reason != NormalizationInvalid {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("Consolidate names the storage failure", func(t *testing.T) {
		store := failRead(testevidence.APIError{Code: "SlowDown", Status: 503, RequestID: "req-1"})
		result := group(t, store, ids, reviewAgent)
		m := loadConsolidation(t, base, result)
		if m.Outcome != "failed" || !strings.Contains(m.Failure, "reviewer codex: MAR could not read the Normalize result from S3") {
			t.Fatalf("outcome=%s failure=%q", m.Outcome, m.Failure)
		}
	})
}
