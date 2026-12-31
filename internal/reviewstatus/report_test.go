package reviewstatus

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const runID = "testrun000000001"
const normID = "testnorm00000001"
const executionARN = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-j2EExb6HMc0p:testrun000000001"

// evidenceStore is the artifact store boundary: writes land in objects under
// full keys; reads also see the harness's run-relative artifacts.
type evidenceStore struct {
	artifactstest.Store
	run      artifactstest.Store
	fail     bool
	failWith error // write failure returned instead of the generic one
}

func (s *evidenceStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if s.failWith != nil {
		return s.failWith
	}
	if s.fail {
		return errors.New("backend secret payload")
	}
	store, key := s.source(key)
	return store.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}
func (s *evidenceStore) source(key string) (*artifactstest.Store, string) {
	if _, exists := s.Lookup(key); exists {
		return &s.Store, key
	}
	if rel, ok := strings.CutPrefix(key, "runs/"+runID+"/"); ok {
		if _, exists := s.run.Lookup(rel); exists {
			return &s.run, rel
		}
	}
	return &s.Store, key
}
func (s *evidenceStore) get(key string) ([]byte, bool) {
	store, key := s.source(key)
	return store.Lookup(key)
}
func (s *evidenceStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	store, key := s.source(key)
	return store.GetExact(ctx, bucket, key, dest, max)
}
func (s *evidenceStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	store, key := s.source(key)
	return store.GetVerified(ctx, bucket, key, dest, size, sum)
}

func TestReporterLogsSafeCheckTimingWithoutWritingObjects(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	s := &evidenceStore{}
	h.r.Evidence = s
	h.execution.history = []types.HistoryEvent{{Id: 1, Type: types.HistoryEventTypeExecutionStarted, ExecutionStartedEventDetails: &types.ExecutionStartedEventDetails{Input: aws.String("secret input")}}}
	h.execution.history = append(h.execution.history,
		types.HistoryEvent{Id: 2, Type: types.HistoryEventTypeTaskScheduled, TaskScheduledEventDetails: &types.TaskScheduledEventDetails{Parameters: aws.String(`{"Overrides":{"MAR_ECS_COMPLETION_TOKEN":"PRIVATE_COMPLETION_TOKEN"}}`)}},
		types.HistoryEvent{Id: 3, Type: types.HistoryEventTypeTaskSubmitted, TaskSubmittedEventDetails: &types.TaskSubmittedEventDetails{Output: aws.String(`{"MAR_ECS_COMPLETION_TOKEN":"PRIVATE_COMPLETION_TOKEN"}`)}},
		types.HistoryEvent{Id: 4, Type: types.HistoryEventTypeTaskFailed, TaskFailedEventDetails: &types.TaskFailedEventDetails{Cause: aws.String(`{"MAR_ECS_COMPLETION_TOKEN":"PRIVATE_COMPLETION_TOKEN"}`)}},
	)
	logs := logctxtest.Capture(t, "report")
	h.report(t)
	if strings.Contains(logs.String(), "secret input") || strings.Contains(logs.String(), "PRIVATE_COMPLETION_TOKEN") ||
		!strings.Contains(logs.String(), "github_check_update") || len(s.Objects) != 0 {
		t.Fatal("unsafe or absent diagnostics or unexpected status objects")
	}
}

type executionStub struct {
	description   sfn.DescribeExecutionOutput
	history       []types.HistoryEvent
	beforeHistory func()
}

func (s *executionStub) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &s.description, nil
}
func (s *executionStub) GetExecutionHistory(_ context.Context, in *sfn.GetExecutionHistoryInput, _ ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	if aws.ToBool(in.IncludeExecutionData) {
		return nil, errors.New("reporter requested raw execution payloads")
	}
	if in.NextToken == nil && s.beforeHistory != nil {
		s.beforeHistory()
	}
	// Force pagination, including ancestry across pages.
	if len(s.history) > 1 && in.NextToken == nil {
		return &sfn.GetExecutionHistoryOutput{Events: s.history[:1], NextToken: aws.String("next")}, nil
	}
	if in.NextToken != nil {
		return &sfn.GetExecutionHistoryOutput{Events: s.history[1:]}, nil
	}
	return &sfn.GetExecutionHistoryOutput{Events: s.history}, nil
}

type harness struct {
	t          *testing.T
	store      *evidenceStore
	r          Reporter
	execution  *executionStub
	objects    map[string][]byte
	checks     []Check
	eyes       int
	eyesStatus int
	headStatus int
	requests   int
	input      cloudstage.PrepareRequest
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, objects: map[string][]byte{}}
	h.store = &evidenceStore{Store: artifactstest.Store{Objects: map[string][]byte{}}, run: artifactstest.Store{Objects: h.objects}}
	h.input = cloudstage.PrepareRequest{RunID: runID, Repository: "acme/widget", PullNumber: 7, Bucket: "test-artifacts", ConsolidationAttemptID: normID, Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}, {Provider: "claude", ProviderAttemptID: "claudeattempt001"}}}
	raw, _ := json.Marshal(h.input)
	h.execution = &executionStub{description: sfn.DescribeExecutionOutput{Input: aws.String(string(raw)), Status: types.ExecutionStatusRunning}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/check-runs"):
			items := []any{}
			for i, c := range h.checks {
				items = append(items, map[string]any{"id": i + 1, "external_id": c.RunID, "head_sha": c.Head, "name": c.Name, "status": c.Status, "conclusion": c.Conclusion, "output": c.Output, "details_url": c.DetailsURL, "app": map[string]int{"id": 17}})
			}
			json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/check-runs/"):
			var id int
			fmt.Sscanf(r.URL.Path, "/repos/acme/widget/check-runs/%d", &id)
			if id < 1 || id > len(h.checks) {
				http.Error(w, "unknown", 404)
				return
			}
			c := h.checks[id-1]
			json.NewEncoder(w).Encode(map[string]any{"id": id, "external_id": c.RunID, "head_sha": c.Head, "name": c.Name, "status": c.Status, "conclusion": c.Conclusion, "output": c.Output, "app": map[string]int{"id": 17}})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/check-runs"):
			var c Check
			if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
				t.Error(err)
			}
			h.checks = append(h.checks, c)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": len(h.checks), "external_id": c.RunID, "head_sha": c.Head, "name": c.Name, "status": c.Status, "conclusion": c.Conclusion, "output": c.Output, "app": map[string]int{"id": 17}})
		case r.Method == "PATCH" && strings.Contains(r.URL.Path, "/check-runs/"):
			var id int
			fmt.Sscanf(r.URL.Path, "/repos/acme/widget/check-runs/%d", &id)
			if id < 1 || id > len(h.checks) {
				t.Errorf("unknown Check %d", id)
				http.Error(w, "unknown", 404)
				return
			}
			before := h.checks[id-1]
			if err := json.NewDecoder(r.Body).Decode(&h.checks[id-1]); err != nil {
				t.Error(err)
			}
			// Match GitHub: a completed Check cannot be reopened.
			if before.Status == "completed" && h.checks[id-1].Status != "completed" {
				h.checks[id-1].Status = before.Status
				h.checks[id-1].Conclusion = before.Conclusion
			}
			c := h.checks[id-1]
			json.NewEncoder(w).Encode(map[string]any{"id": id, "external_id": c.RunID, "head_sha": c.Head, "name": c.Name, "status": c.Status, "conclusion": c.Conclusion, "output": c.Output, "app": map[string]int{"id": 17}})
		case r.Method == "POST" && r.URL.Path == "/repos/acme/widget/issues/7/reactions":
			if h.eyesStatus != 0 {
				http.Error(w, "reaction rejected", h.eyesStatus)
				return
			}
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["content"] != "eyes" {
				t.Errorf("reaction = %v", body)
			}
			h.eyes++
		case r.Method == "GET" && r.URL.Path == "/repos/acme/widget/pulls/7":
			if h.headStatus != 0 {
				http.Error(w, "head lookup failed", h.headStatus)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": strings.Repeat("b", 40)}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.Error(w, "bad request", 400)
		}
	}))
	t.Cleanup(server.Close)
	h.r = Reporter{SFN: h.execution, Evidence: h.store, ExecutionPrefix: "arn:aws:states:us-east-1:123456789012:execution:", Bucket: h.input.Bucket,
		Read: func(_ context.Context, key string) ([]byte, error) {
			return h.objects[strings.TrimPrefix(key, "runs/"+runID+"/")], nil
		},
		ReadProviderManifest: func(ctx context.Context, run string, id stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
			return stage.LoadProviderManifest(ctx, h.store, h.input.Bucket, run, id)
		},
		GitHub: func(context.Context, string) (GitHub, error) {
			return GitHub{URL: server.URL, Token: "test-token", AppID: 17}, nil
		},
	}
	return h
}

func (h *harness) put(path string, value any) { h.objects[path], _ = json.Marshal(value) }

