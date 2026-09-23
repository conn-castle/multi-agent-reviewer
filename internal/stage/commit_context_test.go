package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// putFailureStore denies uploads of keys ending in suffix the way the S3
// store does: it logs service_failure with the context the upload received.
type putFailureStore struct {
	*memStore
	suffix string
}

func (s putFailureStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if strings.HasSuffix(key, s.suffix) {
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, s3APIError{"AccessDenied", 403})
	}
	return s.memStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

// serviceFailureRecord installs the production logger, runs commit, and
// returns the one service_failure record commit produced.
func serviceFailureRecord(t *testing.T, commit func()) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&buf))
	defer slog.SetDefault(previous)
	commit()
	var found map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if record["msg"] == "service_failure" {
			if found != nil {
				t.Fatalf("more than one service_failure: %s", buf.String())
			}
			found = record
		}
	}
	if found == nil {
		t.Fatalf("no service_failure record: %s", buf.String())
	}
	return found
}

// Commits outlive the caller's cancellation but not its correlation: a failed
// upload's service_failure record carries the caller's identifiers, and the
// caller's expected-failure hint still applies.
func TestCommitUploadFailuresCarryCallerCorrelation(t *testing.T) {
	const execution = "arn:aws:states:us-east-1:123456789012:execution:review:run"
	base := newMemStore()
	ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
	launch := ExtractionLaunchFailure{
		Identity: ExtractionIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm},
		Bucket:   testBucket, Error: "States.TaskFailed", ExecutionARN: execution,
	}
	correlated := func() context.Context {
		return logctx.With(context.Background(), "run_id", testRun, "execution_arn", execution, "stage", "status")
	}
	for _, tc := range []struct {
		name     string
		commit   func(context.Context)
		level    string
		expected bool
	}{
		{name: "extraction launch evidence", level: "ERROR", commit: func(ctx context.Context) {
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.ExtractionLaunchEvidenceName}
			if _, err := RecordExtractionLaunchFailure(ctx, store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "extraction launch evidence retried by the caller", level: "WARN", expected: true, commit: func(ctx context.Context) {
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.ExtractionLaunchEvidenceName}
			if _, err := RecordExtractionLaunchFailure(artifacts.WithExpectedFailureLevel(ctx, slog.LevelWarn), store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "native output", level: "ERROR", commit: func(ctx context.Context) {
			commit := contractCommit(reviewer.Grok, putFailureStore{memStore: newMemStore(), suffix: "native-output"})
			body := []byte("native review")
			size, sum := artifacts.HashBytes(body)
			commit.Inspected = &reviewer.InspectedOutput{Classification: reviewer.Success, Body: body, Meta: reviewer.OutputMeta{Size: size, SHA256: sum}}
			if result := CommitProvider(ctx, commit); result.Manifest.Classification != string(ClassificationArtifactTransfer) {
				t.Fatalf("denied native output upload: %+v", result.Manifest)
			}
		}},
		{name: "normalization manifest", level: "ERROR", commit: func(ctx context.Context) {
			root, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
			if err != nil {
				t.Fatal(err)
			}
			schemas, err := normalize.LoadOperationSchemas(root)
			if err != nil {
				t.Fatal(err)
			}
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.NormalizationAttemptPath(testNorm)}
			result := ExecuteGrouping(ctx, GroupingRequest{
				Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, NormalizationAttemptID: testNorm,
				Providers: ids, Schemas: schemas, Normalizer: reviewAgent, WorkDir: t.TempDir(),
			})
			if ManifestCommittedNormalization(result) {
				t.Fatal("denied normalization manifest reported committed")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The caller's deadline has already ended: the commit still runs.
			ctx, cancel := context.WithCancel(correlated())
			cancel()
			record := serviceFailureRecord(t, func() { tc.commit(ctx) })
			if record["level"] != tc.level || record["operation"] != "PutObject" || record["run_id"] != testRun || record["stage"] != "status" || record["execution_arn"] != execution {
				t.Fatalf("record lacks the caller's correlation or level: %v", record)
			}
			if got, _ := record["expected_failure"].(bool); got != tc.expected {
				t.Fatalf("expected_failure=%v in %v", record["expected_failure"], record)
			}
		})
	}
}
