package reviewindex

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

type legacyExecution struct {
	join          *joinProjection
	joinTime      *time.Time
	joinKey       string
	historyReason string
	historyKeys   []string
	started       *time.Time
	stopped       *time.Time
	status        string
	arn           string
	joinKeys      []string
	joinConflict  bool
	joinInvalid   bool
	joinReached   bool
	// joinBlocked means a join is stored for the generation but none
	// verified and agreed, so no launch can be bound to an execution.
	joinBlocked bool
}

func (p *projection) manifestV1() bool {
	return p.manifestReason == "" && p.manifest.Manifest.SchemaVersion == oldRunVersion
}

func fixtureInput(input *cloudstage.PrepareRequest) bool {
	return input != nil && slices.ContainsFunc(input.Providers, func(work cloudstage.ProviderWork) bool {
		return work.ProductOutcome != ""
	})
}

func (x *execution) usesLegacyEvidence() bool {
	return x.preRecorder && len(x.ends) == 0 && !x.rejectedEnds
}

// verifyLayout decides per generation. A verified deployment proves the
// layout either way; without one, a v1 run manifest or an unpinned
// non-fixture input proves a pre-recorder generation.
func (p *projection) verifyLayout(x *execution) {
	x.preRecorder = p.manifestV1()
	if x.input == nil {
		return
	}
	ref := x.input.Deployment
	if ref == nil {
		x.preRecorder = x.preRecorder || !fixtureInput(x.input)
		return
	}
	key, _ := deployment.Key(*ref) // The input decoder verified the pin.
	x.deploymentKey = key
	body, reason := p.linkedRecord(key, ref.SizeBytes, ref.SHA256, artifacts.MaxManifestBytes)
	if reason != "" {
		x.deploymentReason = reason
		return
	}
	var declared int
	if json.Unmarshal(fields(body)["schema_version"], &declared) != nil || declared < 1 {
		x.deploymentReason = p.reject(key, invalid)
		return
	}
	if declared != 1 {
		x.deploymentReason = p.reject(key, unknown)
		return
	}
	snapshot, ok := decodeDeployment(body)
	if !ok {
		x.deploymentReason = p.reject(key, invalid)
		return
	}
	_, x.recorderDeployment = snapshot.Functions["recorder"]
	x.preRecorder = !x.recorderDeployment
}

func (p *projection) layoutSources(r *row, x *execution) {
	switch {
	case !x.preRecorder:
	case x.deploymentKey != "" && x.deploymentReason == "":
		p.sourceFor(r, x.inputSources...)
		p.sourceFor(r, x.deploymentKey)
	case p.manifestV1():
		p.sourceFor(r, p.key("run-manifest.json"))
	default:
		p.sourceFor(r, x.inputSources...)
	}
}

func statusRecord(rel string) string {
	rest, ok := strings.CutPrefix(rel, "status/")
	if !ok {
		return ""
	}
	kind, name, ok := strings.Cut(rest, "/")
	if ok && (kind == "history" || kind == "join") && !strings.Contains(name, "/") && strings.HasSuffix(name, ".json") {
		return kind
	}
	return ""
}

// collectStatusRecord lists a history or join record. Like other reporter
// traces it is read only when a generation uses legacy evidence.
func (p *projection) collectStatusRecord(kind, key string) {
	if p.source.unsafe[key] {
		p.objects[key] = object{reason: invalid}
		p.issue(key, invalid)
	}
	if kind == "history" {
		p.historyKeys = append(p.historyKeys, key)
	} else {
		p.joinKeys = append(p.joinKeys, key)
	}
}

// usableStatusRecord reports whether a listed record can be read, naming a
// bad key the first time it is used.
func (p *projection) usableStatusRecord(key string) bool {
	if _, known := p.objects[key]; known {
		return p.objects[key].reason == ""
	}
	name := key[strings.LastIndexByte(key, '/')+1:]
	if !artifacts.ValidID(strings.TrimSuffix(name, ".json")) {
		p.objects[key] = object{reason: invalid}
		p.issue(key, invalid)
		return false
	}
	return true
}

