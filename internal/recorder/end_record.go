package recorder

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

const ExecutionEndSchema = "execution-end.v1"
const MaxExecutionEndBytes = 32 << 20
const MaxExecutionHistoryEvents = 25_000

type ExecutionEnd struct {
	SchemaVersion string                   `json:"schema_version"`
	RunID         string                   `json:"run_id"`
	Generation    *int64                   `json:"generation"`
	ExecutionARN  string                   `json:"execution_arn"`
	ExecutionName *string                  `json:"execution_name,omitempty"`
	MachineARN    *string                  `json:"state_machine_arn,omitempty"`
	Status        string                   `json:"status"`
	StartedAt     *time.Time               `json:"started_at,omitempty"`
	StoppedAt     *time.Time               `json:"stopped_at,omitempty"`
	Error         *string                  `json:"error,omitempty"`
	Cause         *string                  `json:"cause,omitempty"`
	RedriveCount  *int32                   `json:"redrive_count,omitempty"`
	Admission     *string                  `json:"admission_outcome,omitempty"`
	History       *[]ExecutionHistoryEvent `json:"history,omitempty"`
	Tasks         *[]ExecutionTask         `json:"tasks,omitempty"`
	ControlStates *[]ExecutionControlState `json:"control_states,omitempty"`
	Description   json.RawMessage          `json:"review_description,omitempty"`
	Unavailable   map[string]string        `json:"unavailable,omitempty"`
}

type ExecutionHistoryEvent struct {
	ID       int64      `json:"id"`
	Previous *int64     `json:"previous"`
	Type     string     `json:"type"`
	Time     *time.Time `json:"time,omitempty"`
	State    string     `json:"state,omitempty"`
	Reviewer string     `json:"reviewer,omitempty"`
	// Error is the screened error name of a failure or timeout event.
	Error string `json:"error,omitempty"`
	// TaskARN and ResultSHA256 bind an ECS callback's TaskSucceeded event to
	// the task and committed result the completion broker verified.
	TaskARN      string                    `json:"task_arn,omitempty"`
	ResultSHA256 string                    `json:"committed_result_sha256,omitempty"`
	Join         *reviewrecord.JoinResults `json:"join_results,omitempty"`
	Unavailable  map[string]string         `json:"unavailable,omitempty"`
}

type ExecutionTask struct {
	SubmittedEventID int64             `json:"submitted_event_id"`
	TaskARN          *string           `json:"task_arn,omitempty"`
	State            *string           `json:"state,omitempty"`
	LaunchOrdinal    *int              `json:"launch_ordinal,omitempty"`
	Unavailable      map[string]string `json:"unavailable,omitempty"`
}

type ExecutionControlState struct {
	State          string            `json:"state"`
	EnteredEventID int64             `json:"entered_event_id"`
	EnteredAt      *time.Time        `json:"entered_at,omitempty"`
	ExitedAt       *time.Time        `json:"exited_at,omitempty"`
	Unavailable    map[string]string `json:"unavailable,omitempty"`
}

// ExecutionEndKey names the record of one terminal attempt. A redriven
// execution ends again under the same generation, so each attempt has its own
// key; redrive is zero for an execution that was never redriven.
func ExecutionEndKey(run string, generation int64, redrive int32) string {
	return "runs/" + run + "/execution-end/" + strconv.FormatInt(generation, 10) + "-" +
		strconv.FormatInt(int64(redrive), 10) + ".json"
}

var (
	executionEndARN     = regexp.MustCompile(`^(arn:[a-z0-9-]+:states:[a-z0-9-]+:[0-9]{12}):execution:([A-Za-z0-9_-]{1,80}):([A-Za-z0-9_-]{1,80})$`)
	executionEndCode    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,95}$`)
	executionState      = regexp.MustCompile(`^[A-Za-z0-9_ .#()-]{1,80}$`)
	executionEndInvalid = errors.New("execution end record invalid")
)

