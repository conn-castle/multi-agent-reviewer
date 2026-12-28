package reviewstatus

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestStatusAcceptsStoredWorkflowSchedule(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.input.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: 200, SHA256: strings.Repeat("a", 64)}
	raw, _ := json.Marshal(h.input)
	h.execution.description.Input = aws.String(string(raw))
	check := h.report(t)
	if check.Status != "in_progress" || len(h.checks) != 1 {
		t.Fatal("stored execution did not produce visible status", check)
	}
}

func TestInterleavedSameProviderTasksKeepIndependentStatus(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	run := h.preparedManifest().Manifest
	run.SelectedReviewers = []string{"first", "second"}
	settings := reviewsettings.Defaults()
	settings.Instances = nil
	for i, id := range run.SelectedReviewers {
		h.input.Providers[i].Provider, h.input.Providers[i].ReviewerID = "claude", id
		settings.Instances = append(settings.Instances, reviewsettings.Instance{ID: id, Label: id, Provider: "claude", Reviewer: reviewsettings.DefaultReviewer("claude")})
	}
	run.Settings = &reviewsettings.Snapshot{RepositoryID: 1, Revision: 1, Settings: settings}
	h.putPrepare(run)
	raw, _ := json.Marshal(h.input)
	h.execution.description.Input = aws.String(string(raw))

	review := func(id, previous int64, state string) types.HistoryEvent {
		e := entered(id, state)
		e.PreviousEventId = previous
		return e
	}
	stop := time.Unix(1800000000, 0)
	events := []types.HistoryEvent{
		{Id: 1, Type: types.HistoryEventTypeExecutionStarted},
		{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 0}},
		{Id: 3, PreviousEventId: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 1}},
		review(4, 2, "ClaudeReview1"), review(5, 3, "ClaudeReview1"),
		ended(6, 5, types.HistoryEventTypeTaskStartFailed),
		ended(7, 4, types.HistoryEventTypeTaskTimedOut),
		ended(8, 6, types.HistoryEventTypeTaskScheduled),
		{Id: 9, PreviousEventId: 8, Type: types.HistoryEventTypeTaskSubmitted, TaskSubmittedEventDetails: &types.TaskSubmittedEventDetails{ResourceType: aws.String("ecs")}},
		ended(10, 9, types.HistoryEventTypeTaskSucceeded),
		ended(11, 10, types.HistoryEventTypeMapIterationSucceeded),
		ended(12, 7, types.HistoryEventTypeMapStateExited),
		review(13, 12, "ClaudeReview2"), // Outside the Map, this must not overwrite either sibling.
		{Id: 14, PreviousEventId: 13, Type: types.HistoryEventTypeExecutionFailed, Timestamp: &stop},
	}
	for _, tc := range []struct {
		through int
		second  string
	}{{7, "failed"}, {8, "running"}, {13, "stopped without saving a result"}} {
		h.execution.history = events[:tc.through]
		summary := h.report(t).Output.Summary
		if !strings.Contains(summary, run.ReviewerDisplay("first")+":** ran out of time") ||
			!strings.Contains(summary, run.ReviewerDisplay("second")+":** "+tc.second) {
			t.Fatalf("Check after event %d: %s", tc.through, summary)
		}
	}

	history := recorder.NewExecutionHistory("", types.ExecutionStatusFailed, stop.UnixMilli())
	if err := history.Add(&sfn.GetExecutionHistoryOutput{Events: events}); err != nil {
		t.Fatal(err)
	}
	h.execution.description.ExecutionArn = aws.String(executionARN)
	record, err := recorder.DeriveExecutionEnd(&h.execution.description, history)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{4: "first", 5: "second", 6: "second", 7: "first", 8: "second", 9: "second", 10: "second", 11: "", 12: "", 13: ""} {
		if got := (*record.History)[id-1].Reviewer; got != want {
			t.Errorf("event %d reviewer = %q, want %q", id, got, want)
		}
	}
	if tasks := *record.Tasks; len(tasks) != 1 || tasks[0].SubmittedEventID != 9 || aws.ToString(tasks[0].State) != "ReviewMachineClaudeReview1" {
		t.Fatalf("rescheduled task = %+v", tasks)
	}
}