func (h *harness) preparedManifest() stage.LoadedRun {
	h.t.Helper()
	loaded, _, err := stage.DecodePrepareResult(h.objects[artifacts.PrepareResultPath], runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return loaded
}

func (h *harness) putPrepare(run prepare.Manifest) {
	h.t.Helper()
	if run.Settings != nil {
		run.Repository.ID = run.Settings.RepositoryID
	}
	diff := []byte("d")
	for i := range run.Artifacts {
		if run.Artifacts[i].Path == "diff.patch" {
			run.Artifacts[i].SizeBytes, run.Artifacts[i].SHA256 = artifacts.HashBytes(diff)
		}
	}
	raw, err := json.Marshal(run)
	if err != nil {
		h.t.Fatal(err)
	}
	h.objects[artifacts.PrepareResultPath] = testevidence.Preparation(h.t, raw, diff)
}

func (h *harness) admit(run, head, outcome string, checkpoint *reviewprogress.Checkpoint) {
	h.put(cloudstage.AdmissionPath, cloudstage.AdmissionHandoff{
		Schema: cloudstage.AdmissionSchema, RepositoryID: 1, InputSHA256: strings.Repeat("1", 64),
		Admission: reviewprogress.Admission{RunID: run, Rejection: outcome, Ordinal: 1,
			Automatic: h.input.Automatic, Head: head, Base: strings.Repeat("e", 40), Checkpoint: checkpoint},
	})
}

func (h *harness) reviewResult(path string) (manifests.ProviderAttempt, error) {
	loaded, err := manifests.DecodeReviewResult(h.objects[path])
	return loaded.Manifest, err
}

func (h *harness) putReview(m manifests.ProviderAttempt, native []byte, capture *reviewer.SealedEvidence) {
	h.t.Helper()
	if capture != nil {
		m.ExecutionEvidence = nil
	}
	result := manifests.ReviewResult{SchemaVersion: manifests.ReviewResultSchema, Manifest: m,
		NativeOutput: native, Capture: capture, Measurements: telemetry.UnstartedMeasurements()}
	if capture != nil {
		result.Manifest.ExecutionEvidence = result.CaptureReference()
	}
	h.objects[manifests.ReviewResultPath(m.Provider, m.ReviewerKey(), m.ProviderAttemptID)] = testevidence.Gzip(h.t, result)
}

func TestIncompleteEvidenceNotesFollowReviewAndNormalizeStatus(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	p := h.input.Providers[0]
	path := manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
	review, err := manifests.DecodeReviewResult(h.objects[path])
	if err != nil {
		t.Fatal(err)
	}
	h.putReview(review.Manifest, review.NativeOutput, &reviewer.SealedEvidence{
		Identity: agentoutput.Invocation{Local: "localcapture0001"},
		Metadata: reviewer.EvidenceIndex{
			Version: "execution-evidence.v1", Operation: "review", Provider: p.Provider,
			Model: review.Manifest.Model, Reasoning: review.Manifest.Reasoning, Gap: "capture interrupted",
		},
	})

	normalized := h.normalization(0, nil)
	doc, err := testevidence.ReadGzip[manifests.NormalizeResult](h.objects[normalized.ManifestPath])
	if err != nil {
		t.Fatal(err)
	}
	doc.Capture.Metadata.Complete = false
	doc.Capture.Metadata.Gap = "capture interrupted"
	doc.Manifest.ExecutionEvidence = manifests.ResultCaptureReference(doc.Capture, normalized.ManifestPath)
	raw, err := manifests.EncodeNormalizeResult(doc)
	if err != nil {
		t.Fatal(err)
	}
	h.objects[normalized.ManifestPath] = raw

	got := h.report(t).Output.Summary
	want := "- **codex:** finished successfully\n" +
		"- **codex logs:** some logs from this run were not saved; the operator can check the private Review result for this attempt.\n" +
		"- **codex Normalize:** finished successfully\n" +
		"- **codex Normalize logs:** some logs from this run were not saved; the operator can check the private Normalize result for this attempt."
	if !strings.Contains(got, want) {
		t.Fatalf("diagnostics notes must follow their stage status:\n%s", got)
	}
}

func TestTerminalResultCannotConfuseOrchestrationWithReviewSuccess(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.provider(0, "success")
	h.provider(1, "usage_limit")
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil {
		t.Fatal(err)
	}
	if result.RunID != runID || result.Status != "completed" || result.Conclusion != "action_required" {
		t.Fatalf("false workflow success: %+v", result)
	}
	if len(h.checks) != 1 || result.Conclusion != h.checks[0].Conclusion {
		t.Fatal("workflow projection diverged from Check")
	}
}

func TestCheckSummaryQualifiesIncrementalScopeFromRanges(t *testing.T) {
	base := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name     string
		ranges   *prepare.ReviewRange
		wantNote bool
	}{
		{
			name:   "full",
			ranges: &prepare.ReviewRange{Scope: "full", BaseCommit: base, Reason: "no successful review"},
		},
		{
			name:     "mixed",
			ranges:   &prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("d", 40), Reason: "changes since successful review"},
			wantNote: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			run := h.preparedManifest().Manifest
			run.Admission = &reviewprogress.Admission{RunID: run.RunID, Ordinal: 1, Head: run.HeadCommit, Base: run.BaseCommit}
			if tc.wantNote {
				run.Admission.Checkpoint = &reviewprogress.Checkpoint{Ordinal: 1, Head: strings.Repeat("d", 40), Base: run.BaseCommit}
				run.ChangedLFSPaths = []string{`"assets/sound.wav"`}
			}
			run.ReviewRange = tc.ranges
			h.putPrepare(run)
			check := h.report(t)
			// A shared checkpoint must not read as every reviewer's coverage.
			if strings.Contains(check.Output.Summary, "earlier findings are not reassessed") != tc.wantNote ||
				strings.Contains(check.Output.Summary, "a reviewer that failed or was added since then does not separately review the earlier changes") != tc.wantNote {
				t.Fatalf("summary=%s", check.Output.Summary)
			}
			if strings.Contains(check.Output.Summary, "Git LFS contents were not reviewed") != tc.wantNote || strings.Contains(check.Output.Summary, `"assets/sound.wav"`) != tc.wantNote {
				t.Fatalf("LFS disclosure: %s", check.Output.Summary)
			}
		})
	}
}
func (h *harness) prepared() {
	arts := []prepare.Artifact{}
	for _, p := range []string{"checkout.tar.gz", "diff.patch"} {
		arts = append(arts, prepare.Artifact{Path: p, SizeBytes: 1, SHA256: strings.Repeat("a", 64)})
	}
	h.putPrepare(prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: runID, Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 7, BaseCommit: strings.Repeat("c", 40), HeadCommit: strings.Repeat("a", 40), MergeBaseCommit: strings.Repeat("c", 40), SelectedReviewers: []string{"codex", "claude"}, PreparedAt: "2026-09-07T00:00:00Z", Artifacts: arts})
}
func nativeBody(provider string) []byte {
	return []byte("The " + provider + " review found that the parser panics on empty input.\n")
}
func (h *harness) provider(index int, class string) {
	p := h.input.Providers[index]
	m := manifests.ProviderAttempt{CheckoutIntegrity: "unknown", SchemaVersion: manifests.ProviderAttemptSchema, RunID: runID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1}, Model: "test", Reasoning: "low", Outcome: "failed", Classification: class, StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:01:00Z", ElapsedMS: 60000}
	var body []byte
	if class == "success" {
		body = nativeBody(p.Provider)
		m.Outcome = "success"
		size, sum := artifacts.HashBytes(body)
		m.NativeOutput = &manifests.RetainedObject{SizeBytes: size, SHA256: sum}
	}
	if len(h.objects[artifacts.PrepareResultPath]) > 0 {
		loaded := h.preparedManifest()
		m.Input.RunManifestSizeBytes, m.Input.RunManifestSHA256 = loaded.Size, loaded.SHA256
	}
	h.putReview(m, body, nil)
}