type historyEventV1 struct {
	ID       int64                  `json:"id"`
	Previous *int64                 `json:"previous"`
	Type     types.HistoryEventType `json:"type"`
	Time     *time.Time             `json:"time"`
	State    string                 `json:"state,omitempty"`
}

type legacyEvent struct {
	historyEventV1
	Reviewer string `json:"reviewer,omitempty"`
}

type historySnapshot[E any] struct {
	Version string `json:"version"`
	Events  []E    `json:"events"`
}

// Legacy snapshots represent unreported clocks with explicit JSON nulls.
func decodeLegacyJSON(body []byte, dest any) bool {
	if !utf8.Valid(body) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dest) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
}

func decodeHistory(body []byte) ([]legacyEvent, string) {
	if version(body, "version", "workflow-timing.v1") == "" {
		var snapshot historySnapshot[historyEventV1]
		if !decodeLegacyJSON(body, &snapshot) || snapshot.Events == nil {
			return nil, invalid
		}
		events := make([]legacyEvent, len(snapshot.Events))
		for i, event := range snapshot.Events {
			events[i].historyEventV1 = event
		}
		return events, ""
	}
	if reason := version(body, "version", "workflow-timing.v2"); reason != "" {
		return nil, reason
	}
	var snapshot historySnapshot[legacyEvent]
	if !decodeLegacyJSON(body, &snapshot) || snapshot.Events == nil {
		return nil, invalid
	}
	return snapshot.Events, ""
}

// mergeEvent combines two snapshots of one event. Writers differ in what they
// recorded (the first v1 writer kept no state names, and no v1 writer kept the
// reviewer), so a member only one snapshot recorded is kept, and only two
// recorded values that differ disagree.
func mergeEvent(a, b legacyEvent) (legacyEvent, bool) {
	if *a.Previous != *b.Previous || a.Type != b.Type || conflictText(a.State, b.State) ||
		conflictText(a.Reviewer, b.Reviewer) || differentTimes(a.Time, b.Time) {
		return a, false
	}
	a.State, a.Reviewer, a.Time = firstText(a.State, b.State), firstText(a.Reviewer, b.Reviewer), first(a.Time, b.Time)
	return a, true
}

// namesState reports whether the history writers could give an event a
// state name: they took it only from state-entered or state-exited details.
func namesState(kind types.HistoryEventType) bool {
	return strings.HasSuffix(string(kind), "StateEntered") || strings.HasSuffix(string(kind), "StateExited")
}

func legacyTerminal(kind types.HistoryEventType) string {
	switch kind {
	case types.HistoryEventTypeExecutionSucceeded:
		return string(types.ExecutionStatusSucceeded)
	case types.HistoryEventTypeExecutionFailed:
		return string(types.ExecutionStatusFailed)
	case types.HistoryEventTypeExecutionAborted:
		return string(types.ExecutionStatusAborted)
	case types.HistoryEventTypeExecutionTimedOut:
		return string(types.ExecutionStatusTimedOut)
	}
	return ""
}

func (p *projection) historyIssue(reason, detail string) string {
	key := p.key("status/history")
	p.objects[key] = object{reason: reason}
	p.issues = append(p.issues, Issue{RunID: p.run, Key: key, Reason: reason, Detail: detail})
	return reason
}

