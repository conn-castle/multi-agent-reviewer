package recorder

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

// ExecutionHistory holds what an end record needs from one execution's
// history, read oldest first with execution data up to the event's own
// terminal event. Add drops each page's payloads except a terminal event's
// error, cause and short output, so the caller need not hold the whole history.
type ExecutionHistory struct {
	// cluster is the review cluster a callback's task must belong to.
	cluster string
	// descriptions holds screened Lambda response candidates for attribution
	// before the end record is saved.
	descriptions map[int64]descriptionCandidate
	providers    []cloudstage.ProviderWork
	// status and stopMillis name the event's own terminal event.
	status     types.ExecutionStatus
	stopMillis int64
	events     []types.HistoryEvent
	tasks      []ExecutionTask
	facts      map[int64]eventFacts
	// matched means the last event is the event's own terminal event.
	matched bool
	// lastStop is the latest stop time, in milliseconds, of any terminal
	// execution event read; succeeded means one of them is a success.
	lastStop  int64
	succeeded bool
	ended     bool
}

// NewExecutionHistory reads toward the terminal event of status at stopMillis.
func NewExecutionHistory(cluster string, status types.ExecutionStatus, stopMillis int64) *ExecutionHistory {
	return &ExecutionHistory{cluster: cluster, status: status, stopMillis: stopMillis}
}

var errHistoryIncomplete = errors.New("execution history incomplete")

// Add appends the next page. Step Functions numbers events sequentially from
// one, so a page that does not continue the sequence means a page was missed
// or repeated; a page after the one without a next token is refused too.
// Reading ends at the event's own terminal event: the events after it, and
// any later page, are not read and count toward no limit.
func (h *ExecutionHistory) Add(page *sfn.GetExecutionHistoryOutput) error {
	if page == nil || h.ended {
		return errHistoryIncomplete
	}
	token := aws.ToString(page.NextToken)
	if token != "" && len(page.Events) == 0 {
		return errHistoryIncomplete
	}
	read := page.Events
	for i, e := range page.Events {
		if e.Type == terminalEvent[h.status] && validExecutionTime(e.Timestamp) && e.Timestamp.UnixMilli() == h.stopMillis {
			read, h.matched = page.Events[:i+1], true
			break
		}
	}
	if len(h.events)+len(read) > MaxExecutionHistoryEvents {
		return errHistoryCap
	}
	// Step Functions numbers history events sequentially, starting at one.
	// https://docs.aws.amazon.com/step-functions/latest/apireference/API_HistoryEvent.html
	for i, e := range read {
		if e.Id != int64(len(h.events)+i+1) || e.Id == 1 && e.Type != types.HistoryEventTypeExecutionStarted {
			return errHistoryIncomplete
		}
		if e.PreviousEventId < 0 || e.PreviousEventId >= e.Id {
			return errHistoryContradiction
		}
	}
	h.observe(read)
	for _, e := range read {
		h.observeDescription(e)
		if executionTerminal(string(e.Type)) && validExecutionTime(e.Timestamp) {
			h.lastStop = max(h.lastStop, e.Timestamp.UnixMilli())
		}
		h.succeeded = h.succeeded || e.Type == types.HistoryEventTypeExecutionSucceeded
		facts, ok := h.eventFacts(e)
		facts.join, facts.joinReason = h.observeJoin(e)
		if ok || facts.join != nil || facts.joinReason != "" {
			if h.facts == nil {
				h.facts = map[int64]eventFacts{}
			}
			h.facts[e.Id] = facts
		}
		safe := types.HistoryEvent{Id: e.Id, PreviousEventId: e.PreviousEventId, Timestamp: e.Timestamp,
			Type: e.Type, MapIterationStartedEventDetails: e.MapIterationStartedEventDetails}
		if validExecutionTime(e.Timestamp) {
			normalized := e.Timestamp.UTC()
			safe.Timestamp = &normalized
		}
		if e.StateEnteredEventDetails != nil {
			safe.StateEnteredEventDetails = &types.StateEnteredEventDetails{Name: e.StateEnteredEventDetails.Name}
		}
		if e.StateExitedEventDetails != nil {
			safe.StateExitedEventDetails = &types.StateExitedEventDetails{Name: e.StateExitedEventDetails.Name}
		}
		// A terminal event's error, cause and output are its attempt's own;
		// the description holds only the latest attempt's. Only a short
		// output can be an admission outcome.
		if d := e.ExecutionFailedEventDetails; d != nil {
			safe.ExecutionFailedEventDetails = &types.ExecutionFailedEventDetails{Error: d.Error, Cause: d.Cause}
		}
		if d := e.ExecutionAbortedEventDetails; d != nil {
			safe.ExecutionAbortedEventDetails = &types.ExecutionAbortedEventDetails{Error: d.Error, Cause: d.Cause}
		}
		if d := e.ExecutionTimedOutEventDetails; d != nil {
			safe.ExecutionTimedOutEventDetails = &types.ExecutionTimedOutEventDetails{Error: d.Error, Cause: d.Cause}
		}
		if d := e.ExecutionSucceededEventDetails; d != nil && len(aws.ToString(d.Output)) <= 64 {
			safe.ExecutionSucceededEventDetails = &types.ExecutionSucceededEventDetails{Output: d.Output}
		}

		h.events = append(h.events, safe)
	}
	h.ended = token == "" || h.matched
	return nil
}

