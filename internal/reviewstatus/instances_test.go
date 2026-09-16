package reviewstatus

import (
	"encoding/json"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"strings"
	"testing"
)

func TestStatusAcceptsStoredWorkflowSchedule(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.input.StoredInput = &manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: 200, SHA256: strings.Repeat("a", 64)}
	raw, _ := json.Marshal(h.input)
	h.execution.description.Input = aws.String(string(raw))
	check := h.report(t)
	if check.Status != "in_progress" || len(h.checks) != 1 {
		t.Fatal("stored execution did not produce visible status", check)
	}
}

func TestInterleavedSameProviderTasksKeepIndependentStatus(t *testing.T) {
	work := []cloudstage.ProviderWork{{Provider: "claude", ReviewerID: "opus-medium"}, {Provider: "claude", ReviewerID: "opus-low"}}
	history := []types.HistoryEvent{
		{Id: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 0}},
		{Id: 2, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 1}},
		{Id: 3, PreviousEventId: 1, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("LiveClaudeReview1")}},
		{Id: 4, PreviousEventId: 2, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("LiveClaudeReview1")}},
		{Id: 5, PreviousEventId: 4, Type: types.HistoryEventTypeTaskSucceeded},
		{Id: 6, PreviousEventId: 3, Type: types.HistoryEventTypeTaskTimedOut},
	}
	got := taskStates(history, work)
	if len(got) != 2 || got["opus-medium"] != "timed_out" || got["opus-low"] != "success" {
		t.Fatalf("mixed instance states: %+v", got)
	}
}
