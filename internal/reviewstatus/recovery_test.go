package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type generationExecutions struct {
	executionStub
	latest   string
	old, new string
	seen     []string
}

func (e *generationExecutions) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	a := aws.ToString(in.ExecutionArn)
	e.seen = append(e.seen, a)
	if a == e.latest {
		return &sfn.DescribeExecutionOutput{Input: &e.new, Status: types.ExecutionStatusRunning}, nil
	}
	return &sfn.DescribeExecutionOutput{Input: &e.old, Status: types.ExecutionStatusFailed}, nil
}
func TestLateFailureDoesNotTouchLatestRecovery(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	latest := executionARN + "-recovery"
	next := h.input
	next.Recovery = &cloudstage.RecoveryReference{Generation: 2}
	next.ConsolidationAttemptID = "newnormal0000001"
	raw, _ := json.Marshal(next)
	api := &generationExecutions{latest: latest, old: aws.ToString(h.execution.description.Input), new: string(raw)}
	h.r.SFN = api
	h.r.Recovery = func(context.Context, string) (reviewprogress.Recovery, error) {
		return reviewprogress.Recovery{Execution: latest, Generation: 2}, nil
	}
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN, Failed: true}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 0 || h.requests != 0 {
		t.Fatalf("stale report touched GitHub: checks=%+v requests=%d", h.checks, h.requests)
	}
	if len(api.seen) != 1 || api.seen[0] != executionARN {
		t.Fatalf("described %v", api.seen)
	}
}
func TestResumeActionAndManagementLinkProjection(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "usage_limit")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.r.ManagementURL = "https://mar.example"
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) { return true, nil }
	check := h.report(t)
	if len(check.Actions) != 1 || check.Actions[0].Identifier != ResumeAction || check.Actions[0].Label != "Resume review" {
		t.Fatalf("check=%+v", check)
	}
	for _, want := range []string{
		"https://mar.example/connections/codex",
		"Restore provider capacity, then choose **Resume review**",
		"Only the MAR owner or a management administrator may start this paid action",
	} {
		if !strings.Contains(check.Output.Summary, want) {
			t.Fatalf("summary lacks %q: %s", want, check.Output.Summary)
		}
	}
	if strings.Contains(check.Output.Summary, "Re-run") {
		t.Fatalf("summary suggests generic Re-run recovery: %s", check.Output.Summary)
	}
}
func TestExpiredSnapshotReportOmitsResume(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "usage_limit")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		return false, stage.ErrSnapshotUnavailable
	}
	check := h.report(t)
	const notice = "The saved code snapshot is no longer available. Start a new review to review the current pull request."
	if check.Conclusion != "action_required" || len(check.Actions) != 0 || strings.Count(check.Output.Summary, notice) != 1 {
		t.Fatalf("Check did not explain snapshot expiry: %+v", check)
	}
}

func TestPrepareReplayExpiryRemainsVisibleOnTerminalRefresh(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.description.Status = types.ExecutionStatusFailed
	h.execution.history = append(h.execution.history, types.HistoryEvent{
		Type:                   types.HistoryEventTypeTaskFailed,
		TaskFailedEventDetails: &types.TaskFailedEventDetails{Error: aws.String("SnapshotUnavailable")},
	})
	check := h.report(t)
	const notice = "The saved code snapshot is no longer available. Start a new review to review the current pull request."
	if len(check.Actions) != 0 || strings.Count(check.Output.Summary, notice) != 1 {
		t.Fatalf("terminal Check lost Prepare replay failure: %+v", check)
	}
}

type snapshotReportingStore struct {
	*evidenceStore
	probeErr error
}

func (s snapshotReportingStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if strings.HasPrefix(key, "snapshots/") && s.probeErr != nil {
		return false, s.probeErr
	}
	_, exists := s.get(key)
	return exists, nil
}