// eventFacts are what an event keeps beyond its identity and time: a
// failure's screened error name, or an ECS callback's result binding. A
// reason names a fact the event should have had but that cannot be kept.
type eventFacts struct {
	join                            *reviewrecord.JoinResults
	joinReason                      string
	err, errReason                  string
	callback                        bool
	task, result, run, resultReason string
}

// errorEvents are the task, Lambda, evaluation and execution failure, timeout
// and abort events, whose details carry an Error name. Only the name is kept,
// never the Cause.
var errorEvents = map[types.HistoryEventType]func(types.HistoryEvent) *string{
	types.HistoryEventTypeTaskFailed: func(e types.HistoryEvent) *string {
		if e.TaskFailedEventDetails == nil {
			return nil
		}
		return e.TaskFailedEventDetails.Error
	},
	types.HistoryEventTypeTaskStartFailed: func(e types.HistoryEvent) *string {
		if e.TaskStartFailedEventDetails == nil {
			return nil
		}
		return e.TaskStartFailedEventDetails.Error
	},
	types.HistoryEventTypeTaskSubmitFailed: func(e types.HistoryEvent) *string {
		if e.TaskSubmitFailedEventDetails == nil {
			return nil
		}
		return e.TaskSubmitFailedEventDetails.Error
	},
	types.HistoryEventTypeTaskTimedOut: func(e types.HistoryEvent) *string {
		if e.TaskTimedOutEventDetails == nil {
			return nil
		}
		return e.TaskTimedOutEventDetails.Error
	},
	types.HistoryEventTypeLambdaFunctionFailed: func(e types.HistoryEvent) *string {
		if e.LambdaFunctionFailedEventDetails == nil {
			return nil
		}
		return e.LambdaFunctionFailedEventDetails.Error
	},
	types.HistoryEventTypeLambdaFunctionScheduleFailed: func(e types.HistoryEvent) *string {
		if e.LambdaFunctionScheduleFailedEventDetails == nil {
			return nil
		}
		return e.LambdaFunctionScheduleFailedEventDetails.Error
	},
	types.HistoryEventTypeLambdaFunctionStartFailed: func(e types.HistoryEvent) *string {
		if e.LambdaFunctionStartFailedEventDetails == nil {
			return nil
		}
		return e.LambdaFunctionStartFailedEventDetails.Error
	},
	types.HistoryEventTypeLambdaFunctionTimedOut: func(e types.HistoryEvent) *string {
		if e.LambdaFunctionTimedOutEventDetails == nil {
			return nil
		}
		return e.LambdaFunctionTimedOutEventDetails.Error
	},
	types.HistoryEventTypeExecutionFailed: func(e types.HistoryEvent) *string {
		if e.ExecutionFailedEventDetails == nil {
			return nil
		}
		return e.ExecutionFailedEventDetails.Error
	},
	types.HistoryEventTypeExecutionTimedOut: func(e types.HistoryEvent) *string {
		if e.ExecutionTimedOutEventDetails == nil {
			return nil
		}
		return e.ExecutionTimedOutEventDetails.Error
	},
	types.HistoryEventTypeExecutionAborted: func(e types.HistoryEvent) *string {
		if e.ExecutionAbortedEventDetails == nil {
			return nil
		}
		return e.ExecutionAbortedEventDetails.Error
	},
	types.HistoryEventTypeEvaluationFailed: func(e types.HistoryEvent) *string {
		if e.EvaluationFailedEventDetails == nil {
			return nil
		}
		return e.EvaluationFailedEventDetails.Error
	},
}

