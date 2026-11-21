package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// timingLossStore loses every stage timing write and keeps every result.
type timingLossStore struct{ *memStore }

func (s timingLossStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/timing/") {
		return errors.New("timing storage unavailable")
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

// A stage that committed its result stays successful when only its timing
// evidence is lost: the outcome is flagged diagnostics_incomplete, the loss is
// one ERROR stage_timing_storage_failed record, and no stage_failure is logged.
func TestCommittedStagesSucceedWhenTimingStorageFails(t *testing.T) {
	useTaskWorkRoot(t)
	store, providers := fixtureRun(t, "codex")
	lossy := timingLossStore{store}
	branch := providers[0]
	for _, tc := range []struct {
		stage    func(context.Context, []byte, Host) (Outcome, error)
		name     string
		req      any
		manifest string
	}{
		{Review, "review", ReviewRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Provider: branch.Provider, ReviewerID: branch.ReviewerID, ProviderAttemptID: branch.ProviderAttemptID, Fixture: true}, manifests.ProviderAttemptPath(branch.Provider, branch.ProviderAttemptID)},
		{Extract, "extract", extractRequest(branch), manifests.ExtractionAttemptPath(branch.ReviewerID, fixtureNorm)},
		{Normalize, "normalize", NormalizeRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true}, manifests.NormalizationAttemptPath(fixtureNorm)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			raw, _ := json.Marshal(tc.req)
			out, err := tc.stage(context.Background(), raw, Host{Store: lossy, Schemas: repoSchemas})
			if err != nil || out.Status != StatusRecorded || !out.DiagnosticsIncomplete || out.Classification != string(reviewer.Success) {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if _, ok := store.objects["runs/"+fixtureRunID+"/"+tc.manifest]; !ok {
				t.Fatalf("%s manifest was not committed", tc.name)
			}
			assertCommittedStageTimingFallback(t, records(), tc.name)
		})
	}
}

// Preparation that committed its snapshot and result stays successful when
// only its timing evidence is lost, so the workflow does not end
// prepare_failed over a real, committed snapshot.
func TestCommittedPreparationSucceedsWhenTimingStorageFails(t *testing.T) {
	usePrepareWorkRoot(t)
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, store.objects, nil)
	out, err := Prepare(context.Background(), raw, Host{Store: timingLossStore{store}, Mint: mintedToken, Prepare: stubSnapshot})
	if err != nil || out.Status != StatusRecorded || !out.DiagnosticsIncomplete || out.Classification != "success" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if _, ok := store.objects["runs/abcdefghijklmnop/preparation.json"]; !ok {
		t.Fatal("preparation result was not committed")
	}
	assertCommittedStageTimingFallback(t, records(), "prepare")
}

func assertCommittedStageTimingFallback(t *testing.T, records []map[string]any, stage string) {
	t.Helper()
	loss := onlyRecord(t, records, "stage_timing_storage_failed")
	if loss["level"] != "ERROR" || loss["stage"] != nil || loss["run_id"] != fixtureRunID || loss["sequence"] != float64(1) {
		t.Fatalf("timing loss record=%v", loss)
	}
	var afterLoss []map[string]any
	failedWrite := false
	for _, line := range records {
		switch line["msg"] {
		case "stage_failure":
			t.Fatalf("committed %s logged stage_failure: %v", stage, line)
		case "stage_timing_storage_failed":
			failedWrite = true
		case "stage_timing":
			if failedWrite {
				afterLoss = append(afterLoss, line)
			} else if line["prefix"] == loss["prefix"] {
				t.Fatalf("fallback preceded storage failure: %v", line)
			}
		}
	}
	if len(afterLoss) < 2 {
		t.Fatalf("missing fallback events: %v", afterLoss)
	}
	for _, line := range afterLoss {
		event, _ := line["event"].(map[string]any)
		if line["level"] != "INFO" || line["prefix"] != loss["prefix"] || event["run_id"] != fixtureRunID || event["stage"] != stage {
			t.Fatalf("wrong fallback correlation: %v", line)
		}
	}
	start, _ := afterLoss[0]["event"].(map[string]any)
	finish, _ := afterLoss[len(afterLoss)-1]["event"].(map[string]any)
	if start["phase"] != "started" || finish["name"] != "stage" || finish["phase"] != "completed" {
		t.Fatalf("wrong first or last fallback event: %v, %v", start, finish)
	}
}

