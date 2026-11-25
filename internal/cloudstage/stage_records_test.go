package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// timingLossStore loses every stage timing write and keeps every result.
type timingLossStore struct{ *memStore }

func (s timingLossStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/timing/") {
		return errors.New("timing storage unavailable")
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

// A committed Prepare result carries its measurements even when the old timing
// keys are unavailable.
func TestCommittedPreparationSucceedsWhenTimingStorageFails(t *testing.T) {
	usePrepareWorkRoot(t)
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, store.objects, nil)
	out, err := Prepare(t.Context(), raw, Host{Store: timingLossStore{store}, Mint: mintedToken, Prepare: stubSnapshot})
	if err != nil || out.Status != StatusRecorded || out.DiagnosticsIncomplete || out.Classification != "success" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	_, measurements, err := stage.DecodePrepareResult(store.objects["runs/"+fixtureRunID+"/"+artifacts.PrepareResultPath], fixtureRunID)
	if err != nil || len(measurements.Events) == 0 {
		t.Fatalf("Prepare result missing measurements: %v", err)
	}
	for _, record := range records() {
		if record["msg"] == "stage_timing_storage_failed" || record["msg"] == "stage_failure" {
			t.Fatalf("unexpected Prepare failure: %v", record)
		}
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

// extraction_completion and extraction_skipped are the per-branch normalization
// records: INFO for a skip, WARN for a recorded failure, ERROR for missing evidence.
func TestNormalizationCompletionAndSkipRecords(t *testing.T) {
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
		if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusRecorded {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		for _, record := range records() {
			if record["msg"] == "normalize_completion" {
				t.Fatalf("healthy Normalize summary: %v", record)
			}
		}

	})
	t.Run("failed", func(t *testing.T) {
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "")
		delete(store.objects, "runs/"+fixtureRunID+"/run-manifest.json")
		records := captureStageLogs(t)
		if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusRecorded || out.Classification == "success" {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		record := onlyRecord(t, records(), "normalize_completion")
		identity(record, providers[0])
		if record["level"] != "WARN" || record["committed"] != true || record["status"] != string(manifests.NormalizationFailed) || record["phase"] == "" || !strings.Contains(record["diagnostic"].(string), "run manifest could not be verified") {
			t.Fatalf("record=%v", record)
		}
	})
	t.Run("skipped", func(t *testing.T) {
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "native_failed")
		records := captureStageLogs(t)
		if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusNoop {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		record := onlyRecord(t, records(), "normalize_completion")
		identity(record, providers[0])
		if record["level"] != "INFO" || record["committed"] != nil || record["status"] != "skipped" || record["skip_reason"] != string(manifests.NormalizationSkippedNativeFailure) {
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

// Storage failures inside normalization and consolidation name the branch they
// belong to, so parallel branches of one run can be told apart.
func TestStageServiceFailuresCarryBranchCorrelation(t *testing.T) {
	useTaskWorkRoot(t)
	store, providers := fixtureRun(t, "codex")
	p := providers[0]
	reviewBranch(t, store, p, "")
	for _, tc := range []struct {
		name  string
		stage func(context.Context, []byte, Host) (Outcome, error)
		req   any
		want  map[string]any
	}{
		{"extract", Normalize, normalizeRequest(p), map[string]any{"reviewer_id": p.ReviewerID, "provider_attempt_id": p.ProviderAttemptID, "normalization_attempt_id": fixtureNorm}},
		{"normalize", Consolidate, ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true}, map[string]any{"normalization_attempt_id": fixtureNorm}},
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
	if strings.Contains(key, "/evidence/") || strings.Contains(key, "/output/") {
		return errors.New("evidence storage unavailable")
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

// Each stage hands its validated branch identity to execution evidence, so an
// evidence gap names the run and branch it belongs to.
func TestEvidenceGapRecordsCarryTheStageBranchIdentity(t *testing.T) {
	hostedStore, hostedRaw, hostedHost := hostedReviewRun(t, pacedReviewOutput(5_000_000, false))
	hostedHost.Store = evidenceLossStore{hostedStore}
	findingsGap := func(resultPath, reviewerID, attemptID string, operation findings.Operation) error {
		path := "runs/" + fixtureRunID + "/" + reviewer.StepCapturePath(resultPath)
		step := &reviewer.StepCapture{Path: resultPath, Identity: agentoutput.Invocation{Local: "localcapture0001"}}
		cfg := reviewer.Config{}
		evidence := reviewer.EvidenceConfig{
			Sealed: &reviewer.SealedCaptureConfig{Step: step}, Store: evidenceLossStore{hostedStore},
			Bucket: "mar-dev-bucket", Prefix: path, RunID: fixtureRunID, ReviewerID: reviewerID, AttemptID: attemptID, ConsolidationAttemptID: fixtureNorm,
		}
		req := findings.Request{Agent: "codex", Operation: operation, Model: "fixture", Reasoning: "low", Sequence: 1}
		if err := cfg.ConfigureEvidence(callEvidence(evidence, req)); err != nil {
			t.Fatal(err)
		}
		sequence := cfg.NewProcessSequence(t.Context())
		sequence.EvidenceGap("fixture capture unavailable")
		err := sequence.Finish(nil)
		step.Finish(err)
		return err
	}
	for _, tc := range []struct {
		name string
		run  func() error
		want map[string]any
	}{
		{name: "review", run: func() error { _, err := Review(context.Background(), hostedRaw, hostedHost); return err },
			want: map[string]any{"run_id": "abcdefghijklmnop", "reviewer_id": "codex", "provider_attempt_id": "codexattempt0001", "provider": "codex", "operation": "review"}},
		{name: "extract", run: func() error {
			return findingsGap(manifests.NormalizeResultPath("codex", fixtureNorm), "codex", "codexattempt0001", findings.OpNormalize)
		}, want: map[string]any{"run_id": fixtureRunID, "reviewer_id": "codex", "provider_attempt_id": "codexattempt0001", "normalization_attempt_id": fixtureNorm, "operation": "extract"}},
		{name: "normalize", run: func() error {
			return findingsGap(manifests.ConsolidateResultPath(fixtureNorm), "", "", findings.OpConsolidate)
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

// Both fixture stages commit one file each and retain timing with the result
// when the historical timing keys are unavailable.
func TestFindingsFixturesWriteExactKeys(t *testing.T) {
	for _, roster := range [][]string{{"codex"}, {"codex", "claude"}} {
		t.Run(strings.Join(roster, "+"), func(t *testing.T) {
			store, providers := fixtureRun(t, roster...)
			lossy := timingLossStore{store}
			for _, p := range providers {
				reviewBranch(t, store, p, "success")
				if out, err := runStage(t, Normalize, lossy, normalizeRequest(p)); err != nil || out.Status != StatusRecorded || out.DiagnosticsIncomplete || out.Classification != "success" {
					t.Fatalf("Normalize: %+v %v", out, err)
				}
			}
			req := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true}
			if out, err := runStage(t, Consolidate, lossy, req); err != nil || out.Status != StatusRecorded || out.DiagnosticsIncomplete || out.Classification != "success" {
				t.Fatalf("Consolidate: %+v %v", out, err)
			}
			want := []string{"consolidate/" + fixtureNorm + "/result.json.gz"}
			for _, p := range providers {
				path := "normalize/" + p.ReviewerKey() + "/" + fixtureNorm + "/result.json.gz"
				want = append(want, path)
				raw := store.objects["runs/"+fixtureRunID+"/"+path]
				n, err := manifests.DecodeNormalizeResult(raw)
				if err != nil || n.Capture == nil || len(n.Capture.Parts) != 0 || len(n.Capture.FinalPart) == 0 {
					t.Fatalf("Normalize capture: %v", err)
				}
				var calls []json.RawMessage
				if err := json.Unmarshal(n.CallLog, &calls); err != nil || len(calls) != 1 {
					t.Fatalf("Normalize recorded %d calls, want one: %v", len(calls), err)
				}
				assertMeasurements(t, n.Measurements, "prepare_normalize", "normalize_source", "verify_normalize_source")
			}
			var got []string
			for key := range store.objects {
				path := strings.TrimPrefix(key, "runs/"+fixtureRunID+"/")
				for _, prefix := range []string{"normalize/", "consolidate/", "extraction/", "normalization/"} {
					if strings.HasPrefix(path, prefix) {
						got = append(got, path)
					}
				}
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("stage objects=%v, want %v", got, want)
			}
			c := storedConsolidate(t, store)
			if c.Capture == nil || len(c.Capture.Parts) != 0 || len(c.Capture.FinalPart) == 0 {
				t.Fatal("Consolidate lost capture")
			}
			assertMeasurements(t, c.Measurements, "download_provider_results", "download_run_manifest", "download_diff", "verify_normalize_results", "consolidate_findings", "select_consolidated_findings")
		})
	}
}

func assertMeasurements(t *testing.T, m telemetry.Measurements, names ...string) {
	t.Helper()
	for _, name := range names {
		var started, completed bool
		for _, event := range m.Events {
			if event.Name != name {
				continue
			}
			started = started || event.Phase == "started"
			completed = completed || event.Phase == "completed"
			if name == "verify_normalize_source" && (event.Resource != "normalize" || event.Provider == "") ||
				name == "download_diff" && (event.Resource != "diff.patch" || event.Operation != "GetObject") {
				t.Fatalf("request event lacks identity: %+v", event)
			}
		}
		if !started || !completed {
			t.Errorf("timing %q: started=%v completed=%v", name, started, completed)
		}
	}
}

func TestFindingsCaptureSealsAcrossCalls(t *testing.T) {
	for _, tc := range []struct {
		path, operation string
		callBytes       []int
		fullParts       int
	}{
		{manifests.NormalizeResultPath("codex", fixtureNorm), "extract", []int{agentoutput.SealBytes - 1}, 0},
		{manifests.NormalizeResultPath("codex", fixtureNorm), "extract", []int{agentoutput.SealBytes}, 0},
		{manifests.ConsolidateResultPath(fixtureNorm), "group", []int{3 << 20, 1 << 20}, 0},
		{manifests.ConsolidateResultPath(fixtureNorm), "group", []int{3 << 20, (1 << 20) + 1}, 1},
		{manifests.NormalizeResultPath("codex", fixtureNorm), "extract", []int{3 << 20, 6 << 20}, 2},
		{manifests.ConsolidateResultPath(fixtureNorm), "group", []int{3 << 20, 6 << 20}, 2},
	} {
		t.Run(tc.path+"/"+strconv.Itoa(tc.fullParts), func(t *testing.T) {
			store := &memStore{objects: map[string][]byte{}}
			capture := &reviewer.StepCapture{Path: tc.path, Identity: agentoutput.Invocation{Local: "localcapture0001"}}
			prefix := "runs/" + fixtureRunID + "/" + reviewer.StepCapturePath(tc.path)
			for i, count := range tc.callBytes {
				cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{
					Provider: "codex", Model: "fixture", Reasoning: "low", Operation: tc.operation,
					Store: store, Bucket: "mar-dev-bucket", Prefix: prefix,
					Sealed: &reviewer.SealedCaptureConfig{Step: capture, Call: i + 1},
				}}
				sequence := cfg.NewProcessSequence(t.Context())
				line := strings.Repeat("a", 1023) + "\n"
				sequence.Snapshot("fixture-output", []byte(strings.Repeat(line, (count+1023)/1024)[:count]))
				if err := sequence.Finish(nil); err != nil {
					t.Fatal(err)
				}
			}
			result := capture.Finish(nil)
			if err := result.Validate(); err != nil || len(result.Parts) != tc.fullParts || len(result.Calls) != len(tc.callBytes) {
				t.Fatalf("capture parts=%d calls=%d err=%v", len(result.Parts), len(result.Calls), err)
			}
			_, final, err := agentoutput.DecodeSealedPart(result.FinalPart)
			wantBytes := 0
			for _, count := range tc.callBytes {
				wantBytes += count
			}
			if err != nil || final.Bytes != wantBytes-tc.fullParts*agentoutput.SealBytes {
				t.Fatalf("embedded part bytes=%d, total=%d, err=%v", final.Bytes, wantBytes, err)
			}
			if len(store.objects) != tc.fullParts {
				t.Fatalf("wrote %d part objects, want %d", len(store.objects), tc.fullParts)
			}
			for i, part := range result.Parts {
				key := prefix + "/" + agentoutput.PartName(i+1)
				got, info, err := agentoutput.DecodeSealedPart(store.objects[key])
				if err != nil || info != part || got.Identity != capture.Identity {
					t.Fatalf("full part %s: %v", key, err)
				}
				if i == 0 && tc.fullParts != 0 && (got.Records[0].Call != 1 || got.Records[len(got.Records)-1].Call != 2) {
					t.Fatalf("capture did not seal across the two calls")
				}
			}
		})
	}
}

func TestFindingsCommitRefusesHistoricalManifest(t *testing.T) {
	store, providers := fixtureRun(t, "codex")
	p := providers[0]
	reviewBranch(t, store, p, "")
	n := normalizeRequest(p)
	const bucket = "mar-dev-bucket"
	prefix := "runs/" + fixtureRunID + "/"
	oldNormalize := prefix + manifests.NormalizationAttemptPath(p.ReviewerKey(), fixtureNorm)
	newNormalize := prefix + manifests.NormalizeResultPath(p.ReviewerKey(), fixtureNorm)
	oldConsolidate := prefix + manifests.ConsolidationAttemptPath(fixtureNorm)
	newConsolidate := prefix + manifests.ConsolidateResultPath(fixtureNorm)
	// The existence of an old commit alone rules out a second canonical
	// commit. Its contents are immaterial to a writer's collision check.
	store.objects[oldNormalize] = []byte("historical Normalize")
	if _, err := runStage(t, Normalize, store, n); err == nil || store.objects[newNormalize] != nil || string(store.objects[oldNormalize]) != "historical Normalize" {
		t.Fatalf("Normalize accepted both layouts: %v", err)
	}
	delete(store.objects, oldNormalize)
	if _, err := runStage(t, Normalize, store, n); err != nil {
		t.Fatal(err)
	}
	store.objects[oldConsolidate] = []byte("historical Consolidate")
	req := ConsolidateRequest{RunID: fixtureRunID, Bucket: bucket, Providers: providers, ConsolidationAttemptID: fixtureNorm, Fixture: true}
	if _, err := runStage(t, Consolidate, store, req); err == nil || store.objects[newConsolidate] != nil || string(store.objects[oldConsolidate]) != "historical Consolidate" {
		t.Fatalf("Consolidate accepted both layouts: %v", err)
	}
}

func TestFindingsCommitsKeepOutputWhenDiagnosticsAreInvalid(t *testing.T) {
	store, providers := fixtureRun(t, "codex")
	p := providers[0]
	reviewBranch(t, store, p, "")
	if _, err := runStage(t, Normalize, store, normalizeRequest(p)); err != nil {
		t.Fatal(err)
	}
	req := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Providers: providers, ConsolidationAttemptID: fixtureNorm, Fixture: true}
	if _, err := runStage(t, Consolidate, store, req); err != nil {
		t.Fatal(err)
	}
	prefix := "runs/" + fixtureRunID + "/"
	n, err := manifests.DecodeNormalizeResult(store.objects[prefix+manifests.NormalizeResultPath(p.ReviewerKey(), fixtureNorm)])
	if err != nil {
		t.Fatal(err)
	}
	c := storedConsolidate(t, store)
	n.Capture.Identity, c.Capture.Identity = agentoutput.Invocation{}, agentoutput.Invocation{}
	n.Measurements, c.Measurements = telemetry.Measurements{}, telemetry.Measurements{}
	encoded, err := n.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	gotN, err := manifests.ReadNormalizeResult(bytes.NewReader(encoded))
	if err != nil || gotN.Manifest.Outcome != "success" || !bytes.Equal(gotN.Findings, n.Findings) ||
		gotN.Manifest.ExecutionEvidence.Complete || gotN.Manifest.ExecutionEvidence.Gap == "" || gotN.Measurements.TaskUnavailable == "" {
		t.Fatalf("Normalize commit lost output or diagnostics gaps: %v", err)
	}
	encoded, err = c.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	gotC, err := manifests.ReadConsolidateResult(bytes.NewReader(encoded), nil)
	if err != nil || gotC.Manifest.Outcome != "success" || !bytes.Equal(gotC.Output, c.Output) ||
		gotC.Manifest.ExecutionEvidence.Complete || gotC.Manifest.ExecutionEvidence.Gap == "" || gotC.Measurements.TaskUnavailable == "" {
		t.Fatalf("Consolidate commit lost output or diagnostics gaps: %v", err)
	}
}

// If Normalize loses the write response for a committed result, orchestration
// resolves the existing commit without running the model or writing it again.
type normalizeReplyLossStore struct {
	*memStore
	resultKey  string
	resultPuts int
}

func (s *normalizeReplyLossStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if key != s.resultKey {
		return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
	}
	s.resultPuts++
	if err := s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType); err != nil {
		return err
	}
	return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, stageServiceError{code: "ServiceUnavailable", status: 503})
}

func TestResultRecoveryDoesNotReplayNormalization(t *testing.T) {
	store, providers := fixtureRun(t, "codex")
	branch := providers[0]
	reviewBranch(t, store, branch, "success")
	req := normalizeRequest(branch)
	key := "runs/" + fixtureRunID + "/" + manifests.NormalizeResultPath(branch.ReviewerKey(), fixtureNorm)
	recovering := &normalizeReplyLossStore{memStore: store, resultKey: key}
	if out, err := runStage(t, Normalize, recovering, req); err == nil || out.Status == StatusRecorded {
		t.Fatalf("lost response treated as success: %+v err=%v", out, err)
	}
	recovered, err := stage.RecordNormalizationLaunchFailure(t.Context(), recovering, nil, stage.NormalizationLaunchFailure{
		Identity: req.Identity(), Bucket: req.Bucket, Error: "States.TaskFailed",
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
	})
	if err != nil || recovered.Status != manifests.NormalizationRecorded || recovered.Manifest.Outcome != "success" {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
	result, err := manifests.DecodeNormalizeResult(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	var calls []json.RawMessage
	if recovering.resultPuts != 1 || json.Unmarshal(result.CallLog, &calls) != nil || len(calls) != 1 {
		t.Fatalf("Normalize repeated: result puts=%d call log=%s", recovering.resultPuts, result.CallLog)
	}
}