func (h *harness) normalization(index int, runErr error) stage.NormalizationResult {
	h.t.Helper()
	p := h.input.Providers[index]
	id := stage.NormalizationIdentity{RunID: runID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: normID}
	work, err := stage.PrepareNormalization(context.Background(), h.store, h.input.Bucket, id)
	if err != nil {
		h.t.Fatal(err)
	}
	store := func(name string, raw []byte) *manifests.RetainedObject {
		size, sum := artifacts.HashBytes(raw)
		return &manifests.RetainedObject{Path: name, SizeBytes: size, SHA256: sum}
	}
	instruction, version, _ := findings.InstructionFor(findings.OpNormalize)
	inst := store("instruction", []byte(instruction))
	now := time.Now().UTC().Format(time.RFC3339)
	m := manifests.NormalizationAttempt{
		SchemaVersion: manifests.NormalizationAttemptSchema, RunID: runID, ReviewerID: work.Identity.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: normID,
		Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning, Input: work.Input, StartedAt: now, CompletedAt: now,
		Instruction: &manifests.VersionedObject{Path: inst.Path, Version: version, SizeBytes: inst.SizeBytes, SHA256: inst.SHA256},
		CallLog:     store("call-log", []byte("[]\n")),
		Outcome:     "failed", Classification: string(reviewer.Classify(runErr)), Failure: reviewer.FailureMessage(runErr),
	}
	status := manifests.NormalizationFailed
	var doc []byte
	if runErr == nil {
		body := nativeBody(p.Provider)
		doc, _ = json.Marshal(findings.FindingDocument{Version: findings.NormalizationSchemaVersion, SourceSHA256: fmt.Sprintf("%x", sha256.Sum256(body)), NextID: 2, Complete: true,
			Selections: []findings.FindingSelection{{ID: "entry-1", Kind: "finding", Start: 0, End: len(body) - 1, Comment: "### Empty input panics\n\nThe parser panics on empty input."}}})
		m.Outcome, status = "success", manifests.NormalizationRecorded
		m.NormalizationOutput = store(manifests.NormalizationOutputName, doc)
	}
	path := manifests.NormalizeResultPath(id.ReviewerKey(), normID)
	identity := agentoutput.Invocation{Local: "localcapture0001"}
	spool := agentoutput.NewSpool(identity, false, nil)
	part, _, _ := spool.Finish()
	final, _, err := agentoutput.EncodeSealedPart(part)
	if err != nil {
		h.t.Fatal(err)
	}
	capture := &reviewer.SealedEvidence{Identity: identity, Parts: []agentoutput.PartInfo{}, FinalPart: final,
		Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: string(findings.OpNormalize),
			Provider: m.Agent, Model: m.Model, Reasoning: m.Reasoning, Complete: true}}
	m.ExecutionEvidence = &reviewer.EvidenceReference{Path: path, Complete: true}
	result := manifests.NormalizeResult{SchemaVersion: manifests.NormalizeResultSchema, Manifest: m, Instruction: []byte(instruction),
		Findings: doc, Capture: capture, CallLog: []byte("[]\n"), Measurements: telemetry.UnstartedMeasurements()}
	raw := testevidence.Gzip(h.t, result)
	h.objects[path] = raw
	size, sum := artifacts.HashBytes(raw)
	return stage.NormalizationResult{Identity: work.Identity, Manifest: m, Status: status, ManifestPath: path, ManifestSize: size, ManifestSHA256: sum}
}

func (h *harness) normalized(class string, warnings ...manifests.FidelityWarningRecord) {
	sha := strings.Repeat("a", 64)
	retained := func(path string) *manifests.RetainedObject {
		return &manifests.RetainedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	linked := func(path string) manifests.LinkedObject {
		return manifests.LinkedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	m := manifests.ConsolidationAttempt{Agent: "codex", SchemaVersion: manifests.ConsolidationAttemptSchema, RunID: runID, ConsolidationAttemptID: normID, Model: "test", Reasoning: "low", Outcome: "failed", Classification: class, StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:01:00Z", ElapsedMS: 60000}
	var warningsRaw []byte
	if class == "success" {
		_, groupVersion, _ := findings.InstructionFor(findings.OpConsolidate)
		m.Outcome = "success"
		m.ConsolidatedOutput = retained("normalized-output")
		m.CallLog = retained("call-log")
		m.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: sha, Version: groupVersion}
		m.OutputSchema = &manifests.VersionedObject{Path: "output-schema", SizeBytes: 1, SHA256: sha, Version: findings.SchemaVersion}
		m.Input = &manifests.ConsolidationInput{RunManifest: linked("run-manifest.json"), Diff: linked("diff.patch"), Providers: []manifests.ConsolidationProviderInput{{Provider: "codex", ProviderAttemptID: h.input.Providers[0].ProviderAttemptID, AttemptManifest: linked(manifests.ReviewResultPath("codex", "codex", h.input.Providers[0].ProviderAttemptID))}}}
		if warnings == nil {
			warnings = []manifests.FidelityWarningRecord{}
		}
		warningsRaw, _ = json.Marshal(manifests.FidelityWarnings{SchemaVersion: manifests.FidelityWarningsSchema, RunID: runID, ConsolidationAttemptID: normID, Warnings: warnings})
		size, sum := artifacts.HashBytes(warningsRaw)
		m.Warnings = &manifests.RetainedObject{Path: manifests.ConsolidationWarningsName, SizeBytes: size, SHA256: sum}
	}
	result := manifests.ConsolidateResult{SchemaVersion: manifests.ConsolidateResultSchema, Manifest: m, Warnings: warningsRaw}
	h.objects[manifests.ConsolidateResultPath(normID)] = testevidence.Gzip(h.t, result)
}
func entered(id int64, name string) types.HistoryEvent {
	return types.HistoryEvent{Id: id, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + name)}}
}
func ended(id, previous int64, kind types.HistoryEventType) types.HistoryEvent {
	return types.HistoryEvent{Id: id, PreviousEventId: previous, Type: kind}
}
func (h *harness) report(t *testing.T) Check {
	t.Helper()
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 1 {
		t.Fatalf("checks = %d", len(h.checks))
	}
	if h.checks[0].DetailsURL != "https://github.com/acme/widget/pull/7" {
		t.Fatalf("check details must link to reviewed PR: %q", h.checks[0].DetailsURL)
	}
	return h.checks[0]
}

func TestProgressThenPartialCompletionUpdatesOnePinnedCheck(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview1"), entered(2, "ClaudeReview1")}
	c := h.report(t)
	if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex:** running") || h.eyes != 1 {
		t.Fatalf("progress = %+v eyes=%d", c, h.eyes)
	}
	h.provider(0, "success")
	h.provider(1, "usage_limit")
	h.normalized("success")
	h.execution.history = append(h.execution.history, ended(3, 1, types.HistoryEventTypeTaskSucceeded), ended(4, 2, types.HistoryEventTypeTaskSucceeded), entered(5, "Finalize"), ended(6, 5, types.HistoryEventTypeTaskSucceeded))
	h.execution.description.Status = types.ExecutionStatusSucceeded
	c = h.report(t)
	if c.Conclusion != "action_required" || c.Head != strings.Repeat("a", 40) || !strings.Contains(c.Output.Summary, "subscription usage limit reached") || !strings.Contains(c.Output.Summary, "**Publish:** finished successfully") {
		t.Fatalf("completion = %+v", c)
	}
	// A late progress notification must reload the final state, not regress it.
	c = h.report(t)
	if c.Status != "completed" || len(h.checks) != 1 {
		t.Fatalf("late update = %+v", c)
	}
}

func TestOperationalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, provider, norm string
		status               types.ExecutionStatus
		final                types.HistoryEventType
		want, detail         string
		wantTitle            string
	}{
		{"success", "success", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "success", "Review completed", "Review completed"},
		{"login", "authentication_required", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "action_required", "sign-in required", "Review incomplete — action required"},
		{"native timeout", "timed_out", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "failure", "ran out of time before finishing", "Review incomplete — errors occurred"},
		{"normalization failure", "success", "invalid_output", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "failure", "no review published", "Review incomplete — errors occurred"},
		{"publication failure", "success", "success", types.ExecutionStatusFailed, types.HistoryEventTypeTaskFailed, "failure", "**Publish:** failed", "Review incomplete — errors occurred"},
		{"workflow timeout", "success", "success", types.ExecutionStatusTimedOut, types.HistoryEventTypeTaskTimedOut, "timed_out", "workflow timed out", "Review incomplete — timed out"},
		{"workflow stopped", "success", "success", types.ExecutionStatusAborted, types.HistoryEventTypeTaskFailed, "cancelled", "workflow was stopped", "Review incomplete — stopped"},
		{"redrive deadline without counted failures", "success", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "timed_out", "workflow timed out", "Review incomplete — timed out"},
		{"aborted with action required", "authentication_required", "success", types.ExecutionStatusAborted, types.HistoryEventTypeTaskFailed, "cancelled", "workflow was stopped", "Review incomplete — stopped"},
		{"timed out with action required", "authentication_required", "success", types.ExecutionStatusTimedOut, types.HistoryEventTypeTaskTimedOut, "timed_out", "workflow timed out", "Review incomplete — timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.provider(0, "success")
			h.normalization(0, nil)
			h.provider(1, tc.provider)
			if tc.provider == "success" {
				h.normalization(1, nil)
			}
			h.normalized(tc.norm)
			h.execution.description.Status = tc.status
			if tc.name == "redrive deadline without counted failures" {
				h.execution.description.Error = aws.String(cloudstage.ExecutionDeadlineFailure)
			}
			h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, tc.final)}
			logs := logbudgettest.Capture(t, "reviewstatus")
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
			if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.ReportResult), Event{ExecutionARN: executionARN}); err != nil {
				t.Fatal(err)
			}
			if len(h.checks) != 1 {
				t.Fatalf("expected one Check update, got %d", len(h.checks))
			}
			c := h.checks[0]
			if c.Conclusion != tc.want || (tc.wantTitle != "" && c.Output.Title != tc.wantTitle) || !strings.Contains(c.Output.Summary+c.Output.Title, tc.detail) {
				t.Fatalf("check = %+v", c)
			}
			logbudgettest.Check(t, logbudget.Report, logs.Bytes())
		})
	}
}

