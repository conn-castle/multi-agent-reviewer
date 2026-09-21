package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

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
				if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record); err != nil {
					t.Fatalf("missing single structured completion: %v %s", err, logs.String())
				}
				for key, want := range map[string]string{"msg": "review_completion", "run_id": req.RunID, "provider": provider, "reviewer_id": req.ReviewerID, "attempt_id": req.ProviderAttemptID, "classification": wantClass, "evidence_status": wantEvidence, "level": "ERROR"} {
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

func TestReviewStartupFailureHasCorrelatedTiming(t *testing.T) {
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
	var found bool
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Event telemetry.Event `json:"event"`
		}
		if json.Unmarshal(line, &record) == nil && record.Event.Name == "initialize_durable_timing" && record.Event.Phase == "completed" {
			if record.Event.RunID != "abcdefghijklmnop" || record.Event.Stage != "review" || record.Event.Outcome != "failed" || record.Event.Provider != "codex" || record.Event.ReviewerID != "reviewer-one" || record.Event.AttemptID != "providerattempt1" {
				t.Fatalf("uncorrelated timing: %+v", record.Event)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing startup phase: %s", logs.String())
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