// callbackFields are the completion broker result's fields. Native
// runTask.sync output uses AWS's capitalized names and has none of them.
var callbackFields = []string{"task_arn", "run_id", "stage", "committed_result_sha256"}

func (h *ExecutionHistory) eventFacts(e types.HistoryEvent) (eventFacts, bool) {
	if errorName, ok := errorEvents[e.Type]; ok {
		name := aws.ToString(errorName(e))
		if SafeExecutionError(name) {
			return eventFacts{err: name}, true
		}
		return eventFacts{errReason: absentExecutionText(name)}, true
	}
	d := e.TaskSucceededEventDetails
	if e.Type != types.HistoryEventTypeTaskSucceeded || d == nil || aws.ToString(d.ResourceType) != "ecs" {
		return eventFacts{}, false
	}
	// An ECS completion whose output cannot be read might have been the
	// callback, so it names the binding as unavailable.
	unread := eventFacts{callback: true, resultReason: "invalid"}
	switch {
	case d.OutputDetails != nil && d.OutputDetails.Truncated:
		unread.resultReason = "execution_data_truncated"
		return unread, true
	case d.Output == nil:
		unread.resultReason = "not_reported"
		return unread, true
	}
	if !json.Valid([]byte(*d.Output)) {
		return unread, true
	}
	// Only an object can be the broker's result; null, a string, an array or
	// a number is not a callback, like an object without its fields.
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(*d.Output), &fields) != nil {
		return eventFacts{}, false
	}
	if !slices.ContainsFunc(callbackFields, func(name string) bool { _, ok := fields[name]; return ok }) {
		return eventFacts{}, false
	}
	var result ecscompletion.Result
	if artifacts.DecodeRecord([]byte(*d.Output), &result) != nil || !canonicalTask(h.cluster, result.TaskARN) ||
		!artifacts.ValidSHA256(result.ResultSHA256) || !artifacts.ValidID(result.RunID) || logctx.Token(result.Stage) == "" {
		return unread, true
	}
	return eventFacts{callback: true, task: result.TaskARN, result: result.ResultSHA256, run: result.RunID}, true
}

// apply puts the event's facts on its stored row. A callback naming another
// run is not this record's binding and is stored as invalid.
func (f eventFacts) apply(row *ExecutionHistoryEvent, run string) {
	row.Join = f.join
	if f.joinReason != "" {
		if row.Unavailable == nil {
			row.Unavailable = make(map[string]string)
		}
		row.Unavailable["join_results"] = f.joinReason
	}
	reason := ""
	switch {
	case f.err != "":
		row.Error = f.err
	case f.errReason != "":
		reason = f.errReason
	case !f.callback:
	case f.resultReason == "" && f.run == run:
		row.TaskARN, row.ResultSHA256 = f.task, f.result
	case f.resultReason == "":
		reason = "invalid"
	default:
		reason = f.resultReason
	}
	if reason == "" {
		return
	}
	if row.Unavailable == nil {
		row.Unavailable = map[string]string{}
	}
	if f.callback {
		row.Unavailable["task_arn"], row.Unavailable["committed_result_sha256"] = reason, reason
	} else {
		row.Unavailable["error"] = reason
	}
}

