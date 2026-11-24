package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type snapshotDeniedStore struct{ *memStore }

func (s snapshotDeniedStore) GetExact(ctx context.Context, bucket, key string, dst io.Writer, max int64) (int64, string, error) {
	if strings.HasSuffix(key, "/run-manifest.json") {
		return 0, "", artifacts.ServiceFailure(ctx, "S3", "GetObject", key, &smithy.GenericAPIError{Code: "AccessDenied", Message: "private SDK payload"})
	}
	return s.memStore.GetExact(ctx, bucket, key, dst, max)
}

func TestReviewSnapshotFailureRecordsSafeCause(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	useTaskWorkRoot(t)
	records := captureStageLogs(t)
	store := snapshotDeniedStore{&memStore{objects: map[string][]byte{}}}
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"test-bucket","provider":"antigravity","reviewer_id":"antigravity","provider_attempt_id":"providerattempt1"}`)
	out, err := Review(context.Background(), raw, Host{Store: store, PrepareRuntime: func() error { return nil }})
	if err != nil || out.Status != StatusRecorded || out.Classification != string(stage.ClassificationArtifactTransfer) {
		t.Fatalf("snapshot failure outcome=%+v err=%v", out, err)
	}
	record := onlyRecord(t, records(), "review_completion")
	if record["aws_service"] != "S3" || record["reason"] != "snapshot_consumption_failed" || record["run_id"] != "abcdefghijklmnop" || record["provider_attempt_id"] != "providerattempt1" || record["error_code"] != "AccessDenied" || record["aws_operation"] != "GetObject" {
		t.Fatalf("snapshot failure record=%v", record)
	}
	if strings.Contains(record["snapshot_cause"].(string), "private SDK payload") {
		t.Fatalf("raw SDK payload leaked: %v", record)
	}
}

func TestReviewFailureBeforeSnapshotProducesValidCompletion(t *testing.T) {
	for _, provider := range []string{reviewer.Codex, reviewer.Claude, reviewer.Antigravity, reviewer.Grok} {
		t.Run(provider, func(t *testing.T) {
			store := &memStore{objects: map[string][]byte{}}
			req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: provider, ProviderAttemptID: "providerattempt1"}
			started := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
			host := Host{Now: func() time.Time { return started.Add(time.Second) }}
			out, err := commitReview(context.Background(), host, store, req, started, nil, stage.Classified(provider, stage.ClassificationArtifactTransfer, "s3-download", "verified S3 input could not be consumed"), nil)
			if err != nil || out.Status != StatusRecorded {
				t.Fatalf("completion=%+v err=%v", out, err)
			}
			key, _ := artifacts.AttemptKey(req.RunID, provider, req.ProviderAttemptID, "manifest.json")
			m, err := manifests.DecodeProviderAttempt(store.objects[key])
			if err != nil {
				t.Fatalf("pre-input failure produced unreadable completion: %v", err)
			}
			if !m.UnverifiedInput() || m.Classification != string(stage.ClassificationArtifactTransfer) || m.NativeOutput != nil || len(store.objects) != 1 {
				t.Fatalf("pre-input failure=%+v objects=%d", m, len(store.objects))
			}
			// No selection was resolved; none is guessed.
			if m.Model != manifests.UnresolvedSelection || m.Reasoning != manifests.UnresolvedSelection || m.ReviewIntensity != "" {
				t.Fatalf("pre-input failure recorded a selection: %s/%s/%s", m.Model, m.Reasoning, m.ReviewIntensity)
			}
		})
	}
}

func TestReviewCompletionLogsRecordedFailureAndIncompleteEvidence(t *testing.T) {
	for _, provider := range []string{reviewer.Codex, reviewer.Claude, reviewer.Grok, reviewer.Antigravity} {
		for _, nativeFailed := range []bool{true, false} {
			t.Run(provider+"/"+map[bool]string{true: "native failure", false: "capture failure"}[nativeFailed], func(t *testing.T) {
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
				req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: provider, ReviewerID: "reviewer-one", ProviderAttemptID: "providerattempt1"}
				start := time.Now().UTC()
				manifest := stage.NewProviderManifest(req.RunID, provider, req.ProviderAttemptID, "model", "high", strings.Repeat("a", 64), 100, start)
				var runErr error
				var inspected *reviewer.InspectedOutput
				wantClass, wantEvidence := "native_failed", "not_started"
				if nativeFailed {
					code := 2
					runErr = &reviewer.Error{Provider: provider, Classification: reviewer.NativeFailed, Phase: "review", Message: "native process failed", ExitCode: &code}
				} else {
					wantClass, wantEvidence = "success", "incomplete"
					manifest.ExecutionEvidence = &reviewer.EvidenceReference{Path: strings.TrimSuffix(manifests.ProviderAttemptPath(provider, req.ProviderAttemptID), "manifest.json") + "evidence/native/index.json", Complete: false, Gap: "execution evidence storage failed"}
					body := reviewer.InspectNativeBytes(provider, []byte("Valid native review prose."))
					inspected = &body
				}
				out, err := commitReview(context.Background(), Host{}.defaults(), &memStore{objects: map[string][]byte{}}, req, start, &manifest, runErr, inspected)
				if err != nil || out.Status != StatusRecorded || out.Classification != wantClass {
					t.Fatalf("changed product result: %+v %v", out, err)
				}
				var record map[string]any
				if err := json.Unmarshal(logctxtest.Without(t, logs.Bytes(), "work_phase"), &record); err != nil {
					t.Fatalf("missing single structured completion: %v %s", err, logs.String())
				}
				for key, want := range map[string]string{"msg": "review_completion", "run_id": req.RunID, "provider": provider, "reviewer_id": req.ReviewerID, "provider_attempt_id": req.ProviderAttemptID, "classification": wantClass, "evidence_status": wantEvidence, "level": map[string]string{"incomplete": "ERROR", "not_started": "WARN", "complete": "WARN"}[wantEvidence]} {
					if record[key] != want {
						t.Fatalf("%s=%v want %s", key, record[key], want)
					}
				}
				if record["committed"] != true {
					t.Fatal("missing committed fact")
				}
				if nativeFailed && (record["phase"] != "review" || record["exit_code"] != float64(2)) {
					t.Fatal("lost native failure identity")
				}
				if !nativeFailed && record["evidence_gap"] != "execution evidence storage failed" {
					t.Fatal("lost capture failure")
				}
			})
		}
	}
}

func TestReviewStartupFailureHasCorrelatedCause(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "invalid")
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"test-bucket","provider":"codex","reviewer_id":"reviewer-one","provider_attempt_id":"providerattempt1"}`)
	out, err := Review(context.Background(), raw, Host{Store: &memStore{objects: map[string][]byte{}}})
	if err == nil || !out.DiagnosticsIncomplete {
		t.Fatalf("lost startup failure: %+v %v", out, err)
	}
	// The uncommitted startup failure names its branch and the specific cause.
	record := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "stage_failure")
	for key, want := range map[string]any{"run_id": "abcdefghijklmnop", "reviewer_id": "reviewer-one", "provider_attempt_id": "providerattempt1", "message": "task timing metadata endpoint is invalid", "diagnostics_incomplete": true} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
}

