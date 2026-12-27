package reviewindex

import (
	"encoding/hex"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

type slot struct {
	folder  string
	ordinal int
}

type launch struct {
	slot
	kind                       string
	work                       cloudstage.ProviderWork
	task, taskReason           string
	execution                  string
	redrive                    int32
	event, submitted, terminal recorder.ExecutionHistoryEvent
	endKeys                    []string
	launchKey                  string
}

var (
	executionARNPattern = regexp.MustCompile(`^arn:[a-z0-9-]+:states:[a-z0-9-]+:[0-9]{12}:execution:[A-Za-z0-9_-]{1,80}:[A-Za-z0-9_-]{1,80}$`)
	providerState       = regexp.MustCompile(`^(Codex|Claude|Antigravity|Grok|Muse)(LaunchFixture)?Review([123])$`)
	stageState          = regexp.MustCompile(`^(?:((?:Extract|Normalize))Agent(Claude|Antigravity|Grok|Muse))?(Prepare|Extract|Normalize|Finalize)(?:Retry([23]))?$`)
)

func machineState(state string) (string, string) {
	for _, m := range []string{"ReviewMachine", "FixtureMachine", "ResumeCanaryMachine"} {
		if tail, ok := strings.CutPrefix(state, m); ok && tail != "" {
			return m, tail
		}
	}
	return "", ""
}

func stateSlot(e recorder.ExecutionHistoryEvent, x *execution) (slot, string, cloudstage.ProviderWork) {
	if e.Type != "TaskStateEntered" {
		return slot{}, "", cloudstage.ProviderWork{}
	}
	machine, state := machineState(e.State)
	if machine == "" {
		return slot{}, "", cloudstage.ProviderWork{}
	}
	switch state {
	case "Admission":
		if machine != "FixtureMachine" {
			return slot{"admission.json", 0}, "admission", cloudstage.ProviderWork{}
		}
	case "PrepareCapacityFallback": // retained by executions of earlier releases
		return slot{"prepare", 0}, "prepare", cloudstage.ProviderWork{}
	}
	var kind, provider string
	ordinal := 0
	if match := providerState.FindStringSubmatch(state); match != nil {
		kind, provider, ordinal = "review", strings.ToLower(match[1]), int(match[3][0]-'1')
		if match[2] != "" && machine != "FixtureMachine" {
			return slot{}, "", cloudstage.ProviderWork{}
		}
	} else if match := stageState.FindStringSubmatch(state); match != nil && (match[1] == "" || match[1] == match[3]) {
		// Deployed state names retain the original names to identify launches.
		switch match[3] {
		case "Prepare":
			kind = "prepare"
		case "Extract":
			kind = "normalize"
		case "Normalize":
			kind = "consolidate"
		case "Finalize":
			kind = "publish"
		}
		if match[4] != "" {
			ordinal = int(match[4][0] - '1')
		}
	}
	if kind == "prepare" || kind == "publish" {
		return slot{kind, ordinal}, kind, cloudstage.ProviderWork{}
	}
	if kind == "" || x.input == nil {
		return slot{}, kind, cloudstage.ProviderWork{}
	}
	if kind == "consolidate" {
		return slot{path.Dir(manifests.ConsolidateResultPath(x.input.ConsolidationAttemptID)), ordinal}, kind, cloudstage.ProviderWork{}
	}
	for _, work := range x.input.Providers {
		if e.Reviewer != work.ReviewerKey() {
			continue
		}
		if kind == "normalize" {
			return slot{path.Dir(manifests.NormalizeResultPath(work.ReviewerKey(), x.input.ConsolidationAttemptID)), ordinal}, kind, work
		}
		if work.Provider == provider && !work.ReuseNative {
			return slot{path.Dir(manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID)), ordinal}, kind, work
		}
	}
	return slot{}, kind, cloudstage.ProviderWork{}
}

func stateEntry(kind string) bool {
	switch kind {
	case "TaskStateEntered", "WaitStateEntered":
		return true
	}
	return false
}