// observe keeps only the ECS launch identity from an untruncated AWS response.
// Submission output holds ECS facts before the RunTask.sync completion output
// can be replaced by the native success callback.
func (h *ExecutionHistory) observe(events []types.HistoryEvent) {
	for _, e := range events {
		d := e.TaskSubmittedEventDetails
		if d == nil || aws.ToString(d.ResourceType) != "ecs" {
			continue
		}
		row := ExecutionTask{SubmittedEventID: e.Id, Unavailable: map[string]string{}}
		switch {
		case d.OutputDetails != nil && d.OutputDetails.Truncated:
			row.Unavailable["task_arn"] = "execution_data_truncated"
		case d.Output == nil:
			row.Unavailable["task_arn"] = "not_reported"
		default:
			var response struct {
				TaskARN string `json:"TaskArn"`
				Tasks   []struct {
					TaskARN string `json:"TaskArn"`
				} `json:"Tasks"`
			}
			if json.Unmarshal([]byte(*d.Output), &response) != nil {
				row.Unavailable["task_arn"] = "invalid"
			} else {
				arn := response.TaskARN
				if arn == "" && len(response.Tasks) == 1 {
					arn = response.Tasks[0].TaskARN
				}
				if arn = logctx.ECSTaskARN(arn); arn != "" {
					row.TaskARN = &arn
				} else {
					row.Unavailable["task_arn"] = "not_reported"
				}
			}
		}
		h.tasks = append(h.tasks, row)
	}
}

var terminalEvent = map[types.ExecutionStatus]types.HistoryEventType{
	types.ExecutionStatusSucceeded: types.HistoryEventTypeExecutionSucceeded,
	types.ExecutionStatusFailed:    types.HistoryEventTypeExecutionFailed,
	types.ExecutionStatusTimedOut:  types.HistoryEventTypeExecutionTimedOut,
	types.ExecutionStatusAborted:   types.HistoryEventTypeExecutionAborted,
}

var (
	errTerminalPending = errors.New("execution history does not yet hold the terminal event")
	// errTerminalContradiction means a complete history already has a success
	// or a terminal event at or after the event's stop time, but not the
	// event's own.
	errTerminalContradiction = errors.New("execution history contradicts the terminal event")
)