func ExecutionEndStatus(status string) bool {
	switch status {
	case "SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED":
		return true
	}
	return false
}

func SafeExecutionError(value string) bool {
	return executionEndCode.MatchString(value) && logctx.Token(value) != ""
}

// SafeExecutionCause admits the fixed cause authored by the review workflow.
// Other execution causes can contain entire event payloads.
func SafeExecutionCause(code, cause string) bool {
	return code == "provider_reconciliation_failed" &&
		cause == "one or more provider outcomes could not be authoritatively reconciled"
}

func DecodeExecutionEnd(body []byte, run string, generation int64, redrive int32) (ExecutionEnd, error) {
	var record ExecutionEnd
	if len(body) > MaxExecutionEndBytes || artifacts.DecodeRecord(body, &record) != nil {
		return ExecutionEnd{}, executionEndInvalid
	}
	if err := record.validate(run, generation, redrive); err != nil {
		return ExecutionEnd{}, err
	}
	return record, nil
}

func (r ExecutionEnd) validate(run string, generation int64, redrive int32) error {
	arn := executionEndARN.FindStringSubmatch(r.ExecutionARN)
	if r.SchemaVersion != ExecutionEndSchema || !artifacts.ValidID(run) || r.RunID != run ||
		r.Generation == nil || generation < 0 || *r.Generation != generation || len(arn) == 0 || !ExecutionEndStatus(r.Status) {
		return executionEndInvalid
	}
	if r.ExecutionName != nil && *r.ExecutionName != arn[3] ||
		r.MachineARN != nil && *r.MachineARN != arn[1]+":stateMachine:"+arn[2] ||
		redrive < 0 || r.RedriveCount != nil && *r.RedriveCount != redrive ||
		r.StartedAt != nil && r.StoppedAt != nil && r.StoppedAt.Before(*r.StartedAt) ||
		r.Error != nil && !SafeExecutionError(*r.Error) ||
		r.Cause != nil && (r.Error == nil || !SafeExecutionCause(*r.Error, *r.Cause)) {
		return executionEndInvalid
	}
	if r.Admission != nil {
		switch *r.Admission {
		case "duplicate_head", "review_limit_reached", "no_changes":
			if r.Status != "SUCCEEDED" {
				return executionEndInvalid
			}
		case "invalid_admission_result", "resume_canary_target_rejected", "admission_failed":
			if r.Status != "FAILED" {
				return executionEndInvalid
			}
		case "admission_aborted":
			if r.Status != "ABORTED" {
				return executionEndInvalid
			}
		case "admission_timed_out":
			if r.Status != "TIMED_OUT" {
				return executionEndInvalid
			}
		default:
			return executionEndInvalid
		}
	}
	if len(r.Description) != 0 {
		if generation != 0 {
			return executionEndInvalid
		}
		if _, err := reviewrecord.DecodeDescription(r.Description); err != nil {
			return executionEndInvalid
		}
	}
	if !executionFacts(r.Unavailable, map[string]bool{
		"execution_name": r.ExecutionName != nil, "state_machine_arn": r.MachineARN != nil,
		"started_at": validExecutionTime(r.StartedAt), "stopped_at": validExecutionTime(r.StoppedAt),
		"error": r.Error != nil, "cause": r.Cause != nil, "redrive_count": r.RedriveCount != nil,
		"admission_outcome": r.Admission != nil, "history": r.History != nil,
		"tasks": r.Tasks != nil, "control_states": r.ControlStates != nil,
	}) || (r.StartedAt != nil && r.StartedAt.IsZero()) || (r.StoppedAt != nil && r.StoppedAt.IsZero()) {
		return executionEndInvalid
	}
	// A callback's task runs in the execution's partition, account and Region.
	return r.validateHistory(redrive, strings.Replace(arn[1], ":states:", ":ecs:", 1)+":task/")
}