func taskTerminal(kind string) bool {
	switch kind {
	case "TaskSucceeded", "TaskFailed", "TaskStartFailed", "TaskSubmitFailed", "TaskTimedOut":
		return true
	}
	return false
}

func (l *launch) preStartFailed(x *execution) bool {
	if l.submitted.ID != 0 || l.task != "" || l.terminal.TaskARN != "" || l.taskReason != "" || x.segmentGaps[l.redrive] != "" {
		return false
	}
	switch l.terminal.Type {
	case "TaskFailed", "TaskStartFailed", "TaskSubmitFailed":
		switch l.terminal.Error {
		case "ECS.AmazonECSException", "ECS.ServerException", "AmazonECS.Unknown":
			return slices.ContainsFunc(x.ends, func(end endRecord) bool {
				return end.redrive == l.redrive
			})
		}
	}
	return false
}

func (l *launch) hasSingleSubmissionOnSuccess(x *execution) bool {
	// History is cumulative: use the first retained end that reaches the
	// terminal event.
	var history []recorder.ExecutionHistoryEvent
	for _, end := range x.ends {
		if int64(len(*end.record.History)) >= l.terminal.ID {
			history = *end.record.History
			break
		}
	}
	if history == nil || l.event.ID < 1 || l.terminal.ID <= l.event.ID {
		return false
	}
	// Each path carries the schedule ID until it reaches a submission.
	lineage := make([]int64, len(history)+1)
	lineage[l.event.ID] = l.event.ID
	for _, event := range history[l.event.ID:] {
		parent := lineage[*event.Previous]
		if parent == 0 || event.Type == "TaskScheduled" || stateEntry(event.Type) {
			continue
		}
		if event.Type == "TaskSubmitted" {
			if event.ID != l.submitted.ID {
				return false
			}
			parent = event.ID
		}
		lineage[event.ID] = parent
	}
	return lineage[l.terminal.ID] == l.submitted.ID
}

// hasUniqueSubmittedTask checks the original submission facts because task
// may also be supplied by a callback or launch evidence.
func (l *launch) hasUniqueSubmittedTask(x *execution, slots map[slot][]*launch, all map[string]*attempt) bool {
	if l.task == "" || l.submitted.ID == 0 || l.terminal.Unavailable["committed_result_sha256"] == "invalid" {
		return false
	}
	if !l.hasSingleSubmissionOnSuccess(x) {
		return false
	}
	submitted := false
	for _, end := range x.ends {
		for _, task := range *end.record.Tasks {
			if task.TaskARN == nil {
				continue
			}
			switch {
			case task.SubmittedEventID == l.submitted.ID:
				if *task.TaskARN != l.task {
					return false
				}
				submitted = true
			case *task.TaskARN == l.task:
				return false
			}
		}

		if slices.ContainsFunc(*end.record.History, func(event recorder.ExecutionHistoryEvent) bool {
			return event.ID != l.terminal.ID && event.TaskARN == l.task
		}) {
			return false
		}
	}
	for _, group := range slots {
		if slices.ContainsFunc(group, func(other *launch) bool { return other != l && other.task == l.task }) {
			return false
		}
		if len(group) != 1 {
			continue
		}
		// Attribution can fill in a singleton schedule's ARN from its launch evidence.
		other := group[0]
		if other == l || other.task != "" || other.taskReason == invalid {
			continue
		}
		claim := launchAttempt(all, other)
		if claim != nil && claim.reason == "" && claim.taskARN == l.task && claim.executionARN == l.execution &&
			claim.matches(x, other) && claim.matchesLaunchEvidence(other) &&
			(claim.ordinal != nil || other.terminal.ID != 0 && taskTerminal(other.terminal.Type)) {
			return false
		}
	}
	return submitted
}