func (p *projection) mergeLegacyHistory(x *execution) string {
	events := map[int64]legacyEvent{}
	kinds := types.HistoryEventType("").Values()
	for _, key := range p.historyKeys {
		if !p.usableStatusRecord(key) {
			return p.historyIssue(firstText(p.objects[key].reason, invalid), "unusable history snapshot")
		}
		body, reason := p.record(key, recorder.MaxExecutionEndBytes)
		var snapshot []legacyEvent
		if reason == "" {
			snapshot, reason = decodeHistory(body)
		}
		if reason != "" {
			p.issue(key, reason)
			return p.historyIssue(reason, "unusable history snapshot")
		}
		seen := map[int64]bool{}
		for _, event := range snapshot {
			if event.ID < 1 || event.Previous == nil || *event.Previous < 0 || *event.Previous >= event.ID ||
				seen[event.ID] || !slices.Contains(kinds, event.Type) || containsNUL(event.State, event.Reviewer) ||
				event.State != "" && !namesState(event.Type) ||
				event.Time != nil && event.Time.IsZero() {
				p.issue(key, invalid)
				return p.historyIssue(invalid, "invalid history event")
			}
			seen[event.ID] = true
			if prior, ok := events[event.ID]; ok {
				if event, ok = mergeEvent(prior, event); !ok {
					p.issues = append(p.issues, Issue{RunID: p.run, Key: key, Reason: invalid, EventIDs: []int64{event.ID}})
					return p.historyIssue(invalid, "history snapshots disagree")
				}
			}
			events[event.ID] = event
		}
	}

	ids := slices.Sorted(maps.Keys(events))
	if len(ids) == 0 || events[1].Type != types.HistoryEventTypeExecutionStarted {
		return p.historyIssue(invalid, "history does not start with ExecutionStarted")
	}
	for i, id := range ids {
		if id != int64(i+1) || id != 1 && events[id].Type == types.HistoryEventTypeExecutionStarted {
			return p.historyIssue(invalid, "history is not contiguous from event 1")
		}
	}
	machine, status := "", ""
	joinReached := false
	start := events[1].Time
	var stop, boundary *time.Time
	last := ids[len(ids)-1]
	for _, id := range ids {
		event := events[id]
		if isGateEvent(string(event.Type), event.State) {
			joinReached = true
		}
		if name, _ := machineState(event.State); name != "" {
			if machine != "" && machine != name {
				machine = invalid
			} else {
				machine = name
			}
		}
		// Only a redrive may follow a terminal event, and only a failed,
		// aborted or timed-out execution is redriven; the last segment holds
		// the current outcome.
		terminal := legacyTerminal(event.Type)
		if terminal != "" && id != last && events[id+1].Type != types.HistoryEventTypeExecutionRedriven {
			return p.historyIssue(invalid, "history has an invalid terminal event")
		}
		redriven := event.Type == types.HistoryEventTypeExecutionRedriven
		if redriven && !slices.Contains([]string{"FAILED", "ABORTED", "TIMED_OUT"}, legacyTerminal(events[id-1].Type)) {
			return p.historyIssue(invalid, "history has a redrive that does not follow a failed, aborted or timed-out end")
		}
		// Known start, end and redrive clocks run forward; unreported ones
		// are skipped.
		if (id == 1 || terminal != "" || redriven) && event.Time != nil {
			if boundary != nil && event.Time.Before(*boundary) {
				return p.historyIssue(invalid, "history start, end and redrive times are out of order")
			}
			boundary = event.Time
		}
	}
	if machine == invalid {
		return p.historyIssue(invalid, "history names more than one machine")
	}
	if terminal := legacyTerminal(events[last].Type); terminal != "" {
		status, stop = terminal, events[last].Time
	}
	priorMachine, priorFixture := x.machine, x.fixture
	x.machine, x.fixture = machine, nil
	p.classify(x)
	if x.machine == invalid {
		x.machine, x.fixture = priorMachine, priorFixture
		return p.historyIssue(invalid, "history machine conflicts with other execution evidence")
	}
	x.legacy.historyKeys, x.legacy.joinReached = p.historyKeys, joinReached
	x.legacy.started, x.legacy.stopped, x.legacy.status = start, stop, status
	return ""
}

func predatesHistory(attempts map[string]*attempt) bool {
	for _, a := range attempts {
		if a.reason == "" && (a.provider != nil && a.provider.SchemaVersion == providerV1 ||
			a.consolidate != nil && a.consolidate.SchemaVersion == normalizationV5) {
			return true
		}
	}
	return false
}