// DeriveExecutionEnd builds the record of the attempt that ended with the
// history's wanted terminal event. History is append-only and keeps every
// attempt's terminal event, so the record is the history cut at that event,
// whatever the execution has done since. The description supplies only facts
// a redrive does not change: name, state machine, input and start.
// errTerminalPending means the history may not have caught up with the event.
func DeriveExecutionEnd(ex *sfn.DescribeExecutionOutput, history *ExecutionHistory) (ExecutionEnd, error) {
	if ex == nil || history == nil || !history.ended {
		return ExecutionEnd{}, errHistoryIncomplete
	}
	arn := aws.ToString(ex.ExecutionArn)
	status := history.status
	if _, closed := terminalEvent[status]; arn == "" || !closed {
		return ExecutionEnd{}, errors.New("execution end status is invalid")
	}
	if !history.matched {
		// Nothing follows a success, so after one the event's terminal event
		// can never appear.
		if history.lastStop >= history.stopMillis || history.succeeded {
			return ExecutionEnd{}, errTerminalContradiction
		}
		return ExecutionEnd{}, errTerminalPending
	}
	events := history.events
	terminal := events[len(events)-1]
	// The attempt's own events follow the last redrive before its terminal event.
	redrive, since, ok := attemptOrder(len(events), func(i int) (int64, string) { return events[i].Id, string(events[i].Type) })
	if !ok {
		return ExecutionEnd{}, errHistoryContradiction
	}
	attempt := slices.IndexFunc(events, func(e types.HistoryEvent) bool { return e.Id > since })
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(ex.Input)))
	if err != nil {
		return ExecutionEnd{}, errors.New("review execution input is invalid")
	}
	generation := int64(0)
	if req.Recovery != nil {
		generation = req.Recovery.Generation
	}
	stopped := terminal.Timestamp.UTC()
	record := ExecutionEnd{SchemaVersion: ExecutionEndSchema, ExecutionARN: arn, RunID: req.RunID, Generation: &generation,
		Status: string(status), StoppedAt: &stopped, RedriveCount: &redrive, Unavailable: map[string]string{}}
	for name, present := range map[string]bool{
		"execution_name": aws.ToString(ex.Name) != "", "state_machine_arn": aws.ToString(ex.StateMachineArn) != "",
		"started_at": ex.StartDate != nil && !ex.StartDate.IsZero(),
	} {
		if !present {
			record.Unavailable[name] = "not_reported"
		}
	}
	if record.Unavailable["execution_name"] == "" {
		record.ExecutionName = ex.Name
	}
	if record.Unavailable["state_machine_arn"] == "" {
		record.MachineARN = ex.StateMachineArn
	}
	if record.Unavailable["started_at"] == "" {
		started := ex.StartDate.UTC()
		record.StartedAt = &started
	}
	var code, cause, output string
	switch {
	case terminal.ExecutionFailedEventDetails != nil:
		code, cause = aws.ToString(terminal.ExecutionFailedEventDetails.Error), aws.ToString(terminal.ExecutionFailedEventDetails.Cause)
	case terminal.ExecutionAbortedEventDetails != nil:
		code, cause = aws.ToString(terminal.ExecutionAbortedEventDetails.Error), aws.ToString(terminal.ExecutionAbortedEventDetails.Cause)
	case terminal.ExecutionTimedOutEventDetails != nil:
		code, cause = aws.ToString(terminal.ExecutionTimedOutEventDetails.Error), aws.ToString(terminal.ExecutionTimedOutEventDetails.Cause)
	case terminal.ExecutionSucceededEventDetails != nil:
		output = aws.ToString(terminal.ExecutionSucceededEventDetails.Output)
	}
	if SafeExecutionError(code) {
		record.Error = &code
	} else {
		record.Unavailable["error"] = absentExecutionText(code)
	}
	if SafeExecutionCause(code, cause) {
		record.Cause = &cause
	} else {
		record.Unavailable["cause"] = absentExecutionText(cause)
	}
	project(&record, events, history.tasks, history.facts, req.Providers, since)
	switch output {
	case `"duplicate_head"`, `"review_limit_reached"`, `"no_changes"`, `"license_blocked"`:
		outcome := strings.Trim(output, `"`)
		record.Admission = &outcome
	default:
		switch {
		case status == types.ExecutionStatusFailed && (code == "resume_canary_target_rejected" || code == "invalid_admission_result"):
			record.Admission = &code
		case status != types.ExecutionStatusSucceeded:
			states := admissionStates(events[attempt:])
			admission := states["Admission"]
			if states["Prepare"] == "" {
				switch {
				case status == types.ExecutionStatusFailed && (admission == "failed" || admission == "timed_out"):
					record.Admission = aws.String("admission_failed")
				case status == types.ExecutionStatusTimedOut && (admission == "running" || admission == "timed_out"):
					record.Admission = aws.String("admission_timed_out")
				case status == types.ExecutionStatusAborted && admission == "running":
					record.Admission = aws.String("admission_aborted")
				}
			}
		}
	}
	if record.Admission == nil {
		record.Unavailable["admission_outcome"] = "not_applicable"
	}
	return record, nil
}