func (p *projection) collectHistory(g int64, x *execution) map[slot][]*launch {
	slots := map[slot][]*launch{}
	seen := map[int64]*launch{}
	controls := map[int64]bool{}
	knownMachine := map[string]bool{}
	arn := ""
	for _, end := range x.ends {
		e := end.record
		if arn != "" && arn != e.ExecutionARN {
			p.issue(end.key, invalid)
			for _, record := range x.ends {
				p.probeEndTasks(x, record)
			}
			x.ends = nil
			x.rejectedEnds = true
			x.endReason = invalid
			p.classify(x)
			return slots
		}
		arn = e.ExecutionARN
	}
	var events map[int64]recorder.ExecutionHistoryEvent
	var joinKeys map[int64]string
	listed := len(x.ends)
	x.ends, events, joinKeys = p.compatibleEnds(x.ends)
	for id, event := range events {
		if id > x.gateEvent.ID && isGateEvent(event.Type, event.State) {
			x.gateEvent, x.gateJoinKey = event, joinKeys[id]
		}
	}
	// A rejected end's segment is missing for completeness.
	x.rejectedEnds = x.rejectedEnds || len(x.ends) != listed
	p.findSegmentGaps(g, x)
	for _, end := range x.ends {
		e := end.record
		p.probeEndTasks(x, end)
		submissions := map[int64]recorder.ExecutionTask{}
		for _, task := range *e.Tasks {
			submissions[task.SubmittedEventID] = task
		}

		entries := map[int64]recorder.ExecutionHistoryEvent{}
		schedules := map[int64]*launch{}
		historyLaunches := map[int64]*launch{}
		var segment int32
		for _, recorded := range *e.History {
			// Every record sees an event's facts observed by any compatible end.
			event := events[recorded.ID]
			if event.Type == "ExecutionRedriven" {
				segment++
			}
			entry := entries[*event.Previous]
			if stateEntry(event.Type) {
				entry = event
				if machine, _ := machineState(event.State); machine != "" {
					knownMachine[machine] = true
				}
			}
			entries[event.ID] = entry
			current := schedules[*event.Previous]
			if stateEntry(event.Type) {
				current = nil
			}
			if event.Type == "TaskScheduled" && entry.Type == "TaskStateEntered" {
				id, kind, work := stateSlot(entry, x)
				if kind != "" && id.folder == "" {
					p.issues = append(p.issues, Issue{RunID: p.run, Key: end.key, Reason: ambiguous, EventIDs: []int64{event.ID}})
				}
				if id.folder != "" {
					if event.Reviewer != "" && work.Provider != "" && event.Reviewer != work.ReviewerKey() {
						p.issue(end.key, invalid)
						current = nil
					} else {
						current = &launch{slot: id, kind: kind, work: work, event: event, execution: e.ExecutionARN, redrive: segment, endKeys: []string{end.key}}
						historyLaunches[event.ID] = current
					}
				}
			}
			schedules[event.ID] = current
			if current == nil {
				continue
			}
			if task, ok := submissions[event.ID]; ok {
				current.submitted = event
				current.taskReason = task.Unavailable["task_arn"]
				if task.State != nil && *task.State != entry.State || task.LaunchOrdinal != nil && *task.LaunchOrdinal != current.ordinal {
					p.issue(end.key, invalid)
					current.task, current.taskReason = "", invalid
				} else if task.TaskARN != nil && taskBelongs(*task.TaskARN, e.ExecutionARN) {
					current.task = *task.TaskARN
				} else if task.TaskARN != nil {
					p.issue(end.key, invalid)
					current.taskReason = invalid
				}
			}
			if event.Type == "TaskSubmitted" {
				current.submitted = event
				if current.task == "" && current.taskReason == "" {
					current.taskReason = x.segmentGaps[segment]
				}
			}
			if !taskTerminal(event.Type) {
				continue
			}
			if current.terminal.ID != 0 && current.terminal.ID != event.ID {
				p.issue(end.key, invalid)
				current.terminal = recorder.ExecutionHistoryEvent{}
				continue
			}
			current.terminal = event
			if event.TaskARN != "" {
				if current.task != "" && current.task != event.TaskARN {
					p.issue(end.key, invalid)
					current.task, current.taskReason = "", invalid
				} else if current.taskReason != invalid {
					current.task, current.taskReason = event.TaskARN, ""
				}
			} else if current.task == "" && current.taskReason == "" {
				current.taskReason = event.Unavailable["task_arn"]
			}
		}
		for _, id := range slices.Sorted(maps.Keys(historyLaunches)) {
			current := historyLaunches[id]
			if old := seen[id]; old != nil {
				mergeHistoryLaunch(p, old, current, end.key)
				continue
			}
			seen[id] = current
			slots[current.slot] = append(slots[current.slot], current)
		}
		for _, control := range *e.ControlStates {
			if controls[control.EnteredEventID] {
				continue
			}
			controls[control.EnteredEventID] = true
			p.timing(g, nil, "control/"+strconv.FormatInt(control.EnteredEventID, 10), control.State, control.EnteredAt, control.ExitedAt, nil,
				control.Unavailable["entered_at"], control.Unavailable["exited_at"], end.key)
		}

	}
	switch len(knownMachine) {
	case 1:
		for machine := range knownMachine {
			x.machine = machine
		}
	case 0:
	default:
		x.machine = invalid
		for _, end := range x.ends {
			p.issue(end.key, invalid)
		}
	}
	p.classify(x)
	return slots
}