// A completed report reads every default reviewer's review and normalization
// evidence, so the report allowance is measured at the qualified reviewer count.
func TestFourReviewerCompletedReportLogBudget(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.input.Providers = nil
	var selected []string
	for _, instance := range reviewsettings.Defaults().ReviewerInstances() {
		if !instance.Reviewer.Enabled {
			continue
		}
		selected = append(selected, instance.ID)
		h.input.Providers = append(h.input.Providers, cloudstage.ProviderWork{
			Provider: instance.Provider, ReviewerID: instance.ID,
			ProviderAttemptID: instance.Provider + strings.Repeat("0", 16-len(instance.Provider)),
		})
	}
	if len(h.input.Providers) != 4 {
		t.Fatalf("qualification specifies four default reviewers, got %d", len(h.input.Providers))
	}
	run := h.preparedManifest().Manifest
	run.SelectedReviewers = selected
	h.putPrepare(run)
	input, err := json.Marshal(h.input)
	if err != nil {
		t.Fatal(err)
	}
	h.execution.description.Input = aws.String(string(input))
	for i := range h.input.Providers {
		h.provider(i, "success")
		h.normalization(i, nil)
	}
	h.normalized("success")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	logs := logbudgettest.Capture(t, "reviewstatus")
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.ReportResult), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 1 || h.checks[0].Conclusion != "success" {
		t.Fatalf("four-reviewer report did not complete successfully: %+v", h.checks)
	}
	for _, p := range h.input.Providers {
		if !strings.Contains(h.checks[0].Output.Summary, p.ReviewerID) {
			t.Fatalf("report omitted reviewer %s: %s", p.ReviewerID, h.checks[0].Output.Summary)
		}
	}
	logbudgettest.Check(t, logbudget.Report, logs.Bytes())
}

// PR 31: the shared Codex subscription limit failed the Codex review and every
// normalization, so nothing published. The Check must ask for operator action and
// name the limited findings agent instead of a generic provider-process failure.
func TestStageFailuresLinkToSelectedProviderAccounts(t *testing.T) {
	for _, operation := range []string{"extraction", "combination", "blocked combination"} {
		t.Run(operation, func(t *testing.T) {
			h := newHarness(t)
			h.r.ManagementURL = "https://management.example.test"
			h.prepared()
			run := h.preparedManifest().Manifest
			settings := reviewsettings.Defaults()
			settings.Normalize = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
			settings.Consolidate = &reviewsettings.AgentSelection{Agent: reviewer.Grok, Selection: reviewsettings.Selection{Model: "grok-4.6", Reasoning: "low"}}
			run.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: run.Repository.ID, Settings: settings}
			h.putPrepare(run)
			for i := range h.input.Providers {
				h.provider(i, "success")
				var err error
				if operation != "combination" {
					err = &reviewer.Error{Classification: reviewer.UsageLimit, Message: "fixture subscription limit"}
				}
				h.normalization(i, err)
			}
			want := reviewer.Claude
			if operation == "combination" {
				h.normalized("authentication_required")
				result := h.consolidationResult()
				result.Manifest.Agent = reviewer.Grok
				h.objects[manifests.ConsolidateResultPath(normID)] = testevidence.Gzip(h.t, result)
				want = reviewer.Grok
			}
			consolidate := "**Consolidate"
			if operation == "blocked combination" { // Grok never ran, so its account is not the problem.
				var ids []stage.ProviderAttemptIdentity
				for _, p := range h.input.Providers {
					ids = append(ids, stage.ProviderAttemptIdentity{Provider: p.Provider, ReviewerID: p.ReviewerID, AttemptID: p.ProviderAttemptID})
				}
				if r := stage.ExecuteConsolidate(t.Context(), stage.ConsolidateRequest{Store: h.store, Bucket: h.input.Bucket, RunID: runID, ConsolidationAttemptID: normID, Providers: ids}); reviewer.Classify(r.Err) != reviewer.UsageLimit {
					t.Fatalf("blocked Consolidate: %+v", r)
				}
				consolidate = "**Consolidate:** could not run because Normalize did not produce a usable result"
			}
			h.execution.description.Status = types.ExecutionStatusSucceeded
			check := h.report(t)
			if check.Conclusion != "action_required" || !strings.Contains(check.Output.Summary, " ("+findings.ProviderHeading(want)+"):** ") || !strings.Contains(check.Output.Summary, "/connections/"+want+")") || strings.Count(check.Output.Summary, "/connections/") != 1 || !strings.Contains(check.Output.Summary, consolidate) {
				t.Fatalf("wrong stage account guidance: %+v", check)
			}
		})
	}
}

func TestCodexUsageLimitDuringNormalizationRequiresAction(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "success")
	h.normalization(1, &reviewer.Error{Provider: "normalizer", Classification: reviewer.UsageLimit, Phase: "dispatch", Message: "Codex subscription usage limit was reached; vendor reports try again at Sep 30th, 2026 3:02 PM"})
	h.normalized("usage_limit")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	c := h.report(t)
	if c.Conclusion != "action_required" || c.Output.Title != "Review incomplete — action required" {
		t.Fatalf("check = %+v", c)
	}
	for _, want := range []string{
		"**claude Normalize (Codex):** subscription usage limit reached — reconnect another account in MAR management, wait for the provider allowance to reset, or update the subscription; this review will not retry automatically",
		"Diagnostic: " + findings.LiteralMarkdown("Codex subscription usage limit was reached; vendor reports try again at Sep 30th, 2026 3:02 PM"),
		"no review published",
	} {
		if !strings.Contains(c.Output.Summary, want) {
			t.Fatalf("summary lacks %q:\n%s", want, c.Output.Summary)
		}
	}
}

// Native diagnoses reach both public status surfaces through the committed
// host record, preserving each provider's safe message and reset information.
func TestProviderFailuresShareCheckAndReviewGuidance(t *testing.T) {
	const usageGuidance = "subscription usage limit reached — reconnect another account in MAR management, wait for the provider allowance to reset, or update the subscription; this review will not retry automatically"
	for _, tc := range []struct {
		name, provider, diagnostic, guidance, detail, conclusion string
		class                                                    reviewer.Classification
	}{
		{"Codex quota", reviewer.Codex, "You've hit your usage limit. try again at Sep 30th, 2026 3:02 PM", usageGuidance, "vendor reports try again at Sep 30th, 2026 3:02 PM", "action_required", reviewer.UsageLimit},
		{"Claude quota", reviewer.Claude, "You've hit your session limit", usageGuidance, "subscription usage limit was reached", "action_required", reviewer.UsageLimit},
		{"Grok quota", reviewer.Grok, "You've hit the rate limit for your plan", usageGuidance, "subscription usage limit was reached", "action_required", reviewer.UsageLimit},
		{"Muse quota", reviewer.Muse, "run ended with Failed: API error 429 [request_id=private-request]: Subscription quota exhausted. Your usage window resets at 2026-10-05T00:00:00Z. (rate_limit_error)", usageGuidance, "vendor reports usage window resets at 2026-10-05T00:00:00Z", "action_required", reviewer.UsageLimit},
		{"Muse invalid reset", reviewer.Muse, "run ended with Failed: API error 429: Subscription quota exhausted. Your usage window resets at 2026-02-30T00:00:00Z. (rate_limit_error)", usageGuidance, "subscription quota was exhausted", "action_required", reviewer.UsageLimit},
		{"Muse secret reset", reviewer.Muse, "run ended with Failed: API error 429: Subscription quota exhausted. Your usage window resets at sk-ant-api03-" + strings.Repeat("A", 24) + ". (rate_limit_error)", usageGuidance, "subscription quota was exhausted", "action_required", reviewer.UsageLimit},
		{"Antigravity individual quota", reviewer.Antigravity, `AGY_ERROR: {"short_error":"Model request failed: Individual quota reached. Resets in 75h0m2s; private@example.test","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true,"error_id":"private-error-id"}`, usageGuidance, "vendor reports reset in 75h0m2s", "action_required", reviewer.UsageLimit},
		{"Antigravity unknown 429", reviewer.Antigravity, "API error 429: capacity exhausted", "the provider's tool stopped with an error — ask the operator to check the logs for this run", "the provider's tool stopped with an error", "failure", reviewer.NativeFailed},
		{"Muse reconnect", reviewer.Muse, "Your saved login is no longer valid.", "sign-in required — ask the operator to reconnect this provider in MAR Connections", "Muse browser sign-in has expired; reconnect Muse in Connections", "action_required", reviewer.AuthenticationRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.provider == reviewer.Codex {
				h.input.Providers[0].Provider = reviewer.Claude
			}
			h.input.Providers[1].Provider = tc.provider
			raw, _ := json.Marshal(h.input)
			h.execution.description.Input = aws.String(string(raw))
			h.execution.description.Status = types.ExecutionStatusSucceeded
			h.prepared()
			run := h.preparedManifest().Manifest
			run.SelectedReviewers = []string{h.input.Providers[0].Provider, tc.provider}
			h.putPrepare(run)
			h.provider(0, "success")
			h.normalization(0, nil)
			h.provider(1, string(tc.class))
			p := h.input.Providers[1]
			path := manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
			m, err := h.reviewResult(path)
			if err != nil {
				t.Fatal(err)
			}
			runErr := reviewer.ClassifyNativeFailure(tc.provider, "exec", reviewer.ProcessResult{ExitCode: 1, Stderr: []byte(tc.diagnostic)}, nil)
			if reviewer.Classify(runErr) != tc.class {
				t.Fatalf("native class=%s: %v", reviewer.Classify(runErr), runErr)
			}
			// The harness seed is replaced by the stage's actual completion write.
			delete(h.objects, path)
			committed := stage.CommitProvider(context.Background(), stage.ProviderCommit{Store: h.store, Bucket: h.input.Bucket,
				Manifest: m, Started: time.Now().Add(-time.Minute), RunErr: runErr})
			if !stage.ManifestCommitted(committed) {
				t.Fatalf("completion not committed: %v", committed.Err)
			}
			path = manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
			h.objects[path] = h.store.Objects["runs/"+runID+"/"+path]
			result, err := manifests.DecodeReviewResult(h.objects[path])
			m = result.Manifest
			if err != nil || !strings.Contains(m.Failure, tc.detail) {
				t.Fatalf("completion lost native cause: %+v %v", m, err)
			}
			h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return false, nil }
			// Eligibility remains with the existing recovery contract. These
			// outcomes are ineligible, so neither surface promises a Resume action.
			h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) { return false, nil }
			check := h.report(t)
			if check.Conclusion != tc.conclusion || len(check.Actions) != 0 || !strings.Contains(check.Output.Summary, ":** "+tc.guidance+"\n") || !strings.Contains(check.Output.Summary, "Diagnostic: "+findings.LiteralMarkdown(m.Failure)) {
				t.Fatalf("Check lost guidance/cause or claimed success/resume: %+v", check)
			}
			grouped, err := findings.RunConsolidate(context.Background(), findings.NewDispatch(reviewer.Config{}), findings.PipelineWork{Agent: "codex", WorkDir: t.TempDir(), Model: "test", Reasoning: "low"}, []findings.ProviderSource{
				{Provider: reviewer.Codex, ReviewerID: "successful-review", Model: "test", Body: []byte("No findings."), Classification: "success"},
				{Provider: tc.provider, Model: "test", Classification: m.Classification, Failure: m.Failure},
			}, nil)
			if err != nil || grouped.Final == nil {
				t.Fatalf("host summary: %v", err)
			}
			summary := grouped.Final.Review.OverallMarkdown
			if !strings.Contains(summary, "1 of 2 reviewers completed") || !strings.Contains(summary, "unavailable: "+tc.guidance+".") || !strings.Contains(summary, findings.LiteralMarkdown(m.Failure)) {
				t.Fatalf("review lost guidance/cause: %s", summary)
			}
			for _, withheld := range []string{"private-request", "2026-02-30", "sk-ant-api03-"} {
				if strings.Contains(check.Output.Summary+summary, withheld) || strings.Contains(check.Output.Summary+summary, findings.LiteralMarkdown(withheld)) {
					t.Fatalf("private or invalid native detail reached public output: %s", withheld)
				}
			}
		})
	}
}