// readLegacyExecutions reads history and join records only for generations
// that use legacy evidence. A generation whose history was used but holds no
// terminal event has its status and stop time not recorded in that layout.
func (p *projection) readLegacyExecutions(generations []int64, attempts map[string]*attempt) {
	var wanted []*execution
	for _, g := range generations {
		if x := p.generations[g]; x.usesLegacyEvidence() {
			wanted = append(wanted, x)
		}
	}
	p.readLegacyJoins(generations)
	if len(wanted) == 0 {
		return
	}
	// No release stored a history for a review rejected at admission.
	rejected := p.admission.outcome != "" && p.admission.outcome != "accepted"
	reason := layout
	switch {
	case len(p.historyKeys) == 0 && !predatesHistory(attempts) && !rejected:
		reason = p.historyIssue(missing, "no workflow history is stored")
	case len(p.historyKeys) == 0:
	case len(generations) > 1:
		reason = p.historyIssue(ambiguous, "history cannot be assigned across multiple generations")
	default:
		reason = firstText(p.mergeLegacyHistory(wanted[0]), layout)
	}
	for _, x := range wanted {
		x.legacy.historyReason = reason
	}
}

type joinIdentity struct {
	Version   string          `json:"version"`
	Execution string          `json:"execution_arn"`
	RunID     string          `json:"run_id"`
	Bucket    string          `json:"bucket"`
	Time      *time.Time      `json:"time"`
	RequestID string          `json:"lambda_request_id,omitempty"`
	Decision  string          `json:"decision"`
	Expected  int             `json:"expected_count"`
	Received  int             `json:"received_count"`
	Instances json.RawMessage `json:"instances"`
}

func (j joinIdentity) results() (reviewrecord.JoinResults, bool) {
	result := reviewrecord.JoinResults{Received: j.Received}
	if j.Version == "review-join.v2" {
		if json.Unmarshal(j.Instances, &result.Instances) != nil {
			return reviewrecord.JoinResults{}, false
		}
		return result, result.Valid()
	}

	var instances []struct {
		ReviewerID string `json:"reviewer_id"`
		Provider   string `json:"provider"`
		AttemptID  string `json:"attempt_id"`
		Outcome    string `json:"outcome"`
	}
	if json.Unmarshal(j.Instances, &instances) != nil || instances == nil {
		return reviewrecord.JoinResults{}, false
	}
	result.Instances = make([]reviewrecord.JoinInstance, len(instances))
	valid := j.Received >= 0
	for i, instance := range instances {
		result.Instances[i] = reviewrecord.JoinInstance{ReviewerID: instance.ReviewerID, Provider: instance.Provider,
			AttemptID: instance.AttemptID, Reconciliation: instance.Outcome}
		if i >= j.Received {
			valid = valid && instance.Outcome == "missing"
		} else {
			valid = valid && (instance.Outcome == "recorded" || instance.Outcome == "unreconciled" || instance.Outcome == "invalid")
		}
	}
	return result, valid
}

