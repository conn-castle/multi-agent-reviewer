package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

const runID = "testrun000000001"
const normID = "testnorm00000001"
const executionARN = "arn:aws:states:us-east-1:123456789012:execution:review:test"

type evidenceStore struct {
	artifacts.Store
	objects map[string][]byte
	fail    bool
}

func (s *evidenceStore) PutImmutable(_ context.Context, _, key string, r io.Reader, _ int64, _, _ string) error {
	if s.fail {
		return errors.New("backend secret payload")
	}
	b, err := io.ReadAll(r)
	s.objects[key] = b
	return err
}
func TestReporterRetainsOnlySafeControlAndCheckTiming(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	s := &evidenceStore{objects: map[string][]byte{}}
	h.r.Evidence = s
	h.execution.history = []types.HistoryEvent{{Id: 1, Type: types.HistoryEventTypeExecutionStarted, ExecutionStartedEventDetails: &types.ExecutionStartedEventDetails{Input: aws.String("secret input")}}}
	h.report(t)
	var all strings.Builder
	for _, b := range s.objects {
		all.Write(b)
	}
	if strings.Contains(all.String(), "secret input") || !strings.Contains(all.String(), "workflow-timing.v1") || !strings.Contains(all.String(), "github_check_update") {
		t.Fatal("unsafe or absent retained telemetry")
	}
	s.fail = true
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe or missing retention error: %v", err)
	}
}

type executionStub struct {
	description sfn.DescribeExecutionOutput
	history     []types.HistoryEvent
}

func (s *executionStub) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &s.description, nil
}
func (s *executionStub) GetExecutionHistory(_ context.Context, in *sfn.GetExecutionHistoryInput, _ ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	if aws.ToBool(in.IncludeExecutionData) {
		return nil, errors.New("reporter requested raw execution payloads")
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
	r          Reporter
	execution  *executionStub
	objects    map[string][]byte
	checks     []Check
	eyes       int
	eyesStatus int
	requests   int
	input      cloudstage.PrepareRequest
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{objects: map[string][]byte{}}
	h.input = cloudstage.PrepareRequest{RunID: runID, Repository: "acme/widget", PullNumber: 7, Bucket: "test-artifacts", NormalizationAttemptID: normID, Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}, {Provider: "claude", ProviderAttemptID: "claudeattempt001"}}}
	raw, _ := json.Marshal(h.input)
	h.execution = &executionStub{description: sfn.DescribeExecutionOutput{Input: aws.String(string(raw)), Status: types.ExecutionStatusRunning}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/check-runs"):
			items := []any{}
			for i, c := range h.checks {
				items = append(items, map[string]any{"id": i + 1, "external_id": c.RunID, "head_sha": c.Head, "app": map[string]int{"id": 17}})
			}
			json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/check-runs"):
			var c Check
			if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
				t.Error(err)
			}
			h.checks = append(h.checks, c)
			w.WriteHeader(201)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/check-runs/1"):
			if err := json.NewDecoder(r.Body).Decode(&h.checks[0]); err != nil {
				t.Error(err)
			}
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
			json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": strings.Repeat("b", 40)}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.Error(w, "bad request", 400)
		}
	}))
	t.Cleanup(server.Close)
	h.r = Reporter{SFN: h.execution, ExecutionPrefix: "arn:aws:states:us-east-1:123456789012:execution:", Bucket: h.input.Bucket,
		Read: func(_ context.Context, key string) ([]byte, error) {
			return h.objects[strings.TrimPrefix(key, "runs/"+runID+"/")], nil
		},
		GitHub: func(context.Context, string) (GitHub, error) {
			return GitHub{URL: server.URL, Token: "test-token", AppID: 17}, nil
		},
	}
	return h
}