func (r ExecutionEnd) validateHistory(redrive int32, taskPrefix string) error {
	if r.History == nil || len(*r.History) < 2 || len(*r.History) > MaxExecutionHistoryEvents {
		return executionEndInvalid
	}
	history := *r.History
	last := history[len(history)-1]
	if history[0].Type != string(types.HistoryEventTypeExecutionStarted) ||
		last.Type != string(terminalEvent[types.ExecutionStatus(r.Status)]) || !validExecutionTime(last.Time) ||
		r.StoppedAt != nil && last.Time.UnixMilli() != r.StoppedAt.UnixMilli() {
		return executionEndInvalid
	}
	events := map[int64]ExecutionHistoryEvent{}
	chain := make([]controlHistoryEvent, 0, len(history))
	for i, event := range history {
		if event.ID != int64(i+1) || event.Previous == nil || *event.Previous < 0 || *event.Previous >= event.ID ||
			logctx.Token(event.Type) != event.Type || event.Type == "" ||
			event.State != "" && !executionState.MatchString(event.State) ||
			event.Reviewer != "" && logctx.Token(event.Reviewer) != event.Reviewer ||
			event.Time != nil && event.Time.IsZero() ||
			!event.validFacts(taskPrefix) {
			return executionEndInvalid
		}
		events[event.ID] = event
		chain = append(chain, controlHistoryEvent{ID: event.ID, Previous: *event.Previous, Type: event.Type, Time: event.Time, State: event.State})
	}
	redriven, since, ok := attemptOrder(len(history), func(i int) (int64, string) { return history[i].ID, history[i].Type })
	if !ok || redriven != redrive {
		return executionEndInvalid
	}
	lineage := stateLineage(chain)
	if r.Tasks != nil {
		seen := map[string]bool{}
		for _, task := range *r.Tasks {
			if task.SubmittedEventID <= since || events[task.SubmittedEventID].Type != "TaskSubmitted" ||
				task.State != nil && !executionState.MatchString(*task.State) ||
				task.LaunchOrdinal != nil && (*task.LaunchOrdinal < 0 || *task.LaunchOrdinal > 2 || task.State == nil) ||
				!executionFacts(task.Unavailable, map[string]bool{"task_arn": task.TaskARN != nil, "state": task.State != nil, "launch_ordinal": task.LaunchOrdinal != nil}) {
				return executionEndInvalid
			}
			if task.TaskARN != nil {
				if logctx.ECSTaskARN(*task.TaskARN) == "" || seen[*task.TaskARN] {
					return executionEndInvalid
				}
				seen[*task.TaskARN] = true
			}
		}
	}
	if r.ControlStates != nil {
		seen := map[int64]bool{}
		for _, state := range *r.ControlStates {
			entry := events[state.EnteredEventID]
			exited := lineage.exitedAt(state.EnteredEventID)
			_, isEntry := stateExit[entry.Type]
			if state.EnteredEventID <= since || seen[state.EnteredEventID] || !isEntry || entry.State != state.State ||
				(state.ExitedAt == nil) != (exited == nil) || state.ExitedAt != nil && !state.ExitedAt.Equal(*exited) ||
				state.EnteredAt != nil && (state.EnteredAt.IsZero() || entry.Time == nil || !state.EnteredAt.Equal(*entry.Time)) ||
				state.ExitedAt != nil && state.EnteredAt != nil && state.ExitedAt.Before(*state.EnteredAt) ||
				!executionFacts(state.Unavailable, map[string]bool{"entered_at": state.EnteredAt != nil, "exited_at": state.ExitedAt != nil}) {
				return executionEndInvalid
			}
			seen[state.EnteredEventID] = true
		}
	}
	return nil
}