// joinRosterAgrees checks the attempts a join records. Every join writer
// recorded one instance per selected provider of the input, in its order.
// Without a stored input only the verified manifest roster can confirm them.
func (p *projection) joinRosterAgrees(x *execution, instances []reviewrecord.JoinInstance) bool {
	if x.input != nil {
		return slices.EqualFunc(instances, x.input.Providers, func(i reviewrecord.JoinInstance, work cloudstage.ProviderWork) bool {
			return i.ReviewerID == work.ReviewerKey() && i.Provider == work.Provider && i.AttemptID == work.ProviderAttemptID
		})
	}
	if p.manifestReason != "" || len(instances) == 0 || p.manifestRoster != nil && len(instances) != len(p.manifestRoster) {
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

// needsLegacyJoin also covers recorder releases whose end record retained
// the gate path but left the branch verdicts in the status record.
func (x *execution) needsLegacyJoin() bool {
	if x.usesLegacyEvidence() {
		return true
	}
	event := x.gateEvent
	reason := event.Unavailable["join_results"]
	return reviewrecord.JoinDecision(event.State) != "" && event.Join == nil && (reason == "" || reason == "not_reported")
}

// readLegacyJoins takes each legacy generation's execution ARN from its
// verified, agreeing joins. A stored join that yields none blocks launch
// binding for its generation; one that cannot be routed blocks every
// legacy generation without an ARN.
func (p *projection) readLegacyJoins(generations []int64) {
	if !slices.ContainsFunc(generations, func(g int64) bool { return p.generations[g].needsLegacyJoin() }) {
		return
	}
	stored, unrouted := map[int64]bool{}, false
	for _, key := range p.joinKeys {
		if !p.usableStatusRecord(key) {
			unrouted = true
			continue
		}
		body, reason := p.record(key, artifacts.MaxManifestBytes)
		if reason == "" && version(body, "version", "review-join.v1") != "" {
			reason = version(body, "version", "review-join.v2")
		}
		if reason != "" {
			p.issue(key, reason)
			unrouted = true
			continue
		}
		var join joinIdentity
		if artifacts.DecodeRecord(body, &join) != nil || join.RunID != p.run || !executionARNPattern.MatchString(join.Execution) {
			p.issue(key, invalid)
			unrouted = true
			continue
		}
		index := slices.IndexFunc(generations, func(g int64) bool { return endName(join.Execution, p.run, g) })
		if index < 0 {
			p.issue(key, invalid)
			unrouted = true
			continue
		}
		g := generations[index]
		x := p.generations[g]
		if !x.needsLegacyJoin() || !x.usesLegacyEvidence() && x.ends[len(x.ends)-1].record.ExecutionARN != join.Execution {
			continue
		}
		stored[g] = true
		if x.input != nil && x.input.Bucket != join.Bucket {
			p.issue(key, invalid)
			continue
		}
		results, validResults := join.results()
		if results.Instances == nil || !p.joinRosterAgrees(x, results.Instances) {
			p.issue(key, invalid)
			continue
		}
		l := &x.legacy
		if l.joinConflict || l.arn != "" && l.arn != join.Execution {
			p.issue(key, ambiguous)
			l.joinConflict, l.arn, l.joinKeys = true, "", nil
			continue
		}
		l.arn = join.Execution
		l.joinKeys = append(l.joinKeys, key)
		if !validResults || join.Expected != len(results.Instances) || join.Time == nil ||
			(join.Decision != "passed" && join.Decision != "blocked" && join.Decision != "invalid") {
			p.issue(key, invalid)
			l.joinInvalid = true
			continue
		}
		if l.joinTime == nil || l.joinTime.Before(*join.Time) {
			l.join, l.joinTime, l.joinKey = &joinProjection{join.Decision, join.Expected, results}, join.Time, key
		}
	}
	for _, g := range generations {
		if x := p.generations[g]; x.usesLegacyEvidence() {
			x.legacy.joinBlocked = x.legacy.arn == "" && (stored[g] || unrouted)
		}
	}
}

func (p *projection) projectLegacyExecution(g int64, x *execution, r *row) {
	p.layoutSources(r, x)
	if x.rejectedEnds {
		return
	}
	l := x.legacy
	r.mark(layout, "execution_arn state_machine_arn error redrive_count record_complete")
	r.mark(l.historyReason, "started_at stopped_at status ran")
	r.text("execution_arn", l.arn)
	p.sourceFor(r, l.joinKeys...)
	if len(l.historyKeys) == 0 {
		return
	}
	r.set("ran", true)
	fact(r, "started_at", l.started, layout)
	r.text("status", l.status)
	stopReason := l.historyReason
	if l.status != "" {
		stopReason = layout
	}
	fact(r, "stopped_at", l.stopped, stopReason)
	p.sourceFor(r, l.historyKeys...)
	p.timing(g, nil, "execution", "execution", l.started, l.stopped, nil, layout, stopReason, l.historyKeys[0], rowKeys(r)...)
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
	if l := x.legacy; l.join != nil && !l.joinConflict {
		r.set("gate_join", l.join)
		p.sourceFor(r, l.joinKey)
		return
	}
	switch {
	case x.legacy.joinInvalid && !x.legacy.joinConflict:
		r.mark(invalid, "gate_join")
	case event.ID != 0 || x.legacy.joinReached:
		r.mark(missing, "gate_join")
	case x.usesLegacyEvidence() && len(x.legacy.joinKeys) == 0 && !x.legacy.joinBlocked:
		r.mark(layout, "gate_join")
	case x.rejectedEnds && x.endReason != "":
		r.mark(x.endReason, "gate_join")
	case len(x.ends) != 0 && len(x.segmentGaps) == 0 && !x.rejectedEnds:
		r.mark("not_applicable", "gate_join")
	default:
		r.mark(missing, "gate_join")
	}
}