func TestECSPrepareFallbackReportsProvenSnapshotExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		missing  bool
		probeErr error
	}{
		{name: "absent", missing: true},
		{name: "present"},
		{name: "denied", missing: true, probeErr: errors.New("AccessDenied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			var manifest prepare.Manifest
			if err := json.Unmarshal(h.objects["run-manifest.json"], &manifest); err != nil {
				t.Fatal(err)
			}
			delete(h.objects, "run-manifest.json")
			dir := t.TempDir()
			var snapshotKey string
			for i := range manifest.Artifacts {
				artifact := &manifest.Artifacts[i]
				body := []byte("fixture")
				artifact.SizeBytes, artifact.SHA256 = artifacts.HashBytes(body)
				if err := os.WriteFile(filepath.Join(dir, artifact.Path), body, 0o600); err != nil {
					t.Fatal(err)
				}
				if artifact.Path == "checkout.tar.gz" {
					var err error
					snapshotKey, err = artifacts.SnapshotKey(runID, artifact.SHA256)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			n, digest := artifacts.HashBytes(raw)
			if err := stage.UploadRun(t.Context(), h.store, h.input.Bucket, prepare.Result{Manifest: manifest, ManifestBytes: raw, ManifestSize: n, ManifestSHA256: digest}, dir); err != nil {
				t.Fatal(err)
			}
			commit, _ := h.store.get(artifacts.RunPrefix(runID) + "/" + artifacts.PrepareResultPath)
			h.objects[artifacts.PrepareResultPath] = commit
			if tc.missing {
				delete(h.store.objects, snapshotKey)
			}
			h.r.Evidence = snapshotReportingStore{h.store, tc.probeErr}
			h.execution.description.Status = types.ExecutionStatusFailed
			h.execution.history = []types.HistoryEvent{
				entered(1, "PrepareCapacityFallback"),
				{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskFailed, TaskFailedEventDetails: &types.TaskFailedEventDetails{
					ResourceType: aws.String("ecs"), Error: aws.String("States.TaskFailed"),
				}},
			}
			check := h.report(t)
			const notice = "The saved code snapshot is no longer available. Start a new review to review the current pull request."
			if got := strings.Contains(check.Output.Summary, notice); got != (tc.missing && tc.probeErr == nil) || len(check.Actions) != 0 {
				t.Fatalf("unexpected Check after ECS Prepare failure: %+v", check)
			}
		})
	}
}

func TestPublicationReadbackOverridesFailedHistory(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "usage_limit")
	h.execution.description.Status = types.ExecutionStatusFailed
	h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return true, nil }
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		t.Fatal("published run offered paid recovery")
		return false, nil
	}
	c := h.report(t)
	if c.Conclusion != "success" || len(c.Actions) != 0 || c.Output.Title != "Review published" {
		t.Fatalf("check=%+v", c)
	}
}
func TestPublishedMarkerRequiresSubmittedExactIdentity(t *testing.T) {
	marker := publish.MarkerLine(runID)
	head := strings.Repeat("a", 40)
	appReview := func(id int64) string {
		return fmt.Sprintf(`{"id":%d,"body":%q,"state":"COMMENTED","submitted_at":"2026-09-26T12:00:00Z","commit_id":%q,"user":{"login":"mar[bot]"}}`, id, marker, head)
	}
	otherAuthor := fmt.Sprintf(`{"id":43,"body":%q,"state":"COMMENTED","submitted_at":"2026-09-26T12:00:00Z","commit_id":%q,"user":{"login":"someone"}}`, marker, head)
	for _, scenario := range []string{"pending", "substring", "other-author", "other-commit", "submitted", "app-and-other-author", "two-publishing-markers"} {
		t.Run(scenario, func(t *testing.T) {
			body, state, submitted, login, commit := marker, "COMMENTED", "2026-09-26T12:00:00Z", "mar[bot]", head
			listing := ""
			switch scenario {
			case "pending":
				state = "PENDING"
				submitted = ""
			case "substring":
				body = "copied " + marker + " suffix"
			case "other-author":
				login = "someone"
			case "other-commit":
				commit = strings.Repeat("b", 40)
			case "app-and-other-author":
				// The App's match is listed first so a second exact marker is
				// visible after found is already true.
				listing = "[" + appReview(42) + "," + otherAuthor + "]"
			case "two-publishing-markers":
				listing = "[" + appReview(42) + "," + appReview(43) + "]"
			}
			if listing == "" {
				listing = fmt.Sprintf(`[{"id":42,"body":%q,"state":%q,"submitted_at":%q,"commit_id":%q,"user":{"login":%q}}]`, body, state, submitted, commit, login)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, listing)
			}))
			defer server.Close()
			found, err := (GitHub{URL: server.URL}).Published(context.Background(), "acme/widget", 7, marker, head, "mar[bot]")
			if scenario == "other-author" {
				if err != nil || found {
					t.Fatalf("other author blocked reporting: found=%v err=%v", found, err)
				}
				return
			}
			if scenario == "app-and-other-author" {
				if err != nil || !found {
					t.Fatalf("app marker beside another author: found=%v err=%v", found, err)
				}
				return
			}
			if scenario == "other-commit" || scenario == "two-publishing-markers" {
				if err == nil {
					t.Fatal("accepted ambiguous marker")
				}
				return
			}
			if err != nil || found != (scenario == "submitted") {
				t.Fatalf("found=%v err=%v", found, err)
			}
		})
	}
}

