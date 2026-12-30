package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// A capped nonempty head gets one visible skipped Check: it names the cap and
// the shared checkpoint admission saw, starts no work, offers no recovery, and
// is reused by repeated reports and by another trigger for the same head.
func TestLimitReportsOneSkippedCheckOnResolvedHead(t *testing.T) {
	h := newHarness(t)
	h.execution.description.Status = types.ExecutionStatusSucceeded
	head, checkpoint := strings.Repeat("c", 40), strings.Repeat("d", 40)
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		t.Fatal("capped head requested recovery eligibility")
		return false, nil
	}
	anyRun := regexp.MustCompile(`^runs/[a-z0-9]+/`)
	h.r.Read = func(_ context.Context, key string) ([]byte, error) {
		return h.objects[anyRun.ReplaceAllString(key, "")], nil
	}
	logs := logctxtest.Capture(t, "reviewstatus")
	for _, run := range []string{runID, runID, "otherdelivery001"} {
		logs.Reset()
		h.admit(run, head, "review_limit_reached", &reviewprogress.Checkpoint{Ordinal: 3, Head: checkpoint, Base: strings.Repeat("d", 40)})
		input := h.input
		input.RunID = run
		raw, _ := json.Marshal(input)
		h.execution.description.Input = aws.String(string(raw))
		result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
		if err != nil || result.Status != "completed" || result.Conclusion != "skipped" {
			t.Fatalf("run %s: result=%+v err=%v", run, result, err)
		}
		checkLimitCompletion(t, logs, run)
	}
	if len(h.checks) != 1 || h.eyes != 0 {
		t.Fatalf("checks=%+v eyes=%d", h.checks, h.eyes)
	}
	c := h.checks[0]
	if c.Head != head || c.RunID != runID || c.Status != "completed" || c.Conclusion != "skipped" || len(c.Actions) != 1 || c.Actions[0] != (Action{Label: "Run review", Description: "Start a manual review of this PR", Identifier: "run_review"}) || c.Output.Title != "Not reviewed — automatic review limit reached" {
		t.Fatalf("check=%+v", c)
	}
	// Statements are scoped to this trigger's admission-time snapshot, which a
	// later manual review of the same commit cannot make false.
	for _, want := range []string{"Not reviewed by this automatic trigger", "no reviewer ran", "Shared review checkpoint at that time: `" + checkpoint + "`", "This trigger reviewed no changes after it", "choose **Run review** on this Check, re-request this Check through GitHub's Checks API", "a reviewer that failed or was added since then does not separately review", "does not certify review coverage"} {
		if !strings.Contains(c.Output.Summary, want) {
			t.Fatalf("summary lacks %q: %s", want, c.Output.Summary)
		}
	}
}

// Only this PR's cap Check is reused: a skipped Check for another pull
// request containing the same commit does not suppress this PR's cap report.
func TestLimitCheckIsAttributedToItsPullRequest(t *testing.T) {
	h := newHarness(t)
	head := strings.Repeat("c", 40)
	h.checks = append(h.checks, Check{Name: CheckName, RunID: "otherprrun000001", Head: head, Status: "completed", Conclusion: "skipped",
		DetailsURL: "https://github.com/acme/widget/pull/8", Output: Output{Title: "Not reviewed — automatic review limit reached"}})
	h.admit(runID, head, "review_limit_reached", nil)
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 2 || h.checks[1].DetailsURL != "https://github.com/acme/widget/pull/7" || h.checks[1].RunID != runID || h.checks[0].RunID != "otherprrun000001" {
		t.Fatalf("checks=%+v", h.checks)
	}
}

func TestLimitWithoutCheckpointSaysNoneExists(t *testing.T) {
	h := newHarness(t)
	h.admit(runID, strings.Repeat("c", 40), "review_limit_reached", nil)
	logs := logctxtest.Capture(t, "reviewstatus")
	check := h.report(t)
	if check.Conclusion != "skipped" || !strings.Contains(check.Output.Summary, "there was no shared review checkpoint") {
		t.Fatalf("check=%+v", check)
	}
	checkLimitCompletion(t, logs, runID)
}

func checkLimitCompletion(t *testing.T, logs *bytes.Buffer, run string) {
	t.Helper()
	logctxtest.OnlyRecord(t, logs.Bytes(), "github_check_receipt")
}

// Missing or corrupt cap evidence fails the report instead of guessing a head
// or claiming a checkpoint.
func TestLimitRequiresValidEvidence(t *testing.T) {
	for _, invalid := range []string{`{"schema_version":"admission.v2"}`, `{"schema_version":"admission.v2","admission":{"head":"HEAD"}}`} {
		h := newHarness(t)
		h.execution.description.Status = types.ExecutionStatusSucceeded
		h.objects[cloudstage.AdmissionPath] = []byte(invalid)
		if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN}); err == nil || len(h.checks) != 0 {
			t.Fatalf("err=%v checks=%+v", err, h.checks)
		}
	}
}

func TestNoChangesIsSilentOnNewHead(t *testing.T) {
	h := newHarness(t)
	h.admit(runID, strings.Repeat("c", 40), "no_changes", nil)
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil || result.Status != "skipped" || result.Conclusion != "" || len(h.checks) != 0 || h.eyes != 0 {
		t.Fatalf("result=%+v err=%v checks=%+v eyes=%d", result, err, h.checks, h.eyes)
	}
}