func (h *harness) put(path string, value any) { h.objects[path], _ = json.Marshal(value) }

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
		ranges   map[string]prepare.ReviewRange
		wantNote bool
	}{
		{
			name: "full",
			ranges: map[string]prepare.ReviewRange{
				"codex":  {Scope: "full", BaseCommit: base, Reason: "no successful provider coverage"},
				"claude": {Scope: "full", BaseCommit: base, Reason: "no successful provider coverage"},
			},
		},
		{
			name: "mixed",
			ranges: map[string]prepare.ReviewRange{
				"codex":  {Scope: "incremental", BaseCommit: strings.Repeat("d", 40), Reason: "changes since successful provider review"},
				"claude": {Scope: "full", BaseCommit: base, Reason: "no successful provider coverage"},
			},
			wantNote: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			var run prepare.Manifest
			if err := json.Unmarshal(h.objects["run-manifest.json"], &run); err != nil {
				t.Fatal(err)
			}
			run.Admission = &reviewprogress.Admission{RunID: run.RunID, Ordinal: 1, Head: run.HeadCommit, Base: run.BaseCommit}
			if tc.wantNote {
				run.Admission.Coverage = map[string]reviewprogress.Coverage{
					"codex": {Ordinal: 1, Head: strings.Repeat("d", 40), Base: run.BaseCommit, Fingerprint: reviewprogress.Fingerprint(nil, "codex")},
				}
			}
			run.ReviewRanges = tc.ranges
			h.put("run-manifest.json", run)
			check := h.report(t)
			if strings.Contains(check.Output.Summary, "earlier findings are not reassessed") != tc.wantNote {
				t.Fatalf("summary=%s", check.Output.Summary)
			}
		})
	}
}
func (h *harness) prepared() {
	arts := []prepare.Artifact{}
	for _, p := range []string{"checkout.tar.gz", "diff.patch", "context/README.md"} {
		arts = append(arts, prepare.Artifact{Path: p, SizeBytes: 1, SHA256: strings.Repeat("a", 64)})
	}
	h.put("run-manifest.json", prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: runID, Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 7, BaseCommit: strings.Repeat("c", 40), HeadCommit: strings.Repeat("a", 40), MergeBaseCommit: strings.Repeat("c", 40), SelectedProviders: []string{"codex", "claude"}, PreparedAt: "2026-09-07T00:00:00Z", Artifacts: arts})
	h.put("preparation.json", map[string]bool{"duplicate_head": false})
}
func (h *harness) provider(index int, class string) {
	p := h.input.Providers[index]
	m := manifests.ProviderAttempt{SchemaVersion: manifests.ProviderAttemptSchema, RunID: runID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1}, Model: "test", Reasoning: "low", Outcome: "failed", Classification: class, StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:01:00Z", ElapsedMS: 60000}
	if class == "success" {
		m.Outcome = "success"
		m.NativeOutput = &manifests.RetainedObject{Path: "native-output", SizeBytes: 1, SHA256: strings.Repeat("a", 64)}
	}
	h.put(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), m)
}
func (h *harness) normalized(class string) {
	sha := strings.Repeat("a", 64)
	retained := func(path string) *manifests.RetainedObject {
		return &manifests.RetainedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	linked := func(path string) manifests.LinkedObject {
		return manifests.LinkedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	m := manifests.NormalizationAttempt{SchemaVersion: manifests.NormalizationAttemptSchema, RunID: runID, NormalizationAttemptID: normID, Model: "test", Reasoning: "low", Outcome: "failed", Classification: class, StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:01:00Z", ElapsedMS: 60000}
	if class == "success" {
		m.Outcome = "success"
		m.NormalizedOutput = retained("normalized-output")
		m.ModelInput = retained("model-input")
		m.DraftOutput = retained("draft-output")
		m.CallLog = retained("call-log")
		m.RawModelOutputSHA256 = sha
		m.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: sha, Version: normalize.InstructionVersion}
		m.OutputSchema = &manifests.VersionedObject{Path: "output-schema", SizeBytes: 1, SHA256: sha, Version: normalize.SchemaVersion}
		m.Input = &manifests.NormalizationInput{RunManifest: linked("run-manifest.json"), Diff: linked("diff.patch"), ModelInput: linked("model-input"), Providers: []manifests.NormalizationProviderInput{{Provider: "codex", ProviderAttemptID: h.input.Providers[0].ProviderAttemptID, AttemptManifest: linked(manifests.ProviderAttemptPath("codex", h.input.Providers[0].ProviderAttemptID))}}}
	}
	h.put(manifests.NormalizationAttemptPath(normID), m)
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

func TestIncompleteEvidenceNoteFollowsProviderStatus(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.provider(1, "success")
	p := h.input.Providers[0]
	path := manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)
	var m manifests.ProviderAttempt
	if err := json.Unmarshal(h.objects[path], &m); err != nil {
		t.Fatal(err)
	}
	m.ExecutionEvidence = &reviewer.EvidenceReference{
		Path:     strings.TrimSuffix(path, "manifest.json") + "evidence/native/index.json",
		Complete: false,
		Gap:      "capture incomplete",
	}
	h.put(path, m)
	h.normalized("success")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	c := h.report(t)
	status := "**" + p.Provider + ":**"
	note := "**" + p.Provider + " diagnostics:**"
	i, j := strings.Index(c.Output.Summary, status), strings.Index(c.Output.Summary, note)
	if i < 0 || j < 0 || j < i {
		t.Fatalf("diagnostics note must follow provider status:\n%s", c.Output.Summary)
	}
}

func TestProgressThenPartialCompletionUpdatesOnePinnedCheck(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview"), entered(2, "ClaudeReview")}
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
	if c.Conclusion != "action_required" || c.Head != strings.Repeat("a", 40) || !strings.Contains(c.Output.Summary, "subscription usage limit reached") || !strings.Contains(c.Output.Summary, "**Publication and history:** finished successfully") {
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
	}{
		{"success", "success", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "success", "Review completed"},
		{"login", "authentication_required", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "action_required", "login required"},
		{"native timeout", "timed_out", "success", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "failure", "timed out"},
		{"normalization failure", "success", "invalid_output", types.ExecutionStatusSucceeded, types.HistoryEventTypeTaskSucceeded, "failure", "no review published"},
		{"publication failure", "success", "success", types.ExecutionStatusFailed, types.HistoryEventTypeTaskFailed, "failure", "**Publication and history:** failed"},
		{"workflow timeout", "success", "success", types.ExecutionStatusTimedOut, types.HistoryEventTypeTaskTimedOut, "timed_out", "workflow timed out"},
		{"workflow stopped", "success", "success", types.ExecutionStatusAborted, types.HistoryEventTypeTaskFailed, "cancelled", "workflow was stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.provider(0, "success")
			h.provider(1, tc.provider)
			h.normalized(tc.norm)
			h.execution.description.Status = tc.status
			h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, tc.final)}
			c := h.report(t)
			if c.Conclusion != tc.want || !strings.Contains(c.Output.Summary+c.Output.Title, tc.detail) {
				t.Fatalf("check = %+v", c)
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
				h.put("head.json", map[string]string{"head_commit": strings.Repeat("a", 40)})
			}
			c := h.report(t)
			wantHead := strings.Repeat("b", 40)
			if resolved {
				wantHead = strings.Repeat("a", 40)
			}
			if c.Head != wantHead || c.Conclusion != "failure" || h.eyes != 0 {
				t.Fatalf("check=%+v eyes=%d", c, h.eyes)
			}
			if !resolved && !strings.Contains(c.Output.Summary, "does not indicate that this commit was reviewed") {
				t.Fatal("missing unresolved-head explanation")
			}
		})
	}
}

func TestNoCheckForUnresolvedRunningOrDuplicateHead(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprint(duplicate), func(t *testing.T) {
			h := newHarness(t)
			if duplicate {
				h.prepared()
				h.put("preparation.json", map[string]bool{"duplicate_head": true})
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
	h.objects[manifests.ProviderAttemptPath("claude", h.input.Providers[1].ProviderAttemptID)] = []byte(`{"unexpected":"private text must not appear in the Check"}`)
	h.execution.description.Status = types.ExecutionStatusFailed
	c := h.report(t)
	if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**claude:** invalid completion record") || strings.Contains(c.Output.Summary, "private text") {
		t.Fatalf("check=%+v", c)
	}
}

func TestInterleavedProviderLaunchFailureDoesNotHideSibling(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.execution.history = []types.HistoryEvent{entered(1, "CodexReview"), entered(2, "ClaudeReview"), ended(3, 1, types.HistoryEventTypeTaskSucceeded), ended(4, 2, types.HistoryEventTypeTaskStartFailed)}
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