var (
	launchState  = regexp.MustCompile(`(?:PrepareCapacityFallback|(?:Codex|Claude|Antigravity|Grok|Muse)(?:LaunchFixture)?Review([123])|(?:Prepare|Extract|Normalize|Finalize)(?:Retry([23]))?)$`)
	prepareState = regexp.MustCompile(`Prepare(?:CapacityFallback|Retry[23])?$`)
	controlState = regexp.MustCompile(`(?:Report(?:Prepared|Recovery|Provider|Joined|Unreconciled|Extraction|Normalized|PreparationFailure|Complete|Failure)|Reconcile[123]|(?:Prepare|Extract|Normalize|Finalize)Retry(?:Probe|Wait)[12])$`)
)

// project keeps every event of the cut history and the control states and
// ECS launches of the attempt, whose events follow event since.
func project(record *ExecutionEnd, history []types.HistoryEvent, observed []ExecutionTask, facts map[int64]eventFacts,
	providers []cloudstage.ProviderWork, since int64) {
	timings := projectControlHistory(history, providers)
	lineage := stateLineage(timings)
	events := make([]ExecutionHistoryEvent, 0, len(timings))
	states := make([]ExecutionControlState, 0)
	for _, e := range timings {
		previous := e.Previous
		row := ExecutionHistoryEvent{ID: e.ID, Previous: &previous, Type: e.Type,
			Time: e.Time, State: e.State, Reviewer: e.Reviewer}
		if e.Time == nil || e.Time.IsZero() {
			row.Time = nil
			row.Unavailable = map[string]string{"time": "not_reported"}
		}
		// A value that fails its screen is left out and named; it never costs
		// the record.
		if !safeState(row.State) {
			row.State = ""
			row.withhold("state")
		}
		if row.Reviewer != "" && logctx.Token(row.Reviewer) != row.Reviewer {
			row.Reviewer = ""
			row.withhold("reviewer")
		}
		if f, ok := facts[e.ID]; ok {
			f.apply(&row, record.RunID)
		}
		events = append(events, row)
		if _, entry := stateExit[e.Type]; entry && e.ID > since && controlState.MatchString(e.State) {
			wait := ExecutionControlState{State: e.State, EnteredEventID: e.ID, EnteredAt: row.Time,
				ExitedAt: lineage.exitedAt(e.ID), Unavailable: map[string]string{}}
			for name, at := range map[string]*time.Time{"entered_at": wait.EnteredAt, "exited_at": wait.ExitedAt} {
				if at == nil {
					wait.Unavailable[name] = "not_reported"
				}
			}
			states = append(states, wait)
		}
	}
	record.History, record.ControlStates = &events, &states

	last := history[len(history)-1].Id
	tasks := make([]ExecutionTask, 0)
	seen := make(map[string]bool)
	for _, task := range observed {
		if task.SubmittedEventID <= since || task.SubmittedEventID > last {
			continue
		}
		task.Unavailable = cloneReasons(task.Unavailable)
		if task.TaskARN != nil {
			if seen[*task.TaskARN] {
				continue
			}
			seen[*task.TaskARN] = true
		}
		state := lineage.entries[lineage.entry[task.SubmittedEventID]].State
		switch {
		case state == "":
			task.Unavailable["state"] = "not_reported"
		case !safeState(state):
			task.Unavailable["state"], state = "withheld", ""
		default:
			task.State = &state
		}
		match := launchState.FindStringSubmatch(state)
		if state == "" || match == nil {
			task.Unavailable["launch_ordinal"] = "not_reported"
		} else {
			ordinal := 0
			for _, suffix := range match[1:] {
				if suffix != "" {
					ordinal = int(suffix[0] - '1')
				}
			}
			task.LaunchOrdinal = &ordinal
		}
		tasks = append(tasks, task)
	}
	record.Tasks = &tasks
}

func safeState(name string) bool { return name == "" || executionState.MatchString(name) }

func (e *ExecutionHistoryEvent) withhold(name string) {
	if e.Unavailable == nil {
		e.Unavailable = map[string]string{}
	}
	e.Unavailable[name] = "withheld"
}

// stateExit pairs each task or wait state entry type with its exit type.
var stateExit = map[string]string{
	string(types.HistoryEventTypeTaskStateEntered): string(types.HistoryEventTypeTaskStateExited),
	string(types.HistoryEventTypeWaitStateEntered): string(types.HistoryEventTypeWaitStateExited),
}