// The fixture's uncommitted outcome proves the no-manifest failure path: the
// review fails loudly and leaves no completion manifest.
func TestFixtureReviewUncommittedWritesNoManifest(t *testing.T) {
	store, providers := fixtureRun(t, "grok")
	p := providers[0]
	records := captureStageLogs(t)
	out, err := runStage(t, Review, store, ReviewRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, ProductOutcome: "uncommitted", Fixture: true})
	if err == nil || out.Status != "review_failed" || out.Classification != "artifact_transfer_failed" || out.Message != "completion manifest was not committed" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if _, ok := store.objects["runs/"+fixtureRunID+"/"+manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)]; ok {
		t.Fatal("uncommitted fixture wrote a completion manifest")
	}
	record := onlyRecord(t, records(), "stage_failure")
	if record["message"] != "completion manifest was not committed" || record["provider_attempt_id"] != p.ProviderAttemptID || record["reviewer_id"] != p.ReviewerID {
		t.Fatalf("stage_failure=%v", record)
	}
}

// extraction_completion and extraction_skipped are the per-branch extraction
// records: INFO for a recorded or skipped branch, ERROR for a failure.
func TestExtractionCompletionAndSkipRecords(t *testing.T) {
	useTaskWorkRoot(t)
	identity := func(record map[string]any, p ProviderWork) {
		t.Helper()
		for key, want := range map[string]any{"run_id": fixtureRunID, "provider": p.Provider, "reviewer_id": p.ReviewerID, "provider_attempt_id": p.ProviderAttemptID, "normalization_attempt_id": fixtureNorm} {
			if record[key] != want {
				t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
			}
		}
	}
	t.Run("recorded", func(t *testing.T) {
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "")
		records := captureStageLogs(t)
		if out, err := runStage(t, Extract, store, extractRequest(providers[0])); err != nil || out.Status != StatusRecorded {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		record := onlyRecord(t, records(), "extraction_completion")
		identity(record, providers[0])
		for key, want := range map[string]any{"level": "INFO", "committed": true, "status": string(manifests.ExtractionRecorded), "classification": "success", "evidence_status": "complete", "diagnostic": ""} {
			if record[key] != want {
				t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
			}
		}
	})
	t.Run("failed", func(t *testing.T) {
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "")
		delete(store.objects, "runs/"+fixtureRunID+"/run-manifest.json")
		records := captureStageLogs(t)
		if out, err := runStage(t, Extract, store, extractRequest(providers[0])); err != nil || out.Status != StatusRecorded || out.Classification == "success" {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		record := onlyRecord(t, records(), "extraction_completion")
		identity(record, providers[0])
		if record["level"] != "ERROR" || record["committed"] != true || record["status"] != string(manifests.ExtractionFailed) || record["phase"] == "" || !strings.Contains(record["diagnostic"].(string), "run manifest could not be verified") {
			t.Fatalf("record=%v", record)
		}
	})
	t.Run("skipped", func(t *testing.T) {
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "native_failed")
		records := captureStageLogs(t)
		if out, err := runStage(t, Extract, store, extractRequest(providers[0])); err != nil || out.Status != StatusNoop {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		record := onlyRecord(t, records(), "extraction_completion")
		identity(record, providers[0])
		if record["level"] != "INFO" || record["committed"] != nil || record["status"] != "skipped" || record["skip_reason"] != string(manifests.ExtractionSkippedNativeFailure) {
			t.Fatalf("record=%v", record)
		}
		for _, r := range records() {
			if r["msg"] == "extraction_skipped" {
				t.Fatalf("skipped branch logged the merged line: %v", r)
			}
		}
	})
}

// deniedReadStore answers every exact read like S3 under a denied grant,
// logging service_failure with the caller's context as the S3 store does.
type deniedReadStore struct{ *memStore }

func (s deniedReadStore) GetExact(ctx context.Context, _, key string, _ io.Writer, _ int64) (int64, string, error) {
	return 0, "", artifacts.ServiceFailure(ctx, "S3", "GetObject", key, stageServiceError{code: "AccessDenied", status: 403})
}

// Storage failures inside extraction and normalization name the branch they
// belong to, so parallel branches of one run can be told apart.
func TestStageServiceFailuresCarryBranchCorrelation(t *testing.T) {
	useTaskWorkRoot(t)
	store, providers := fixtureRun(t, "codex")
	p := providers[0]
	for _, tc := range []struct {
		name  string
		stage func(context.Context, []byte, Host) (Outcome, error)
		req   any
		want  map[string]any
	}{
		{"extract", Extract, extractRequest(p), map[string]any{"reviewer_id": p.ReviewerID, "provider_attempt_id": p.ProviderAttemptID, "normalization_attempt_id": fixtureNorm}},
		{"normalize", Normalize, NormalizeRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true}, map[string]any{"normalization_attempt_id": fixtureNorm}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			raw, _ := json.Marshal(tc.req)
			tc.stage(context.Background(), raw, Host{Store: deniedReadStore{store}, Schemas: repoSchemas})
			var found bool
			for _, record := range records() {
				if record["msg"] != "service_failure" {
					continue
				}
				found = true
				if record["run_id"] != fixtureRunID {
					t.Fatalf("service_failure without run_id: %v", record)
				}
				for key, want := range tc.want {
					if record[key] != want {
						t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
					}
				}
			}
			if !found {
				t.Fatal("no service_failure was logged")
			}
		})
	}
}