func TestAntigravityStartupFailureCheckGuidance(t *testing.T) {
	const (
		startupMessage  = "provider failed to start before any review work began"
		startupGuidance = "provider failed to start before this reviewer began work — rerunning is safe for this reviewer; an authorized user can start a fresh manual review in the MAR workspace, though a fresh review can repeat completed work and consume usage"
		nativeGuidance  = "the provider's tool stopped with an error — ask the operator to check the logs for this run"
	)
	exit1 := 1
	failed := func(phase, message string) error {
		return &reviewer.Error{Provider: reviewer.Antigravity, Phase: phase, Classification: reviewer.NativeFailed, Message: message, ExitCode: &exit1}
	}
	for _, tc := range []struct {
		name   string
		runErr error
		want   string
	}{
		{"proven startup failure", failed("startup", startupMessage), startupGuidance},
		{"proven startup failure without time to retry", failed("startup", startupMessage+"; not enough review time was left to try again"), startupGuidance},
		{"startup failure saved with earlier deadline wording", failed("startup", startupMessage+"; insufficient original deadline remained to retry"), startupGuidance},
		{"native failure outside the startup phase", failed("print", "the provider's tool stopped with an error"), nativeGuidance},
		{"unrecognized text in the startup phase", failed("startup", "invalid model selection"), nativeGuidance},
		{"startup failure joined with an auth-source error", reviewer.CombineRunAuthCheck(failed("startup", startupMessage),
			&reviewer.Error{Provider: reviewer.Antigravity, Phase: "auth-source", Classification: reviewer.LaunchFailed, Message: "shared subscription credentials are missing or empty"}), nativeGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.input.Providers[1].Provider = reviewer.Antigravity
			raw, _ := json.Marshal(h.input)
			h.execution.description.Input = aws.String(string(raw))
			h.execution.description.Status = types.ExecutionStatusSucceeded
			h.prepared()
			run := h.preparedManifest().Manifest
			run.SelectedReviewers = []string{h.input.Providers[0].Provider, reviewer.Antigravity}
			h.putPrepare(run)
			h.provider(0, "success")
			h.normalization(0, nil)
			h.provider(1, string(reviewer.Classify(tc.runErr)))
			p := h.input.Providers[1]
			path := manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
			m, err := h.reviewResult(path)
			if err != nil {
				t.Fatal(err)
			}
			// The harness seed is replaced by the stage's actual completion write.
			delete(h.objects, path)
			committed := stage.CommitProvider(context.Background(), stage.ProviderCommit{Store: h.store, Bucket: h.input.Bucket,
				Manifest: m, Started: time.Now().Add(-time.Minute), RunErr: tc.runErr})
			if !stage.ManifestCommitted(committed) {
				t.Fatalf("completion not committed: %v", committed.Err)
			}
			h.objects[path] = h.store.Objects["runs/"+runID+"/"+path]
			result, err := manifests.DecodeReviewResult(h.objects[path])
			if err != nil {
				t.Fatal(err)
			}
			m = result.Manifest
			h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return false, nil }
			h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) { return false, nil }
			check := h.report(t)
			if check.Conclusion != "failure" || len(check.Actions) != 0 || !strings.Contains(check.Output.Summary, ":** "+tc.want+"\n") ||
				!strings.Contains(check.Output.Summary, "Diagnostic: "+findings.LiteralMarkdown(m.Failure)) {
				t.Fatalf("Check=%+v want guidance=%q", check, tc.want)
			}
		})
	}
	for _, other := range [][2]string{{reviewer.Antigravity, ""}, {reviewer.Codex, "codex startup: native_failed: " + startupMessage}, {reviewer.Codex, "antigravity startup: native_failed: " + startupMessage}} {
		if got := reviewer.ProviderOutcomeText(other[0], string(reviewer.NativeFailed), other[1]); got != nativeGuidance {
			t.Fatalf("%v inferred startup: %q", other, got)
		}
	}
}

type streamingEvidence struct {
	*evidenceStore
	body io.ReadCloser
	err  error
}

func (s streamingEvidence) OpenObject(context.Context, string, string, int64) (io.ReadCloser, error) {
	return s.body, s.err
}

type interruptedResultBody struct {
	bytes  []byte
	err    error
	closed bool
	// Simulate a buffered read-ahead failure delivered with useful bytes.
	endWithError bool
}

func (b *interruptedResultBody) Read(p []byte) (int, error) {
	if len(b.bytes) == 0 {
		return 0, b.err
	}
	n := copy(p, b.bytes)
	b.bytes = b.bytes[n:]
	if b.endWithError && len(b.bytes) == 0 {
		return n, b.err
	}
	return n, nil
}

func (b *interruptedResultBody) Close() error {
	b.closed = true
	return nil
}

func TestReportClassifiesStreamingCommitErrors(t *testing.T) {
	reset := errors.New("test connection reset")
	for _, tc := range []struct {
		name    string
		readErr error
		class   reviewer.Classification
	}{
		{"interrupted stream", reset, reviewer.ArtifactTransfer},
		{"truncated object", io.EOF, reviewer.InvalidOutput},
		{"download limit", artifacts.ErrSizeLimit, reviewer.InvalidOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := io.WriteString(writer, `{"schema_version":"prepare-result.v1","run_manifest":"`); err != nil {
				t.Fatal(err)
			}
			if err := writer.Flush(); err != nil {
				t.Fatal(err)
			}
			body := &interruptedResultBody{bytes: bytes.Clone(compressed.Bytes()), err: tc.readErr}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			h.r.Evidence = streamingEvidence{evidenceStore: h.store, body: body}
			_, err := h.r.ReportResult(t.Context(), Event{ExecutionARN: executionARN})
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Classification != tc.class || classified.Phase != "prepare_manifest" ||
				!body.closed || len(h.checks) != 0 || tc.readErr != io.EOF && !errors.Is(err, tc.readErr) {
				t.Fatalf("closed=%t checks=%d err=%v (class %s)", body.closed, len(h.checks), err, reviewer.Classify(err))
			}
		})
	}
}