func TestReviewCompletionTextLogsNumericExitAndSafeDiagnosis(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	code := 2
	secret := "sk-ant-api03-" + strings.Repeat("A", 40)
	req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: reviewer.Codex, ProviderAttemptID: "providerattempt1"}
	_, err := commitReview(context.Background(), Host{}.defaults(), &memStore{objects: map[string][]byte{}}, req, time.Now(), nil, &reviewer.Error{Provider: reviewer.Codex, Classification: reviewer.NativeFailed, Phase: "review", Message: secret, ExitCode: &code}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "exit_code=2") || strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), "exit_code=0x") {
		t.Fatalf("unsafe/unreadable diagnostic: %s", logs.String())
	}
}

func TestHostedReviewEarlyFailureRecordsNoGuessedSelection(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	useTaskWorkRoot(t)
	store := &memStore{objects: map[string][]byte{}}
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"test-bucket","provider":"claude","reviewer_id":"claude-fast","provider_attempt_id":"providerattempt1"}`), Host{Store: store})
	if err != nil || out.Status != StatusRecorded || out.Classification == string(reviewer.Success) {
		t.Fatalf("early failure was not committed as a failure: %+v %v", out, err)
	}
	key, _ := artifacts.AttemptKey("abcdefghijklmnop", reviewer.Claude, "providerattempt1", "manifest.json")
	m, err := manifests.DecodeProviderAttempt(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	if !m.UnverifiedInput() || m.Model != manifests.UnresolvedSelection || m.Reasoning != manifests.UnresolvedSelection || m.ReviewerID != "claude-fast" {
		t.Fatalf("early failure manifest=%+v", m)
	}
}

// credentialLossRunner stands in for a native CLI that exits nonzero after
// replacing its projected shared-credential link with a private file.
type credentialLossRunner struct{ provider string }

func (r credentialLossRunner) Run(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	var auth string
	for _, item := range spec.ExtraEnv {
		if (r.provider == reviewer.Codex && item.Name == "CODEX_HOME") || (r.provider == reviewer.Antigravity && item.Name == "JETSKI_APP_DATA_DIR") {
			auth = item.Value
		}
	}
	for _, rel := range reviewer.CredentialRelPaths(r.provider) {
		link := filepath.Join(auth, rel)
		if _, err := os.Lstat(link); err != nil {
			continue
		}
		if err := os.Remove(link); err != nil {
			return reviewer.ProcessResult{}, err
		}
		if err := os.WriteFile(link, []byte("private copy"), 0o600); err != nil {
			return reviewer.ProcessResult{}, err
		}
	}
	return reviewer.ProcessResult{ExitCode: 2}, nil
}

// A successful native process that replaced its shared credential link fails
// the attempt at auth-source. The attempt is committed, but authentication
// storage needs a person, so review_completion is an Error.
func TestReviewCompletionPrimaryCredentialFailureIsAnError(t *testing.T) {
	records := captureStageLogs(t)
	req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: reviewer.Codex, ProviderAttemptID: "providerattempt1"}
	start := time.Now().UTC()
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, "model", "high", strings.Repeat("a", 64), 100, start)
	runErr := &reviewer.Error{Provider: req.Provider, Phase: "auth-source", Classification: reviewer.LaunchFailed, Message: "native credential writer replaced the shared credential link; authentication storage requires attention"}
	store := &memStore{objects: map[string][]byte{}}
	if out, err := commitReview(context.Background(), Host{}.defaults(), store, req, start, &manifest, runErr, nil); err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.LaunchFailed) {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	record := onlyRecord(t, records(), "review_completion")
	if record["level"] != "ERROR" || record["committed"] != true || record["classification"] != "launch_failed" || record["phase"] != "auth-source" {
		t.Fatalf("record=%v", record)
	}
}

// A shared-credential failure joined behind a native failure reaches both the
// committed manifest and review_completion; the native failure stays primary.
func TestReviewCompletionKeepsCredentialFailureBehindNativeFailure(t *testing.T) {
	for _, provider := range []string{reviewer.Antigravity, reviewer.Codex} {
		t.Run(provider, func(t *testing.T) {
			records := captureStageLogs(t)
			root := t.TempDir()
			durable := filepath.Join(root, "auth")
			if err := os.MkdirAll(durable, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(durable, reviewer.CredentialRelPaths(provider)[0]), []byte(`{"token":"synthetic"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			adapter, err := reviewer.Lookup(provider, reviewer.Config{Binary: "/bin/true", AuthSource: durable, Runtime: filepath.Join(root, "runtime"), Runner: credentialLossRunner{provider}})
			if err != nil {
				t.Fatal(err)
			}
			checkout := filepath.Join(root, "checkout")
			head, err := initFixtureRepo(context.Background(), checkout)
			if err != nil {
				t.Fatal(err)
			}
			runErr := adapter.Review(context.Background(), reviewer.ReviewRequest{CheckoutPath: checkout, BaseCommit: strings.Repeat("a", 40), HeadCommit: head, OutputPath: filepath.Join(root, "native-output"), Model: "model", Reasoning: "high"})
			req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: provider, ProviderAttemptID: "providerattempt1"}
			start := time.Now().UTC()
			manifest := stage.NewProviderManifest(req.RunID, provider, req.ProviderAttemptID, "model", "high", strings.Repeat("a", 64), 100, start)
			store := &memStore{objects: map[string][]byte{}}
			if out, err := commitReview(context.Background(), Host{}.defaults(), store, req, start, &manifest, runErr, nil); err != nil || out.Classification != string(reviewer.NativeFailed) {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			key, _ := artifacts.AttemptKey(req.RunID, provider, req.ProviderAttemptID, "manifest.json")
			committed, err := manifests.DecodeProviderAttempt(store.objects[key])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(committed.Failure, "native process exited nonzero") || !strings.Contains(committed.Failure, "replaced the shared credential link") {
				t.Fatalf("manifest failure=%q", committed.Failure)
			}
			record := onlyRecord(t, records(), "review_completion")
			if record["level"] != "ERROR" || record["classification"] != "native_failed" || record["reason"] != "native_exit_nonzero" {
				t.Fatalf("record=%v", record)
			}
			secondary, _ := record["secondary_failures"].([]any)
			if len(secondary) != 1 {
				t.Fatalf("secondary_failures=%v", record["secondary_failures"])
			}
			item, _ := secondary[0].(map[string]any)
			if item["classification"] != "launch_failed" || item["phase"] != "auth-source" || !strings.Contains(item["message"].(string), "replaced the shared credential link") {
				t.Fatalf("secondary failure=%v", item)
			}
		})
	}
}

// review_completion carries the stable reason and failed invocation, so
// native failures sharing one classification and phase can be told apart.
func TestReviewCompletionLogsFailureReasonAndInvocation(t *testing.T) {
	records := captureStageLogs(t)
	req := ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "test-bucket", Provider: reviewer.Antigravity, ProviderAttemptID: "providerattempt1"}
	start := time.Now().UTC()
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, "model", "high", strings.Repeat("a", 64), 100, start)
	runErr := &reviewer.Error{Provider: reviewer.Antigravity, Classification: reviewer.NativeFailed, Phase: "print", Message: "native renderer stalled", Reason: "renderer_stall", Invocation: 2, Signal: "SIGKILL"}
	if _, err := commitReview(context.Background(), Host{}.defaults(), &memStore{objects: map[string][]byte{}}, req, start, &manifest, runErr, nil); err != nil {
		t.Fatal(err)
	}
	record := onlyRecord(t, records(), "review_completion")
	for key, want := range map[string]any{"level": "WARN", "reason": "renderer_stall", "invocation": float64(2), "signal": "SIGKILL", "phase": "print"} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	if _, ok := record["secondary_failures"]; ok {
		t.Fatalf("single failure reported secondary failures: %v", record)
	}
}