func (p *projection) findSegmentGaps(g int64, x *execution) {
	if len(x.ends) == 0 {
		return
	}
	x.segmentGaps = map[int32]string{}
	next := int32(0)
	for _, end := range x.ends {
		for ; next < end.redrive; next++ {
			key := recorder.ExecutionEndKey(p.run, g, next)
			reason := invalid
			if _, known := p.objects[key]; !known {
				_, why := p.read(key, recorder.MaxExecutionEndBytes)
				reason = firstText(why, invalid)
				p.issue(key, reason)
			} else if i := slices.IndexFunc(p.issues, func(issue Issue) bool { return issue.Key == key }); i >= 0 {
				reason = p.issues[i].Reason
			}
			x.segmentGaps[next] = reason
			p.pending[key] = true
		}
		next = end.redrive + 1
	}
}

func endedAtAdmission(x *execution) bool {
	if len(x.ends) == 0 || x.ends[len(x.ends)-1].record.Admission == nil {
		return false
	}
	for _, end := range x.ends {
		for _, event := range *end.record.History {
			if event.Type != "TaskStateEntered" {
				continue
			}
			_, state := machineState(event.State)
			if state == "Prepare" || state == "PrepareCapacityFallback" {
				return false
			}
		}
	}
	return true
}

func isGateEvent(kind, name string) bool {
	_, state := machineState(name)
	return kind == "ChoiceStateEntered" && state == "ReconciliationGate" ||
		kind == "TaskStateEntered" && reviewrecord.JoinDecision(name) != ""
}

// An end is cumulative across redrive. Shared event IDs must describe the
// same event. Optional observations can become available in a later record;
// the returned events merge them across the compatible ends.
func (p *projection) compatibleEnds(ends []endRecord) ([]endRecord, map[int64]recorder.ExecutionHistoryEvent, map[int64]string) {
	joinKeys := map[int64]string{}
	known := map[int64]recorder.ExecutionHistoryEvent{}
	out := ends[:0]
	for _, end := range ends {
		if slices.ContainsFunc(*end.record.History, func(event recorder.ExecutionHistoryEvent) bool {
			old, ok := known[event.ID]
			return ok && (old.Type != event.Type || *old.Previous != *event.Previous ||
				conflictText(old.State, event.State) || conflictText(old.Reviewer, event.Reviewer) ||
				conflictText(old.Error, event.Error) || conflictText(old.TaskARN, event.TaskARN) ||
				conflictText(old.ResultSHA256, event.ResultSHA256) || differentTimes(old.Time, event.Time) ||
				old.Join != nil && event.Join != nil && (old.Join.Received != event.Join.Received || !slices.Equal(old.Join.Instances, event.Join.Instances)))
		}) {
			p.issue(end.key, invalid)
			continue
		}
		for _, event := range *end.record.History {
			old := known[event.ID]
			event.State = firstText(event.State, old.State)
			event.Reviewer = firstText(event.Reviewer, old.Reviewer)
			event.Error = firstText(event.Error, old.Error)
			event.TaskARN = firstText(event.TaskARN, old.TaskARN)
			event.ResultSHA256 = firstText(event.ResultSHA256, old.ResultSHA256)
			event.Time = first(event.Time, old.Time)
			if event.Join != nil {
				joinKeys[event.ID] = end.key
			} else {
				event.Join = old.Join
			}
			event.Unavailable = mergedUnavailable(event, old)
			known[event.ID] = event
		}
		out = append(out, end)
	}
	return out, known, joinKeys
}