// evidenceLossStore loses every execution evidence write and keeps every
// other object.
type evidenceLossStore struct{ *memStore }

func (s evidenceLossStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/evidence/") {
		return errors.New("evidence storage unavailable")
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

// Each stage hands its validated branch identity to execution evidence, so an
// evidence gap names the run and branch it belongs to.
func TestEvidenceGapRecordsCarryTheStageBranchIdentity(t *testing.T) {
	useTaskWorkRoot(t)
	store, providers := fixtureRun(t, "codex")
	branch := providers[0]
	reviewBranch(t, store, branch, "success")
	extracted, err := runStage(t, Extract, store, extractRequest(branch))
	if err != nil || extracted.Status != StatusRecorded {
		t.Fatalf("extract: %+v %v", extracted, err)
	}
	hostedStore, hostedRaw, hostedHost := hostedReviewRun(t, nil)
	hostedHost.Store = evidenceLossStore{hostedStore}
	for _, tc := range []struct {
		name string
		run  func() error
		want map[string]any
	}{
		{name: "review", run: func() error { _, err := Review(context.Background(), hostedRaw, hostedHost); return err },
			want: map[string]any{"run_id": "abcdefghijklmnop", "reviewer_id": "codex", "provider_attempt_id": "codexattempt0001", "provider": "codex", "operation": "review"}},
		{name: "extract", run: func() error {
			req := extractRequest(branch)
			req.NormalizationAttemptID = "extractgap000001"
			raw, _ := json.Marshal(req)
			_, err := Extract(context.Background(), raw, Host{Store: evidenceLossStore{store}, Schemas: repoSchemas})
			return err
		}, want: map[string]any{"run_id": fixtureRunID, "reviewer_id": branch.ReviewerID, "provider_attempt_id": branch.ProviderAttemptID, "normalization_attempt_id": "extractgap000001", "operation": "extract"}},
		{name: "normalize", run: func() error {
			raw, _ := json.Marshal(NormalizeRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true})
			_, err := Normalize(context.Background(), raw, Host{Store: evidenceLossStore{store}, Schemas: repoSchemas})
			return err
		}, want: map[string]any{"run_id": fixtureRunID, "normalization_attempt_id": fixtureNorm, "operation": "group"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			_ = tc.run() // a lost evidence write may fail the stage; the record is under test
			var gaps int
			for _, record := range records() {
				if record["msg"] != "execution_evidence_gap" {
					continue
				}
				gaps++
				for key, want := range tc.want {
					if record[key] != want {
						t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
					}
				}
			}
			if gaps == 0 {
				t.Fatalf("no execution_evidence_gap record: %v", records())
			}
		})
	}
}

// Lose a timing reply after accepting its bytes, then force real verification.
// Timing recovery must not restart the extraction or duplicate a model call.
type timingReplyLossStore struct {
	*memStore
	timingKey string
	readbacks int
}

func (s *timingReplyLossStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if err := s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType); err != nil {
		return err
	}
	if s.timingKey == "" && strings.Contains(key, "/timing/") {
		s.timingKey = key
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, stageServiceError{code: "ServiceUnavailable", status: 503})
	}
	return nil
}
func (s *timingReplyLossStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	if key == s.timingKey {
		s.readbacks++
	}
	return s.memStore.GetVerified(ctx, bucket, key, dest, size, sum)
}
func TestTimingRecoveryDoesNotReplayExtraction(t *testing.T) {
	useTaskWorkRoot(t)
	store, providers := fixtureRun(t, "codex")
	reviewBranch(t, store, providers[0], "success")
	records := captureStageLogs(t)
	recovering := &timingReplyLossStore{memStore: store}
	raw, _ := json.Marshal(extractRequest(providers[0]))
	out, err := Extract(context.Background(), raw, Host{Store: recovering, Schemas: repoSchemas})
	if err != nil || out.Status != StatusRecorded || out.DiagnosticsIncomplete || recovering.readbacks != 1 {
		t.Fatalf("outcome=%+v readbacks=%d err=%v", out, recovering.readbacks, err)
	}
	completion := onlyRecord(t, records(), "extraction_completion")
	if completion["call_count"] != float64(1) || completion["committed"] != true {
		t.Fatalf("extraction repeated or failed: %v", completion)
	}
	for _, record := range records() {
		if record["level"] == "ERROR" {
			t.Fatalf("recovered timing reported an error: %v", record)
		}
	}
}