func TestReportUsesDecodedManifestAfterReadAheadError(t *testing.T) {
	for _, readErr := range []error{errors.New("read-ahead connection reset"), artifacts.ErrSizeLimit} {
		t.Run(readErr.Error(), func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			manifest := h.preparedManifest().Raw
			delete(h.objects, artifacts.PrepareResultPath)
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			record := struct {
				Schema   string `json:"schema_version"`
				Manifest []byte `json:"run_manifest"`
			}{"prepare-result.v1", manifest}
			if err := errors.Join(json.NewEncoder(writer).Encode(record), writer.Close()); err != nil {
				t.Fatal(err)
			}
			body := &interruptedResultBody{bytes: compressed.Bytes(), err: readErr, endWithError: true}
			h.r.Evidence = streamingEvidence{evidenceStore: h.store, body: body}
			if check := h.report(t); check.Head != strings.Repeat("a", 40) || !body.closed || len(body.bytes) != 0 {
				t.Fatalf("head=%s closed=%t unread=%d", check.Head, body.closed, len(body.bytes))
			}
		})
	}
}

func TestReportTreatsUnprobedStreamingNotFoundAsAbsent(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.r.Evidence = streamingEvidence{evidenceStore: h.store, err: &smithy.GenericAPIError{Code: "NoSuchKey"}}
	if _, err := h.r.ReportResult(t.Context(), Event{ExecutionARN: executionARN}); err != nil || len(h.checks) != 0 {
		t.Fatalf("absent commit: checks=%v err=%v", h.checks, err)
	}
}

func TestReportRefreshesMissingCommitAfterPrepareSucceeded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		appears bool
	}{
		{"commit appears during history read", true},
		{"commit remains absent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			manifest := h.objects[artifacts.PrepareResultPath]
			delete(h.objects, artifacts.PrepareResultPath)
			delete(h.objects, cloudstage.AdmissionPath)

			h.execution.history = []types.HistoryEvent{
				entered(1, "Prepare"), ended(2, 1, types.HistoryEventTypeTaskSucceeded),
			}
			reads := 0
			read := h.r.Read
			h.r.Read = func(ctx context.Context, key string) ([]byte, error) {
				if key == "runs/"+runID+"/"+artifacts.PrepareResultPath {
					reads++
				}
				return read(ctx, key)
			}
			h.execution.beforeHistory = func() {
				if reads != 1 {
					t.Fatalf("read commit %d times before history", reads)
				}
				if tc.appears {
					h.objects[artifacts.PrepareResultPath] = manifest
				}
			}

			result, err := h.r.ReportResult(t.Context(), Event{ExecutionARN: executionARN})
			if reads != 2 {
				t.Fatalf("read commit %d times, want exactly two", reads)
			}
			if !tc.appears {
				if !errors.Is(err, stage.ErrPreparationMissing) || len(h.checks) != 0 {
					t.Fatalf("missing commit: checks=%+v err=%v", h.checks, err)
				}
				return
			}
			if err != nil || result.Status != "in_progress" || len(h.checks) != 1 ||
				h.checks[0].Head != strings.Repeat("a", 40) {
				t.Fatalf("refreshed commit: result=%+v checks=%+v err=%v", result, h.checks, err)
			}
		})
	}
}

func TestPreparationFailureBeforeAndAfterHeadResolution(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		t.Run(fmt.Sprint(resolved), func(t *testing.T) {
			h := newHarness(t)
			h.execution.description.Status = types.ExecutionStatusFailed
			if resolved {
				h.admit(runID, strings.Repeat("a", 40), "", nil)
			}
			c := h.report(t)
			wantHead := strings.Repeat("b", 40)
			if resolved {
				wantHead = strings.Repeat("a", 40)
			}
			if c.Head != wantHead || c.Conclusion != "failure" || h.eyes != 0 {
				t.Fatalf("check=%+v eyes=%d", c, h.eyes)
			}
			if !resolved && !strings.Contains(c.Output.Summary, "that commit was not reviewed") {
				t.Fatal("missing unresolved-head explanation")
			}
		})
	}
}

func TestRejectedResumeCanaryTargetOpensNoCheck(t *testing.T) {
	h := newHarness(t)
	h.input.Repository = "other/repo"
	h.input.PullNumber = 99
	raw, err := json.Marshal(h.input)
	if err != nil {
		t.Fatal(err)
	}
	h.execution.description.Input = aws.String(string(raw))
	h.execution.description.Status = types.ExecutionStatusFailed
	h.execution.description.Error = aws.String("resume_canary_target_rejected")
	logs := logctxtest.Capture(t, "reviewstatus")
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil {
		t.Fatal(err)
	}
	if result.RunID != "" || result.Status != "ignored" || result.Conclusion != "" {
		t.Fatalf("result=%+v", result)
	}
	if h.requests != 0 || len(h.checks) != 0 {
		t.Fatalf("requests=%d checks=%d", h.requests, len(h.checks))
	}
	rejected := logctxtest.OnlyRecord(t, logs.Bytes(), "review_report_canary_target_rejected")
	if rejected["level"] != "INFO" || rejected["execution_arn"] != executionARN {
		t.Fatalf("rejection record = %v", rejected)
	}
	if strings.Contains(logs.String(), `"msg":"review_report_completed"`) {
		t.Fatal(logs.String())
	}
	if strings.Contains(logs.String(), "review_join_unretained") {
		t.Fatal("join log without a join observation")
	}
}

// A rejected canary target never retains its join, so the gate decision it
// carried is logged at Info with the execution, as the event's one line.
func TestRejectedResumeCanaryTargetLogsItsJoinDecision(t *testing.T) {
	h := newHarness(t)
	h.execution.description.Status = types.ExecutionStatusFailed
	h.execution.description.Error = aws.String("resume_canary_target_rejected")
	logs := logctxtest.Capture(t, "reviewstatus")
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "blocked"}})
	if err != nil || result.Status != "ignored" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	join := logctxtest.OnlyRecord(t, logs.Bytes(), "review_join_unretained")
	if join["level"] != "INFO" || join["execution_arn"] != executionARN || join["decision"] != "blocked" || join["reason"] != "canary_target_rejected" {
		t.Fatalf("join record = %v", join)
	}
	if strings.Contains(logs.String(), "review_report_canary_target_rejected") {
		t.Fatalf("rejection logged twice: %s", logs)
	}
}

func TestNoCheckForUnresolvedRunningOrDuplicateHead(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprint(duplicate), func(t *testing.T) {
			h := newHarness(t)
			if duplicate {
				h.prepared()
				h.admit(runID, strings.Repeat("a", 40), "duplicate_head", nil)
			}
			if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
				t.Fatal(err)
			}
			if h.requests != 0 {
				t.Fatalf("unexpected GitHub requests: %d", h.requests)
			}
		})
	}
}

func TestPreparationProgressRequiresEnteredTaskAfterSuccessfulAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history []types.HistoryEvent
		visible bool
	}{
		{"retained head only", nil, false},
		{"admission still running", []types.HistoryEvent{entered(1, "Admission")}, false},
		{"admitted but preparation not entered", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}, false},
		{"preparation without admission", []types.HistoryEvent{entered(1, "Prepare")}, false},
		{"failed admission", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskFailed), entered(3, "Prepare")}, false},
		{"earlier release's capacity fallback running", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded), entered(3, "Prepare"), ended(4, 3, types.HistoryEventTypeTaskFailed), entered(5, "ReviewMachinePrepareCapacityFallback")}, true},
		{"preparation running", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded), entered(3, "Prepare")}, true},
		{"preparation retry waiting", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded), entered(3, "Prepare"), ended(4, 3, types.HistoryEventTypeTaskFailed), entered(5, "ReviewMachinePrepareRetryWait1")}, true},
		{"preparation retry running", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded), entered(3, "Prepare"), ended(4, 3, types.HistoryEventTypeTaskFailed), entered(5, "ReviewMachinePrepareRetry2")}, true},
		{"preparation retry scheduled", []types.HistoryEvent{entered(1, "Admission"), ended(2, 1, types.HistoryEventTypeTaskSucceeded), entered(3, "Prepare"), ended(4, 3, types.HistoryEventTypeTaskScheduled), ended(5, 4, types.HistoryEventTypeTaskStartFailed), ended(6, 5, types.HistoryEventTypeTaskScheduled)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.admit(runID, strings.Repeat("a", 40), "", nil)
			h.execution.history = tc.history
			if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
				t.Fatal(err)
			}
			if !tc.visible {
				if h.requests != 0 {
					t.Fatalf("unadmitted start made %d GitHub requests", h.requests)
				}
				return
			}
			if len(h.checks) != 1 || h.checks[0].Head != strings.Repeat("a", 40) || h.checks[0].Status != "in_progress" || !strings.Contains(h.checks[0].Output.Summary, "**Prepare:** running") {
				t.Fatalf("preparation progress = %+v", h.checks)
			}
		})
	}
}

func TestRunningConsolidationAndPublicationAreVisibleBeforeCompletion(t *testing.T) {
	for _, tc := range []struct {
		stage string
		label string
	}{
		{"Normalize", "Consolidate"},
		{"Finalize", "Publish"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.execution.history = []types.HistoryEvent{entered(1, tc.stage)}
			c := h.report(t)
			if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**"+tc.label+":** running") {
				t.Fatalf("running stage was not visible: %s", c.Output.Summary)
			}
		})
	}
}