// validFacts checks an event's optional facts: its time, a failure's error
// name and an ECS callback's binding. Each is present or named unavailable
// only where the event type can have it.
func (e ExecutionHistoryEvent) validFacts(taskPrefix string) bool {
	facts := map[string]bool{"time": e.Time != nil}
	// A state name or reviewer that failed its screen is left out as withheld.
	for name, value := range map[string]string{"state": e.State, "reviewer": e.Reviewer} {
		if reason, withheld := e.Unavailable[name]; withheld {
			if reason != "withheld" || value != "" {
				return false
			}
			facts[name] = false
		}
	}
	if _, failure := errorEvents[types.HistoryEventType(e.Type)]; failure {
		facts["error"] = e.Error != ""
		if reason, ok := e.Unavailable["error"]; ok && reason != "withheld" && reason != "not_reported" {
			return false
		}
	} else if e.Error != "" {
		return false
	}
	if e.Error != "" && !SafeExecutionError(e.Error) {
		return false
	}
	_, unbound := e.Unavailable["task_arn"]
	if e.Type == string(types.HistoryEventTypeTaskSucceeded) && (e.TaskARN != "" || unbound) {
		facts["task_arn"], facts["committed_result_sha256"] = e.TaskARN != "", e.ResultSHA256 != ""
		switch reason := e.Unavailable["task_arn"]; {
		case reason != e.Unavailable["committed_result_sha256"]:
			return false
		case unbound && reason != "invalid" && reason != "execution_data_truncated" && reason != "not_reported":
			return false
		case e.TaskARN != "" && (!strings.HasPrefix(e.TaskARN, taskPrefix) || logctx.ECSTaskARN(e.TaskARN) != e.TaskARN ||
			!artifacts.ValidSHA256(e.ResultSHA256)):
			return false
		}
	} else if e.TaskARN != "" || e.ResultSHA256 != "" {
		return false
	}
	if reason, unavailable := e.Unavailable["join_results"]; e.Join != nil || unavailable {
		if e.Type != string(types.HistoryEventTypeTaskStateEntered) || reviewrecord.JoinDecision(e.State) == "" ||
			e.Join != nil && !e.Join.Valid() ||
			unavailable && reason != "execution_data_truncated" && reason != "invalid" && reason != "not_reported" {
			return false
		}
		facts["join_results"] = e.Join != nil
	}
	return executionFacts(e.Unavailable, facts)
}

func executionTerminal(kind string) bool {
	switch types.HistoryEventType(kind) {
	case types.HistoryEventTypeExecutionSucceeded, types.HistoryEventTypeExecutionFailed,
		types.HistoryEventTypeExecutionAborted, types.HistoryEventTypeExecutionTimedOut:
		return true
	}
	return false
}

// attemptOrder checks how terminal events and redrives alternate in a history
// that ends at a terminal event. It returns the number of redrives and the ID
// of the last, after which the final attempt's own events follow. Step
// Functions redrives only a failed, aborted or timed-out execution and ends
// each attempt with one terminal event, so a terminal event is followed by
// no other terminal event until a redrive, and nothing follows a success.
// The derivation and the stored-record validator both use it.
// https://docs.aws.amazon.com/step-functions/latest/apireference/API_RedriveExecution.html
func attemptOrder(n int, event func(int) (int64, string)) (redrives int32, since int64, ok bool) {
	closed := ""
	for i := range n {
		id, kind := event(i)
		switch {
		case closed == string(types.HistoryEventTypeExecutionSucceeded):
			return 0, 0, false
		case kind == string(types.HistoryEventTypeExecutionRedriven):
			if closed == "" {
				return 0, 0, false
			}
			redrives, since, closed = redrives+1, id, ""
		case executionTerminal(kind):
			if closed != "" {
				return 0, 0, false
			}
			closed = kind
		}
	}
	return redrives, since, closed != ""
}

func validExecutionTime(t *time.Time) bool { return t != nil && !t.IsZero() }

func executionFacts(unavailable map[string]string, facts map[string]bool) bool {
	for key, present := range facts {
		if _, missing := unavailable[key]; present == missing {
			return false
		}
	}
	for key, reason := range unavailable {
		if _, known := facts[key]; !known {
			return false
		}
		switch reason {
		case "not_reported", "not_applicable", "withheld", "invalid", "execution_data_truncated":
		default:
			return false
		}
	}
	return true
}