func TestResumeEligibilityFailureUpdatesCheckAndRemainsRetryable(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "usage_limit")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	calls := 0
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		calls++
		if calls == 1 {
			return false, reviewprogress.ErrStorage
		}
		return true, nil
	}
	err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
	if !errors.Is(err, reviewprogress.ErrStorage) || len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "Resume unavailable") {
		t.Fatalf("error=%v checks=%+v", err, h.checks)
	}
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 1 || len(h.checks[0].Actions) != 1 {
		t.Fatal("retry did not restore action on original Check")
	}
}
func TestOrdinarySuccessDoesNotRequestRecoveryEligibility(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.provider(1, "success")
	h.normalization(0, nil)
	h.normalization(1, nil)
	h.normalized("success")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		t.Fatal("ordinary success tried to register recovery")
		return false, nil
	}
	c := h.report(t)
	if strings.Contains(c.Output.Summary, "Resume unavailable") {
		t.Fatal("success gained recovery failure text")
	}
}

func TestRecoveryUsesDistinctCheckAndPreservesFailureHistory(t *testing.T) {
	logs := captureLogs(t)
	const previousARN = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-j2EExb6HMc0p:github-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h := newHarness(t)
	h.prepared()
	h.provider(0, "usage_limit")
	h.provider(1, "usage_limit")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) { return true, nil }
	first := h.report(t)
	if first.RunID != runID || first.Conclusion != "action_required" {
		t.Fatalf("original Check=%+v", first)
	}
	oldSummary := first.Output.Summary
	next := h.input
	next.Recovery = &cloudstage.RecoveryReference{Generation: 1}
	next.ConsolidationAttemptID = "newnormal0000001"
	raw, _ := json.Marshal(next)
	h.execution.description.Input = aws.String(string(raw))
	h.execution.description.Status = types.ExecutionStatusRunning
	recorded := 0
	knownID := int64(0)
	h.r.Recovery = func(context.Context, string) (reviewprogress.Recovery, error) {
		return reviewprogress.Recovery{Execution: executionARN, OriginalExecution: previousARN, Generation: 1, LatestCheckID: knownID}, nil
	}
	h.r.RecordRecoveryCheck = func(_ context.Context, run string, generation, id int64) error {
		recorded++
		knownID = id
		if run != runID || generation != 1 || id != 2 || len(h.checks) != 2 {
			t.Fatalf("record before creation: %s %d %d", run, generation, id)
		}
		return nil
	}
	for i := 0; i < 2; i++ {
		if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.checks) != 2 || recorded != 2 {
		t.Fatalf("checks=%d recorded=%d", len(h.checks), recorded)
	}
	found := false
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "github_check_receipt" && line["outcome"] == "superseded" {
			found = true
			if line["execution_arn"] != executionARN || line["previous_execution_arn"] != previousARN || line["replacement_check_id"] != float64(2) {
				t.Fatalf("supersession receipt lost execution lineage: %v", line)
			}
		}
	}
	if !found {
		t.Fatalf("missing supersession receipt: %s", logs)
	}
	old, current := h.checks[0], h.checks[1]
	if old.Status != "completed" || old.Conclusion != "action_required" || len(old.Actions) != 0 || !strings.Contains(old.Output.Summary, "/runs/2") || !strings.Contains(old.Output.Summary, oldSummary) {
		t.Fatalf("lost old failure: %+v", old)
	}
	if current.Status != "in_progress" || current.Conclusion != "" || current.RunID != CheckExternalID(runID, 1) || current.Name != first.Name || current.Head != first.Head || !strings.Contains(current.Output.Summary, "PR head has changed") {
		t.Fatalf("recovery Check=%+v", current)
	}
	h.execution.description.Status = types.ExecutionStatusSucceeded
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if h.checks[1].Conclusion != "action_required" || len(h.checks[1].Actions) != 1 || len(h.checks[0].Actions) != 0 {
		t.Fatalf("wrong resume target: %+v", h.checks)
	}
	h.r.Published = func(context.Context, cloudstage.PrepareRequest) (bool, error) { return true, nil }
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 2 || h.checks[1].Conclusion != "success" || len(h.checks[1].Actions) != 0 || h.checks[0].Conclusion != "action_required" {
		t.Fatalf("final checks=%+v", h.checks)
	}
}