func TestRetriedPublicationShowsCurrentAttemptAndThenTerminalOutcome(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{
		entered(1, "Finalize"),
		ended(2, 1, types.HistoryEventTypeTaskScheduled),
		ended(3, 2, types.HistoryEventTypeTaskFailed),
		ended(4, 3, types.HistoryEventTypeTaskScheduled),
		ended(5, 4, types.HistoryEventTypeTaskStarted),
	}
	c := h.report(t)
	if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**Publish:** running") {
		t.Fatalf("retry reported the previous attempt's failure: %s", c.Output.Summary)
	}
	h.execution.history = append(h.execution.history, ended(6, 5, types.HistoryEventTypeTaskFailed))
	h.execution.description.Status = types.ExecutionStatusFailed
	c = h.report(t)
	if c.Status != "completed" || c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**Publish:** failed") {
		t.Fatalf("final failure was hidden: %+v", c)
	}
}

func TestReactionFailureFailsReportingAfterSuccessfulCheck(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.eyesStatus = http.StatusForbidden
	err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err=%v", err)
	}
	if len(h.checks) != 1 || h.eyes != 0 {
		t.Fatalf("checks=%d eyes=%d", len(h.checks), h.eyes)
	}
}

func TestUnreadableArtifactsFailReportingInsteadOfPretendingPending(t *testing.T) {
	h := newHarness(t)
	h.r.Read = func(context.Context, string) ([]byte, error) { return nil, errors.New("S3 access denied") }
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err == nil || h.requests != 0 {
		t.Fatalf("err=%v requests=%d", err, h.requests)
	}
}

func TestInvalidCompletionRecordIsAnExplicitStageFailure(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.objects[manifests.ReviewResultPath("claude", "claude", h.input.Providers[1].ProviderAttemptID)] = []byte(`{"unexpected":"private text must not appear in the Check"}`)
	logs := logctxtest.Capture(t, "reviewstatus")
	// The workflow's own failure report runs before the execution ends: it
	// shows the record but does not log it.
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN, Failed: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "review_evidence_unavailable") {
		t.Fatalf("running execution logged invalid evidence: %s", logs)
	}
	logs.Reset()
	h.execution.description.Status = types.ExecutionStatusFailed
	c := h.report(t)
	if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**claude:** the saved result is damaged") || strings.Contains(c.Output.Summary, "private text") {
		t.Fatalf("check=%+v", c)
	}
	// Codex's normalization, which the failed execution never recorded, is not
	// lost evidence: only the invalid record is logged.
	if record := logctxtest.OnlyRecord(t, logs.Bytes(), "review_evidence_unavailable"); record["level"] != "ERROR" || record["evidence"] != "review" ||
		record["classification"] != "invalid_manifest" || record["reviewer_id"] != h.input.Providers[1].ReviewerKey() {
		t.Fatalf("evidence record = %v", record)
	}
}

// Steps that a stopped execution cut short are not lost evidence; the
// interruption has its own record.
func TestStoppedExecutionLogsNoEvidenceLoss(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview1"), entered(2, "ClaudeReview1")}
	h.execution.description.Status = types.ExecutionStatusAborted
	logs := logctxtest.Capture(t, "reviewstatus")
	c := h.report(t)
	if c.Conclusion != "cancelled" || !strings.Contains(c.Output.Summary, "The workflow was stopped.") || !strings.Contains(c.Output.Summary, "stopped without saving a result") {
		t.Fatalf("check=%+v", c)
	}
	if strings.Contains(logs.String(), "review_evidence_unavailable") {
		t.Fatalf("interrupted steps logged as lost evidence: %s", logs)
	}
}

func TestInterleavedProviderLaunchFailureDoesNotHideSibling(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview1"), entered(2, "ClaudeReview1"), ended(3, 1, types.HistoryEventTypeTaskSucceeded), ended(4, 2, types.HistoryEventTypeTaskStartFailed)}
	c := h.report(t)
	if !strings.Contains(c.Output.Summary, "**codex:** finished successfully") || !strings.Contains(c.Output.Summary, "**claude:** failed") {
		t.Fatalf("check = %+v", c)
	}
}

func TestNumericLaunchAttemptStageNamesPopulateProviderState(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "ReviewMachineCodexReview1"), ended(2, 1, types.HistoryEventTypeTaskStartFailed)}
	c := h.report(t)
	if !strings.Contains(c.Output.Summary, "**codex:** failed") {
		t.Fatalf("numeric review attempt states were ignored: %+v", c)
	}
}

func TestFixtureLaunchAttemptStageNamesPopulateProviderState(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "CodexLaunchFixtureReview1"), ended(2, 1, types.HistoryEventTypeTaskStartFailed)}
	c := h.report(t)
	if !strings.Contains(c.Output.Summary, "**codex:** failed") {
		t.Fatalf("fixture launch attempt states were ignored: %+v", c)
	}
}

func TestWholeExecutionTimeoutPreservesCompletedSiblingAndMissingTail(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview1"), entered(2, "ClaudeReview1")}
	progress := h.report(t)
	if progress.Status != "in_progress" {
		t.Fatalf("progress=%+v", progress)
	}
	h.provider(0, "success")
	h.normalization(0, nil)
	h.execution.description.Status = types.ExecutionStatusTimedOut
	// A whole-execution timeout need not produce TaskTimedOut or a branch
	// completion. Standard execution status is the terminal authority.
	terminal := h.report(t)
	if terminal.Status != "completed" || terminal.Conclusion != "timed_out" || len(h.checks) != 1 {
		t.Fatalf("terminal=%+v checks=%d", terminal, len(h.checks))
	}
	for _, text := range []string{"**codex:** finished successfully", "**claude:** stopped without saving a result", "**Consolidate:** did not run", "**Publish:** did not run", "workflow timed out"} {
		if !strings.Contains(terminal.Output.Summary, text) {
			t.Fatalf("missing %q:\n%s", text, terminal.Output.Summary)
		}
	}
}

func TestRedriveDeadlineFailureRemainsTimedOutAndPublicationStillWins(t *testing.T) {
	for _, failure := range []struct{ code, conclusion string }{
		{cloudstage.ExecutionDeadlineFailure, "timed_out"},
		{"StageBudget.invalid_request", "failure"},
		{"ReportFailed.unknown", "failure"},
	} {
		for _, status := range []types.ExecutionStatus{types.ExecutionStatusFailed, types.ExecutionStatusSucceeded} {
			for _, published := range []bool{false, true} {
				h := newHarness(t)
				h.prepared()
				h.execution.description.Status = status
				h.execution.description.StartDate = aws.Time(time.Now().Add(-2 * time.Hour))
				h.execution.description.RedriveDate = aws.Time(time.Now())
				// A queued report failure enters SFN history through its callback.
				// The Catch preserves input; the canonical reporter reloads this
				// history and publication evidence rather than reading a receipt.
				h.execution.history = []types.HistoryEvent{entered(1, "ReviewMachineReportPrepared"), {
					Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskFailed,
					TaskFailedEventDetails: &types.TaskFailedEventDetails{ResourceType: aws.String("sqs"), Error: aws.String(failure.code)},
				}}
				h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return published, nil }
				check := h.report(t) // asynchronous terminal reporting remains allowed
				want := failure.conclusion
				if published {
					want = "success"
				}
				if check.Conclusion != want || check.Status != "completed" {
					t.Fatalf("code=%s status=%s published=%t check=%+v", failure.code, status, published, check)
				}
			}
		}
	}
}

func TestRedriveECSFailureUsesOriginalHourAndPublicationWins(t *testing.T) {
	started := time.Now().Add(-2 * time.Hour)
	for mode := range 8 {
		afterHour, published, stateTimeout := mode&1 != 0, mode&2 != 0, mode&4 != 0
		h := newHarness(t)
		h.prepared()
		h.execution.description.Status = types.ExecutionStatusFailed
		h.execution.description.StartDate = aws.Time(started)
		h.execution.description.RedriveDate = aws.Time(time.Now())
		failedAt := started.Add(time.Hour - time.Second)
		if afterHour {
			failedAt = started.Add(time.Hour + time.Second)
		}
		h.execution.history = []types.HistoryEvent{
			entered(1, "ReviewMachinePrepare"),
			{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskFailed,
				Timestamp: aws.Time(failedAt), TaskFailedEventDetails: &types.TaskFailedEventDetails{ResourceType: aws.String("ecs"), Error: aws.String("States.TaskFailed")}},
		}
		if stateTimeout {
			h.execution.history[1] = types.HistoryEvent{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskTimedOut,
				Timestamp: aws.Time(failedAt), TaskTimedOutEventDetails: &types.TaskTimedOutEventDetails{ResourceType: aws.String("ecs"), Error: aws.String("States.Timeout")}}
		}
		h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return published, nil }
		check := h.report(t)
		want := "failure"
		if afterHour {
			want = "timed_out"
		}
		if published {
			want = "success"
		}
		if check.Conclusion != want {
			t.Fatalf("after_hour=%t published=%t conclusion=%s want=%s", afterHour, published, check.Conclusion, want)
		}
	}
}