// lineage attributes events to the task or wait state entry whose
// previous-event chain they continue.
type lineage struct {
	entry   map[int64]int64
	entries map[int64]controlHistoryEvent
	exits   map[int64]controlHistoryEvent
}

// stateLineage follows each event's previous-event chain to its state entry.
// An entry's exit is the first exit of the matching type and state name in
// its own chain, so an exit of another entry of the same state never counts.
// The derivation and the stored-record validator both use it.
func stateLineage(events []controlHistoryEvent) lineage {
	l := lineage{entry: make(map[int64]int64, len(events)), entries: map[int64]controlHistoryEvent{}, exits: map[int64]controlHistoryEvent{}}
	for _, e := range events {
		parent := l.entry[e.Previous]
		if _, ok := stateExit[e.Type]; ok {
			parent = e.ID
			l.entries[e.ID] = e
		} else if entry, ok := l.entries[parent]; ok && stateExit[entry.Type] == e.Type && entry.State == e.State {
			if _, exited := l.exits[parent]; !exited {
				l.exits[parent] = e
			}
		}
		l.entry[e.ID] = parent
	}
	return l
}

// exitedAt is the time of the entry's own exit, if it has one with a time.
func (l lineage) exitedAt(entry int64) *time.Time {
	if exit, ok := l.exits[entry]; ok && validExecutionTime(exit.Time) {
		return exit.Time
	}
	return nil
}

func cloneReasons(reasons map[string]string) map[string]string {
	out := make(map[string]string, len(reasons))
	for k, v := range reasons {
		out[k] = v
	}
	return out
}

func absentExecutionText(value string) string {
	if value == "" {
		return "not_reported"
	}
	return "withheld"
}

type controlHistoryEvent struct {
	ID       int64      `json:"id"`
	Previous int64      `json:"previous"`
	Type     string     `json:"type"`
	Time     *time.Time `json:"time"`
	State    string     `json:"state,omitempty"`
	Reviewer string     `json:"reviewer,omitempty"`
}

func projectControlHistory(history []types.HistoryEvent, providers []cloudstage.ProviderWork) []controlHistoryEvent {
	iterations := mapIterations(history)
	events := make([]controlHistoryEvent, 0, len(history))
	for _, e := range history {
		name := ""
		if e.StateEnteredEventDetails != nil {
			name = aws.ToString(e.StateEnteredEventDetails.Name)
		} else if e.StateExitedEventDetails != nil {
			name = aws.ToString(e.StateExitedEventDetails.Name)
		}
		instance := ""
		if p, ok := iterationReviewer(iterations, e, providers); ok {
			instance = p.ReviewerKey()
		}
		events = append(events, controlHistoryEvent{e.Id, e.PreviousEventId, string(e.Type), e.Timestamp, name, instance})
	}
	return events
}

// mapIterations attributes events to their Map iteration by ancestry rather
// than interleaved event order. Parents always precede children in history.
// Events after an iteration or the Map state ends belong to no iteration.
func mapIterations(events []types.HistoryEvent) map[int64]int {
	index := make(map[int64]int, len(events))
	for _, event := range events {
		switch event.Type {
		case types.HistoryEventTypeMapIterationStarted:
			if detail := event.MapIterationStartedEventDetails; detail != nil {
				index[event.Id] = int(detail.Index)
			}
			continue
		case types.HistoryEventTypeMapIterationSucceeded, types.HistoryEventTypeMapIterationFailed, types.HistoryEventTypeMapIterationAborted,
			types.HistoryEventTypeMapStateExited, types.HistoryEventTypeMapStateSucceeded, types.HistoryEventTypeMapStateFailed, types.HistoryEventTypeMapStateAborted:
			continue
		}
		if i, ok := index[event.PreviousEventId]; ok && event.PreviousEventId < event.Id {
			index[event.Id] = i
		}
	}
	return index
}

