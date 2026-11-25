package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// A capped nonempty head gets one visible skipped Check: it names the cap and
// the shared checkpoint admission saw, starts no work, offers no recovery, and
// is reused by repeated reports and by another trigger for the same head.
func TestLimitReportsOneSkippedCheckOnResolvedHead(t *testing.T) {
	h := newHarness(t)
	h.execution.description.Status = types.ExecutionStatusSucceeded
	head, checkpoint := strings.Repeat("c", 40), strings.Repeat("d", 40)
	h.objects["preparation.json"] = []byte(`{"duplicate_head":false,"review_limit_reached":true,"checkpoint":{"ordinal":3,"head":"` + checkpoint + `","base":"` + strings.Repeat("e", 40) + `"}}`)
	h.put("head.json", map[string]string{"head_commit": head})
	h.r.OfferResume = func(context.Context, cloudstage.PrepareRequest, string) (bool, error) {
		t.Fatal("capped head requested recovery eligibility")
		return false, nil
	}
	anyRun := regexp.MustCompile(`^runs/[a-z0-9]+/`)
	h.r.Read = func(_ context.Context, key string) ([]byte, error) {
		return h.objects[anyRun.ReplaceAllString(key, "")], nil
	}
	logs := captureLogs(t)
	for _, run := range []string{runID, runID, "otherdelivery001"} {
		logs.Reset()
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
	if c.Head != head || c.RunID != runID || c.Status != "completed" || c.Conclusion != "skipped" || len(c.Actions) != 0 || c.Output.Title != "Not reviewed — automatic review limit reached" {
		t.Fatalf("check=%+v", c)
	}
	// Statements are scoped to this trigger's admission-time snapshot, which a
	// later manual review of the same commit cannot make false.
	for _, want := range []string{"Not reviewed by this automatic trigger", "no reviewer ran", "Shared review checkpoint at that time: `" + checkpoint + "`", "This trigger reviewed no changes after it", "a reviewer that failed or was added since then does not separately review", "does not certify review coverage"} {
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
	h.objects["preparation.json"] = []byte(`{"duplicate_head":false,"review_limit_reached":true,"checkpoint":null}`)
	h.put("head.json", map[string]string{"head_commit": head})
	if err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
		t.Fatal(err)
	}
	if len(h.checks) != 2 || h.checks[1].DetailsURL != "https://github.com/acme/widget/pull/7" || h.checks[1].RunID != runID || h.checks[0].RunID != "otherprrun000001" {
		t.Fatalf("checks=%+v", h.checks)
	}
}

func TestLimitWithoutCheckpointSaysNoneExists(t *testing.T) {
	h := newHarness(t)
	h.objects["preparation.json"] = []byte(`{"duplicate_head":false,"review_limit_reached":true,"checkpoint":null}`)
	h.put("head.json", map[string]string{"head_commit": strings.Repeat("c", 40)})
	logs := captureLogs(t)
	check := h.report(t)
	if check.Conclusion != "skipped" || !strings.Contains(check.Output.Summary, "there was no shared review checkpoint") {
		t.Fatalf("check=%+v", check)
	}
	checkLimitCompletion(t, logs, runID)
}

func checkLimitCompletion(t *testing.T, logs *bytes.Buffer, run string) {
	t.Helper()
	oneRecord(t, logs, "github_check_receipt")
}

// Missing or corrupt cap evidence fails the report instead of guessing a head
// or claiming a checkpoint.
func TestLimitRequiresValidEvidence(t *testing.T) {
	head := `{"head_commit":"` + strings.Repeat("c", 40) + `"}`
	for name, objects := range map[string]map[string]string{
		"missing head":        {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":null}`},
		"invalid head":        {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":null}`, "head.json": `{"head_commit":"HEAD"}`},
		"unrecorded snapshot": {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true}`, "head.json": head},
		"invalid checkpoint":  {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":{"head":"main"}}`, "head.json": head},
		"checkpoint no base":  {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":{"ordinal":2,"head":"` + strings.Repeat("d", 40) + `"}}`, "head.json": head},
		"checkpoint ordinal":  {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":{"ordinal":0,"head":"` + strings.Repeat("d", 40) + `","base":"` + strings.Repeat("e", 40) + `"}}`, "head.json": head},
		"checkpoint extra":    {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":{"ordinal":2,"head":"` + strings.Repeat("d", 40) + `","base":"` + strings.Repeat("e", 40) + `","reviewers":["codex"]}}`, "head.json": head},
		"checkpoint scalar":   {"preparation.json": `{"duplicate_head":false,"review_limit_reached":true,"checkpoint":"` + strings.Repeat("d", 40) + `"}`, "head.json": head},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.execution.description.Status = types.ExecutionStatusSucceeded
			for key, value := range objects {
				h.objects[key] = []byte(value)
			}
			if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN}); err == nil || len(h.checks) != 0 {
				t.Fatalf("err=%v checks=%+v", err, h.checks)
			}
		})
	}
}

func TestNoChangesIsSilentOnNewHead(t *testing.T) {
	h := newHarness(t)
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": false, "no_changes": true})
	h.put("head.json", map[string]string{"head_commit": strings.Repeat("c", 40)})
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil || result.Status != "skipped" || result.Conclusion != "" || len(h.checks) != 0 || h.eyes != 0 {
		t.Fatalf("result=%+v err=%v checks=%+v eyes=%d", result, err, h.checks, h.eyes)
	}
}

func TestAdmissionOnlyProducesSameCapCheckAsLegacyPolicy(t *testing.T) {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	checkpoint := &reviewprogress.Checkpoint{Ordinal: 3, Head: strings.Repeat("c", 40), Base: base}
	legacy := newHarness(t)
	legacy.put("head.json", map[string]string{"head_commit": head})
	legacy.put("preparation.json", map[string]any{"review_limit_reached": true, "checkpoint": checkpoint})
	want := legacy.report(t)
	for _, schema := range []string{cloudstage.AdmissionSchema, "admission.v1"} {
		t.Run(schema, func(t *testing.T) {
			h := newHarness(t)
			h.put("admission.json", cloudstage.AdmissionHandoff{
				Schema: schema, RepositoryID: 1, InputSHA256: strings.Repeat("1", 64),
				Admission: reviewprogress.Admission{RunID: runID, Rejection: "review_limit_reached",
					Head: head, Base: base, Checkpoint: checkpoint},
			})
			if got := h.report(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("cap Check changed: got %+v, want %+v", got, want)
			}
		})
	}
}