func TestLateNonECSFailuresDoNotExhaustOriginalHour(t *testing.T) {
	for _, tc := range []struct{ service, code string }{
		{"lambda", "ReportFailed.github"},
		{"lambda", "AdmissionFailed.invalid_request"},
		{"lambda", "States.TaskFailed"},
		{"ecs", "ResourceInitializationError"},
		{"ecs", "ECS.AmazonECSException"},
		{"", "States.TaskFailed"},
	} {
		t.Run(tc.service+"/"+tc.code, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.execution.description.Status = types.ExecutionStatusFailed
			h.execution.description.StartDate = aws.Time(time.Now().Add(-2 * time.Hour))
			h.execution.description.RedriveDate = aws.Time(time.Now())
			h.execution.history = []types.HistoryEvent{
				entered(1, "ReviewMachineReportPrepared"),
				{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskFailed, Timestamp: aws.Time(time.Now()),
					TaskFailedEventDetails: &types.TaskFailedEventDetails{ResourceType: aws.String(tc.service), Error: aws.String(tc.code)}},
			}
			if check := h.report(t); check.Conclusion != "failure" {
				t.Fatalf("unrelated late error became %s", check.Conclusion)
			}
		})
	}
}

func TestDelayedStatusRefreshUsesCurrentCanonicalTerminalState(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	oldDelivery := Event{ExecutionARN: executionARN}
	if err := h.r.Report(context.Background(), oldDelivery); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 1 || h.checks[0].Status != "in_progress" {
		t.Fatalf("initial Check=%+v", h.checks)
	}
	// The same old delivery can arrive from a DLQ after a newer report. Its
	// payload cannot restore the old state: the reporter reloads canonical data.
	h.execution.description.Status = types.ExecutionStatusFailed
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskFailed)}
	for range 2 {
		h.checks = nil
		if err := h.r.Report(context.Background(), oldDelivery); err != nil {
			t.Fatal(err)
		}
		if len(h.checks) != 1 || h.checks[0].Status != "completed" || h.checks[0].Conclusion != "failure" {
			t.Fatalf("delayed delivery rolled back Check: %+v", h.checks)
		}
	}
}

func TestReportCompletionCarriesObservedExecution(t *testing.T) {
	for _, tc := range []struct {
		name, wantStatus string
		executionStatus  types.ExecutionStatus
		failed           bool
	}{
		{"running", "in_progress", types.ExecutionStatusRunning, false},
		{"terminal", "completed", types.ExecutionStatusFailed, false},
		{"notification before terminal", "completed", types.ExecutionStatusRunning, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.execution.description.Status = tc.executionStatus
			logs := logbudgettest.Capture(t, "reviewstatus")
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
			var result Result
			raw, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.ReportResult), Event{ExecutionARN: executionARN, Failed: tc.failed})
			if err == nil {
				err = json.Unmarshal(raw, &result)
			}
			if err != nil || result.Status != tc.wantStatus {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			line := logctxtest.OnlyRecord(t, logs.Bytes(), "github_check_receipt")
			for field, want := range map[string]any{"level": "INFO", "run_id": runID, "status": result.Status,
				"execution_arn": executionARN, "lambda_request_id": logbudget.RequestID} {
				if line[field] != want {
					t.Fatalf("%s=%v want %v: %v", field, line[field], want, line)
				}
			}
			for _, record := range logctxtest.Lines(t, logs.Bytes()) {
				switch record["msg"] {
				case "stage_timing", "review_report_outcome", "review_report_completed":
					t.Fatalf("removed default record: %v", record)
				}
			}
			if len(h.checks) != 1 {
				t.Fatalf("report did not update a Check: %d", len(h.checks))
			}
			logbudgettest.Check(t, logbudget.Report, logs.Bytes())
		})
	}
	t.Run("rejected before execution observation", func(t *testing.T) {
		h := newHarness(t)
		logs := logbudgettest.Capture(t, "reviewstatus")
		if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: "outside-configured-workflow", Failed: true}); reviewer.Classify(err) != reviewer.InvalidRequest {
			t.Fatalf("error=%v", err)
		}
		if strings.Contains(logs.String(), `"msg":"review_report_completed"`) {
			t.Fatal(logs.String())
		}
	})
}

func TestSupersededReportCompletionCarriesBothExecutions(t *testing.T) {
	h := newHarness(t)
	latest := executionARN + "-recovery"
	h.r.Recovery = func(context.Context, string) (reviewprogress.Recovery, error) {
		return reviewprogress.Recovery{Execution: latest, Generation: 2}, nil
	}
	logs := logctxtest.Capture(t, "reviewstatus")
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Failed: true})
	if err != nil || result.Status != "superseded" || result.RunID != runID || h.requests != 0 || len(h.checks) != 0 {
		t.Fatalf("stale report: result=%+v requests=%d checks=%+v err=%v", result, h.requests, h.checks, err)
	}
	line := logctxtest.OnlyRecord(t, logs.Bytes(), "github_check_receipt")
	if line["level"] != "INFO" || line["outcome"] != "skipped" || line["reason"] != "execution_superseded" ||
		line["execution_arn"] != executionARN || line["latest_execution_arn"] != latest {
		t.Fatalf("superseded receipt=%v", line)
	}
}

func TestStatusArtifactReadFactsAreLogged(t *testing.T) {
	const key = "runs/" + runID + "/" + cloudstage.AdmissionPath
	dependencyErr := errors.New("PRIVATE_RESPONSE")
	for _, tc := range []struct {
		name    string
		body    []byte
		readErr error
	}{
		{"stored read", []byte(`{"schema_version":"admission.v2","repository_id":1,"input_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","admission":{"run_id":"testrun000000001","head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","base":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","rejection":"duplicate_head"}}`), nil},
		{"empty object is present", []byte{}, nil},
		{"missing object", nil, nil},
		{"failed read", nil, dependencyErr},
		{"injected reader returns bytes and error", []byte("partial"), dependencyErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			read := h.r.Read
			h.r.Read = func(ctx context.Context, name string) ([]byte, error) {
				if name == key {
					return tc.body, tc.readErr
				}
				return read(ctx, name)
			}
			logs := logctxtest.Capture(t, "report")
			if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN}); (err != nil) != (tc.readErr != nil || tc.body != nil && len(tc.body) == 0) {
				t.Fatalf("unexpected report error: %v", err)
			}
			var events []telemetry.Event
			addEvent := func(raw []byte) {
				var event telemetry.Event
				if err := json.Unmarshal(raw, &event); err != nil {
					t.Fatal(err)
				}
				if event.Name == "read_status_artifact" && event.Resource == key && event.Phase == "completed" {
					events = append(events, event)
				}
			}
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] != "stage_timing" {
					continue
				}
				raw, err := json.Marshal(line["event"])
				if err != nil {
					t.Fatal(err)
				}
				addEvent(raw)
			}
			var wantSHA string
			wantOutcome := "success"
			if tc.readErr != nil {
				wantOutcome = "failed"
			} else if tc.body != nil {
				_, wantSHA = artifacts.HashBytes(tc.body)
			}
			if len(events) != 1 || events[0].RunID != runID || events[0].Outcome != wantOutcome || events[0].ResponseSHA256 != wantSHA {
				t.Fatalf("read facts=%+v", events)
			}
			if tc.readErr != nil && tc.body != nil {
				line := logctxtest.OnlyRecord(t, logs.Bytes(), "review_report_artifact")
				if line["level"] != "WARN" || line["key"] != key || line["present"] != true || line["read_failed"] != true {
					t.Fatalf("lost exceptional read details: %v", line)
				}
			} else if strings.Contains(logs.String(), `"msg":"review_report_artifact"`) {
				t.Fatalf("read duplicated in logs: %s", logs.String())
			}
			if strings.Contains(logs.String(), "PRIVATE_RESPONSE") {
				t.Fatal("dependency response leaked")
			}
		})
	}
}

func TestInvalidConsolidationRecordIsAnExplicitStageFailure(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.objects[manifests.ConsolidateResultPath(normID)] = []byte(`{"unexpected":"private text must not appear in the Check"}`)
	h.execution.description.Status = types.ExecutionStatusFailed
	logs := logctxtest.Capture(t, "reviewstatus")
	c := h.report(t)
	if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "- **Consolidate:** the saved result is damaged") || strings.Contains(c.Output.Summary, "private text") {
		t.Fatalf("check=%+v", c)
	}
	if record := logctxtest.OnlyRecord(t, logs.Bytes(), "review_evidence_unavailable"); record["level"] != "ERROR" || record["evidence"] != "normalization" || record["classification"] != "invalid_manifest" {
		t.Fatalf("evidence record = %v", record)
	}
}

func TestCheckIsReportedWithoutAnEvidenceStore(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.r.Evidence = nil
	c := h.report(t)
	if c.Status != "in_progress" || strings.Contains(c.Output.Summary, "Diagnostics incomplete") {
		t.Fatalf("check=%+v", c)
	}
}

func (h *harness) consolidationResult() manifests.ConsolidateResult {
	h.t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(h.objects[manifests.ConsolidateResultPath(normID)]))
	if err != nil {
		h.t.Fatal(err)
	}
	defer reader.Close()
	var result manifests.ConsolidateResult
	if err := json.NewDecoder(reader).Decode(&result); err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (r Reporter) Report(ctx context.Context, event Event) error {
	_, err := r.ReportResult(ctx, event)
	return err
}
