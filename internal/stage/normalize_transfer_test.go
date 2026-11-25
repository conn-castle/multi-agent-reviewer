package stage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// s3APIError is the allowlisted shape of an S3 SDK failure.
type s3APIError struct {
	code   string
	status int
}

func (e s3APIError) Error() string                 { return "PRIVATE_SDK_TEXT" }
func (e s3APIError) ErrorCode() string             { return e.code }
func (e s3APIError) ErrorMessage() string          { return "PRIVATE_SDK_TEXT" }
func (e s3APIError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }
func (e s3APIError) HTTPStatusCode() int           { return e.status }
func (e s3APIError) ServiceRequestID() string      { return "req-1" }

// storageFailureStore fails reads of one existing key the way the S3 store
// does: a service failure carrying allowlisted metadata.
type storageFailureStore struct {
	*memStore
	suffix string
	api    s3APIError
}

func (s storageFailureStore) fail(ctx context.Context, key string) error {
	if !strings.HasSuffix(key, s.suffix) {
		return nil
	}
	return artifacts.ServiceFailure(ctx, "S3", "GetObject", key, s.api)
}

func (s storageFailureStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if err := s.fail(ctx, key); err != nil {
		return 0, "", err
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
}

func (s storageFailureStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	if err := s.fail(ctx, key); err != nil {
		return err
	}
	return s.memStore.GetVerified(ctx, bucket, key, dest, size, sum)
}

// A storage failure while reading an existing normalization record says nothing
// about the record, so it is NormalizationTransfer (retryable by a reader), not
// TestLoadNormalizationSeparatesStorageFailureFromInvalidRecord. A corrupt linked object is still invalid.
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
	legacyNormalizeFixture(t, base, committed)
	manifestKey := manifests.NormalizationAttemptPath(reviewer.Codex, testNorm)
	documentKey := manifests.NormalizationPath(reviewer.Codex, testNorm, committed.Manifest.NormalizationOutput.Path)
	for _, tc := range []struct {
		name, suffix string
		api          s3APIError
		reason       string
		message      string
	}{
		{name: "throttled manifest read", suffix: manifestKey, api: s3APIError{"SlowDown", 503}, reason: NormalizationTransfer, message: "Normalize result could not be read from storage"},
		{name: "denied manifest read", suffix: manifestKey, api: s3APIError{"AccessDenied", 403}, reason: NormalizationTransfer, message: "Normalize result could not be read from storage"},
		{name: "failed document read", suffix: documentKey, api: s3APIError{"InternalError", 500}, reason: NormalizationTransfer, message: "Normalize findings could not be read from storage"},
		{name: "missing document", suffix: documentKey, api: s3APIError{"NoSuchKey", 404}, reason: NormalizationInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := storageFailureStore{memStore: base, suffix: tc.suffix, api: tc.api}
			_, err := LoadNormalization(context.Background(), store, testBucket, run, loaded[0], testNorm)
			var loadErr *NormalizationLoadError
			if !errors.As(err, &loadErr) || loadErr.Reason != tc.reason || loadErr.Classification != ClassificationArtifactTransfer {
				t.Fatalf("err=%v", err)
			}
			if tc.message != "" && failure.Message(loadErr.Err) != tc.message {
				t.Fatalf("detail=%q want %q", failure.Message(loadErr.Err), tc.message)
			}
			if d, ok := artifacts.ServiceDetails(err); !ok || d.Code != tc.api.code {
				t.Fatalf("service metadata lost: %+v", d)
			}
			if strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("SDK text escaped: %v", err)
			}
		})
	}

	t.Run("corrupt document", func(t *testing.T) {
		corrupt := newMemStoreFrom(base)
		for k, v := range base.objects {
			corrupt.objects[k] = v
		}
		corrupt.objects[corrupt.key(documentKey)] = []byte("PRIVATE altered bytes")
		_, err := LoadNormalization(context.Background(), corrupt, testBucket, run, loaded[0], testNorm)
		var loadErr *NormalizationLoadError
		if !errors.As(err, &loadErr) || loadErr.Reason != NormalizationInvalid {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("Consolidate names the storage failure", func(t *testing.T) {
		store := storageFailureStore{memStore: base, suffix: manifestKey, api: s3APIError{"SlowDown", 503}}
		result := group(t, store, ids, reviewAgent)
		m := loadConsolidation(t, base, result)
		if m.Outcome != "failed" || !strings.Contains(m.Failure, "reviewer codex Normalize result could not be read from storage") {
			t.Fatalf("outcome=%s failure=%q", m.Outcome, m.Failure)
		}
	})
}