func TestCheckAttemptIdentityRejectsMalformedGenerations(t *testing.T) {
	for _, id := range []string{runID, CheckExternalID(runID, 1), CheckExternalID(runID, 123)} {
		root, generation, err := ParseCheckExternalID(id)
		if err != nil || root != runID || CheckExternalID(root, generation) != id {
			t.Fatalf("identity %q: %s %d %v", id, root, generation, err)
		}
	}
	for _, id := range []string{runID + "/recovery/0", runID + "/recovery/-1", runID + "/recovery/+1", runID + "/recovery/01", runID + "/recovery/1/2", runID + "/recovery/999999999999999999999", "bad/recovery/1"} {
		if _, _, err := ParseCheckExternalID(id); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
}

// A described native failure reaches the Check as its diagnostic, but a clearer
// cause is not a usage limit: no recovery eligibility is requested or offered.
func TestDescribedNativeFailureShowsCauseWithoutResume(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.provider(0, "native_failed")
	const cause = "antigravity native_result: native_failed: upstream model service unavailable (UNAVAILABLE, code 503); request deadline expired\n\n# Success\n- retry"
	key := manifests.ProviderAttemptPath(h.input.Providers[0].Provider, h.input.Providers[0].ProviderAttemptID)
	var m manifests.ProviderAttempt
	if err := json.Unmarshal(h.objects[key], &m); err != nil {
		t.Fatal(err)
	}
	m.Failure = cause
	h.put(key, m)
	h.provider(1, "success")
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		t.Fatal("native failure requested recovery eligibility")
		return false, nil
	}
	check := h.report(t)
	if check.Conclusion != "failure" || len(check.Actions) != 0 || !strings.Contains(check.Output.Summary, "  Diagnostic: "+findings.LiteralMarkdown(cause)+"\n") || strings.Contains(check.Output.Summary, "\n# Success") || strings.Contains(check.Output.Summary, "\n- retry") {
		t.Fatalf("check=%+v", check)
	}
}
