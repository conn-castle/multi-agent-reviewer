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
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

// putFailureStore denies uploads of keys ending in suffix the way the S3
// store does: it logs service_failure with the context the upload received.
type putFailureStore struct {
	*memStore
	suffix string
}

func (s putFailureStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if strings.HasSuffix(key, s.suffix) {
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "req-1"})
	}
	return s.memStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

// serviceFailureRecord installs the production logger, runs commit, and
// returns the one service_failure record commit produced.
func serviceFailureRecord(t *testing.T, commit func()) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "report"))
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
	launch := NormalizationLaunchFailure{
		Identity: NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm},
		Bucket:   testBucket, Error: "States.TaskFailed", ExecutionARN: execution,
	}
	correlated := func() context.Context {
		return logctx.With(context.Background(), "run_id", testRun, "execution_arn", execution)
	}
	for _, tc := range []struct {
		name     string
		commit   func(context.Context)
		level    string
		expected bool
	}{
		{name: "normalization launch evidence", level: "ERROR", commit: func(ctx context.Context) {
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.NormalizationLaunchEvidenceName}
			if _, err := RecordNormalizationLaunchFailure(ctx, store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "Normalize launch evidence retried by the caller", level: "WARN", expected: true, commit: func(ctx context.Context) {
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.NormalizationLaunchEvidenceName}
			if _, err := RecordNormalizationLaunchFailure(artifacts.WithExpectedFailureLevel(ctx, slog.LevelWarn), store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "review result", level: "ERROR", commit: func(ctx context.Context) {
			commit := contractCommit(reviewer.Grok, putFailureStore{memStore: newMemStore(), suffix: manifests.ReviewResultFile})
			body := []byte("native review")
			size, sum := artifacts.HashBytes(body)
			commit.Inspected = &reviewer.InspectedOutput{Classification: reviewer.Success, Body: body, Meta: reviewer.OutputMeta{Size: size, SHA256: sum}}
			if result := CommitProvider(ctx, commit); result.Manifest.Classification != string(ClassificationArtifactTransfer) {
				t.Fatalf("denied result upload: %+v", result.Manifest)
			}
		}},
		{name: "consolidation manifest", level: "ERROR", commit: func(ctx context.Context) {
			root, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
			if err != nil {
				t.Fatal(err)
			}
			schemas, err := findings.LoadOperationSchemas(root)
			if err != nil {
				t.Fatal(err)
			}
			store := putFailureStore{memStore: newMemStoreFrom(base), suffix: manifests.ConsolidateResultPath(testNorm)}
			result := ExecuteConsolidate(ctx, ConsolidateRequest{
				Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, ConsolidationAttemptID: testNorm,
				Providers: ids, Schemas: schemas, FindingsAgent: reviewAgent, WorkDir: t.TempDir(),
			})
			if ManifestCommittedConsolidation(result) {
				t.Fatal("denied normalization manifest reported committed")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The caller's deadline has already ended: the commit still runs.
			ctx, cancel := context.WithCancel(correlated())
			cancel()
			record := serviceFailureRecord(t, func() { tc.commit(ctx) })
			if record["level"] != tc.level || record["aws_operation"] != "PutObject" || record["run_id"] != testRun || record["component"] != "report" || record["execution_arn"] != execution {
				t.Fatalf("record lacks the caller's correlation or level: %v", record)
			}
			if got, _ := record["expected_failure"].(bool); got != tc.expected {
				t.Fatalf("expected_failure=%v in %v", record["expected_failure"], record)
			}
		})
	}
}