func conflictText(a, b string) bool { return a != "" && b != "" && a != b }

// mergedUnavailable keeps every reason either record gave, the later record's
// first, except for a field the merged event now has.
func mergedUnavailable(event, old recorder.ExecutionHistoryEvent) map[string]string {
	reasons := maps.Clone(old.Unavailable)
	if reasons == nil {
		reasons = map[string]string{}
	}
	maps.Copy(reasons, event.Unavailable)
	for field, known := range map[string]bool{"time": event.Time != nil, "state": event.State != "", "reviewer": event.Reviewer != "",
		"error": event.Error != "", "task_arn": event.TaskARN != "", "committed_result_sha256": event.ResultSHA256 != "", "join_results": event.Join != nil} {
		if known {
			delete(reasons, field)
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	return reasons
}

func mergeHistoryLaunch(p *projection, old, current *launch, key string) {
	if old.slot != current.slot || old.execution != current.execution || old.kind != current.kind ||
		old.terminal.ID != 0 && current.terminal.ID != 0 && old.terminal.ID != current.terminal.ID {
		p.issue(key, invalid)
		old.task, old.taskReason = "", invalid
		old.terminal = recorder.ExecutionHistoryEvent{}
		return
	}
	if old.task != "" && current.task != "" && old.task != current.task || current.taskReason == invalid {
		p.issue(key, invalid)
		old.task, old.taskReason = "", invalid
	} else if old.task == "" && current.task != "" && old.taskReason != invalid {
		old.task, old.taskReason = current.task, ""
	}
	if old.terminal.ID == 0 {
		old.terminal = current.terminal
	}
	if old.submitted.ID == 0 {
		old.submitted = current.submitted
	}
	old.endKeys = append(old.endKeys, key)
}

func (p *projection) classify(x *execution) {
	injected := fixtureInput(x.input)
	switch x.machine {
	case invalid:
		return
	case "ReviewMachine":
		if injected {
			for _, end := range x.ends {
				p.issue(end.key, invalid)
			}
			x.machine = invalid
			return
		}
	case "FixtureMachine", "ResumeCanaryMachine":
		injected = true
	default:
		// A stored injection proves fixture work. Without it, the deployed
		// machine's states distinguish a live run from an unclassified one.
		if !injected {
			return
		}
	}
	x.fixture = &injected
}

func (p *projection) probeEndTasks(x *execution, end endRecord) {
	e := end.record
	for _, task := range *e.Tasks {
		if task.TaskARN != nil {
			p.stop(*task.TaskARN, e.ExecutionARN, end.key)
		}
	}

	for _, event := range *e.History {
		if event.TaskARN != "" {
			p.stop(event.TaskARN, e.ExecutionARN, end.key)
		}
	}
}

func taskBelongs(task, execution string) bool {
	prefix, _, ok := strings.Cut(execution, ":execution:")
	if !ok || task == "" || logctx.ECSTaskARN(task) != task ||
		!strings.HasPrefix(task, strings.Replace(prefix, ":states:", ":ecs:", 1)+":task/") {
		return false
	}
	id := task[strings.LastIndexByte(task, '/')+1:]
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil
}

func (p *projection) timing(g int64, step *slot, key, kind string, start, end *time.Time, elapsed *int64, startReason, endReason, evidence string, sources ...string) {
	if start != nil && (start.IsZero() || end != nil && end.Before(*start)) || end != nil && end.IsZero() || elapsed != nil && *elapsed < 0 {
		p.issue(evidence, invalid)
		return
	}
	r := newRow(map[string]any{"run_id": p.run, "generation": g, "timing_key": key, "kind": kind, "scope": "execution"})
	r.mark(layout, "step_folder launch_ordinal elapsed_ms")
	r.mark(orLayout(startReason), "started_at")
	r.mark(orLayout(endReason), "ended_at")
	fact(r, "started_at", start, "")
	fact(r, "ended_at", end, "")
	if elapsed != nil {
		r.set("elapsed_ms", *elapsed)
	} else if start != nil && end != nil {
		r.set("elapsed_ms", end.Sub(*start).Milliseconds())
	} else if start == nil && startReason != "" {
		r.mark(startReason, "elapsed_ms")
	} else if endReason != "" {
		r.mark(endReason, "elapsed_ms")
	}
	if step != nil {
		r.set("scope", "step")
		r.set("step_folder", step.folder)
		r.set("launch_ordinal", step.ordinal)
	}
	p.sourceFor(r, evidence)
	p.sourceFor(r, sources...)
	p.add("timing", r)
}

func spanKey(kind string, id slot) string {
	return fmt.Sprintf("%s/%s/%d", kind, id.folder, id.ordinal)
}

func fixtureInput(input *cloudstage.PrepareRequest) bool {
	return input != nil && slices.ContainsFunc(input.Providers, func(work cloudstage.ProviderWork) bool {
		return work.ProductOutcome != ""
	})
}

func (p *projection) joinRosterAgrees(x *execution, instances []reviewrecord.JoinInstance) bool {
	if x.input != nil {
		return slices.EqualFunc(instances, x.input.Providers, func(i reviewrecord.JoinInstance, work cloudstage.ProviderWork) bool {
			return i.ReviewerID == work.ReviewerKey() && i.Provider == work.Provider && i.AttemptID == work.ProviderAttemptID
		})
	}
	if p.manifestReason != "" || len(instances) == 0 {
		return false
	}
	// Like the input validators, reviewers and attempts are each unique.
	reviewers, attempts := map[string]bool{}, map[string]bool{}
	for _, i := range instances {
		if reviewers[i.ReviewerID] || attempts[i.AttemptID] || !artifacts.ValidID(i.AttemptID) || !p.inRoster(i.ReviewerID, i.Provider) {
			return false
		}
		reviewers[i.ReviewerID], attempts[i.AttemptID] = true, true
	}
	return true
}

type joinProjection struct {
	Decision string `json:"decision"`
	Expected int    `json:"expected_count"`
	reviewrecord.JoinResults
}

func (p *projection) projectJoin(x *execution, r *row) {
	event, key := x.gateEvent, x.gateJoinKey
	if reason := event.Unavailable["join_results"]; reason != "" && reason != "not_reported" {
		r.mark(reason, "gate_join")
		return
	}
	if event.Join != nil {
		if !p.joinRosterAgrees(x, event.Join.Instances) {
			r.mark(invalid, "gate_join")
			p.issue(key, invalid)
			return
		}
		r.set("gate_join", joinProjection{reviewrecord.JoinDecision(event.State), len(event.Join.Instances), *event.Join})
		p.sourceFor(r, key)
		return
	}
	switch {
	case event.ID != 0:
		r.mark(missing, "gate_join")
	case x.rejectedEnds && x.endReason != "":
		r.mark(x.endReason, "gate_join")
	case len(x.ends) != 0 && len(x.segmentGaps) == 0 && !x.rejectedEnds:
		r.mark("not_applicable", "gate_join")
	default:
		r.mark(missing, "gate_join")
	}
}
