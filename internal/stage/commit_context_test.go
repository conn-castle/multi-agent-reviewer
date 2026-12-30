package stage

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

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
	denyUpload := func(store *memStore, suffix string) *memStore {
		store.OnPut = func(ctx context.Context, key string) error {
			if strings.HasSuffix(key, suffix) {
				return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "req-1"})
			}
			return nil
		}
		return store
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
			store := denyUpload(newMemStoreFrom(base), manifests.NormalizationLaunchEvidenceName)
			if _, err := RecordNormalizationLaunchFailure(ctx, store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "Normalize launch evidence retried by the caller", level: "WARN", expected: true, commit: func(ctx context.Context) {
			store := denyUpload(newMemStoreFrom(base), manifests.NormalizationLaunchEvidenceName)
			if _, err := RecordNormalizationLaunchFailure(artifacts.WithExpectedFailureLevel(ctx, slog.LevelWarn), store, fixedNow, launch); err == nil {
				t.Fatal("denied launch evidence upload reported success")
			}
		}},
		{name: "review result", level: "ERROR", commit: func(ctx context.Context) {
			commit := contractCommit(reviewer.Grok, denyUpload(newMemStore(), manifests.ReviewResultFile))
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
			store := denyUpload(newMemStoreFrom(base), manifests.ConsolidateResultPath(testNorm))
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
			logs := logctxtest.Capture(t, "report")
			tc.commit(ctx)
			record := logctxtest.OnlyRecord(t, logs.Bytes(), "service_failure")
			if record["level"] != tc.level || record["aws_operation"] != "PutObject" || record["run_id"] != testRun || record["component"] != "report" || record["execution_arn"] != execution {
				t.Fatalf("record lacks the caller's correlation or level: %v", record)
			}
			if got, _ := record["expected_failure"].(bool); got != tc.expected {
				t.Fatalf("expected_failure=%v in %v", record["expected_failure"], record)
			}
		})
	}
}