// iterationReviewer names the selected instance of an event inside a Map iteration.
func iterationReviewer(iterations map[int64]int, event types.HistoryEvent, selected []cloudstage.ProviderWork) (cloudstage.ProviderWork, bool) {
	i, ok := iterations[event.Id]
	if !ok || i < 0 || i >= len(selected) {
		return cloudstage.ProviderWork{}, false
	}
	return selected[i], true
}

// admissionStates follows ReviewStatus's task-state ancestry for the two
// states that determine whether the execution ended before admission.
func admissionStates(events []types.HistoryEvent) map[string]string {
	byID := make(map[int64]types.HistoryEvent, len(events))
	states := map[string]string{}
	for _, event := range events {
		byID[event.Id] = event
		if (event.Type == types.HistoryEventTypeTaskStateEntered || event.Type == types.HistoryEventTypeWaitStateEntered) && event.StateEnteredEventDetails != nil {
			if name := stageName(aws.ToString(event.StateEnteredEventDetails.Name)); name != "" {
				states[name] = "running"
			}
		}
		status := ""
		switch event.Type {
		case types.HistoryEventTypeTaskScheduled:
			// An ASL retry schedules a new attempt without entering the task
			// state again. Do not retain the previous attempt's failure while
			// the retry is launching or running.
			status = "running"
		case types.HistoryEventTypeTaskSucceeded:
			status = "success"
		case types.HistoryEventTypeTaskFailed, types.HistoryEventTypeTaskStartFailed, types.HistoryEventTypeTaskSubmitFailed:
			status = "failed"
		case types.HistoryEventTypeTaskTimedOut:
			status = "timed_out"
		}
		if status == "" {
			continue
		}
		for prior := event.PreviousEventId; prior > 0; {
			parent, ok := byID[prior]
			if !ok {
				break
			}
			if parent.Type == types.HistoryEventTypeTaskStateEntered && parent.StateEnteredEventDetails != nil {
				if name := stageName(aws.ToString(parent.StateEnteredEventDetails.Name)); name != "" {
					states[name] = status
				}
				break
			}
			if parent.PreviousEventId >= prior {
				break
			}
			prior = parent.PreviousEventId
		}
	}
	return states
}

func stageName(name string) string {
	switch {
	case strings.HasSuffix(name, "Admission"):
		return "Admission"
	case prepareState.MatchString(name):
		return "Prepare"
	default:
		return ""
	}
}

// The gate report state receives the exact Map result independently of whether
// the SQS callback is sent or the status worker can finish.
func (h *ExecutionHistory) observeJoin(event types.HistoryEvent) (*reviewrecord.JoinResults, string) {
	detail := event.StateEnteredEventDetails
	if event.Type != types.HistoryEventTypeTaskStateEntered || detail == nil || reviewrecord.JoinDecision(aws.ToString(detail.Name)) == "" {
		return nil, ""
	}
	if detail.InputDetails != nil && detail.InputDetails.Truncated {
		return nil, "execution_data_truncated"
	}
	if detail.Input == nil || len(h.providers) == 0 {
		return nil, "not_reported"
	}
	var input struct {
		Results json.RawMessage `json:"provider_results"`
	}
	var results []json.RawMessage
	if json.Unmarshal([]byte(*detail.Input), &input) != nil || json.Unmarshal(input.Results, &results) != nil || results == nil {
		return nil, "invalid"
	}
	join := &reviewrecord.JoinResults{Received: len(results), Instances: make([]reviewrecord.JoinInstance, len(h.providers))}
	for n, work := range h.providers {
		instance := reviewrecord.JoinInstance{ReviewerID: work.ReviewerKey(), Provider: work.Provider, AttemptID: work.ProviderAttemptID,
			Reconciliation: "missing", Normalization: "missing"}
		if n < len(results) {
			instance.Observe(results[n])
		}
		join.Instances[n] = instance
	}
	if !join.Valid() {
		return nil, "invalid"
	}
	return join, ""
}
