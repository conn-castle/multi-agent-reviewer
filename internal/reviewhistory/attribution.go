// Package reviewhistory attributes ordered Step Functions events to reviewers
// and tasks within the history supplied by the caller.
package reviewhistory

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

// Reviewers indexes events inside Map iterations by event ID. Siblings may
// interleave, so only the previous-event chain carries a reviewer forward.
func Reviewers(events []types.HistoryEvent, selected []cloudstage.ProviderWork) map[int64]*cloudstage.ProviderWork {
	if len(selected) == 0 {
		return nil
	}
	reviewers := make(map[int64]*cloudstage.ProviderWork, len(events))
	for i := range events {
		event := &events[i]
		switch event.Type {
		case types.HistoryEventTypeMapIterationStarted:
			if d := event.MapIterationStartedEventDetails; d != nil && d.Index >= 0 && int(d.Index) < len(selected) {
				reviewers[event.Id] = &selected[d.Index]
			}
		case types.HistoryEventTypeMapIterationSucceeded, types.HistoryEventTypeMapIterationFailed, types.HistoryEventTypeMapIterationAborted,
			types.HistoryEventTypeMapStateExited, types.HistoryEventTypeMapStateSucceeded, types.HistoryEventTypeMapStateFailed, types.HistoryEventTypeMapStateAborted:
			continue
		default:
			if p := reviewers[event.PreviousEventId]; p != nil && event.PreviousEventId < event.Id {
				reviewers[event.Id] = p
			}
		}
	}
	return reviewers
}

// TaskStates returns the latest status for each key chosen at task or wait
// entry. An empty key ignores that state, including any retries of its task.
func TaskStates(events []types.HistoryEvent, key func(entryID int64, state string) string) map[string]string {
	states := map[string]string{}
	tasks := make(map[int64]string, len(events))
	for i := range events {
		event := &events[i]
		var task string
		if event.PreviousEventId > 0 && event.PreviousEventId < event.Id {
			task = tasks[event.PreviousEventId]
		}
		isTask := event.Type == types.HistoryEventTypeTaskStateEntered
		if d := event.StateEnteredEventDetails; d != nil && (isTask || event.Type == types.HistoryEventTypeWaitStateEntered) {
			name := key(event.Id, aws.ToString(d.Name))
			if name != "" {
				states[name] = "running"
			}
			// Waits can show progress but do not own task outcomes.
			if isTask {
				task = name
			}
		}
		if task == "" {
			continue
		}
		tasks[event.Id] = task
		switch event.Type {
		case types.HistoryEventTypeTaskScheduled:
			// An ASL retry schedules another attempt without re-entering the state.
			states[task] = "running"
		case types.HistoryEventTypeTaskSucceeded:
			states[task] = "success"
		case types.HistoryEventTypeTaskFailed, types.HistoryEventTypeTaskStartFailed, types.HistoryEventTypeTaskSubmitFailed:
			states[task] = "failed"
		case types.HistoryEventTypeTaskTimedOut:
			states[task] = "timed_out"
		}
	}
	return states
}
