// Package logbudget defines the review log budget used by offline boundary tests.
package logbudget

import (
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// $1 / 10,000 reviews at $0.50 per decimal GB for ingestion plus
// 3 x $0.03 per GB-month for 90 days of storage gives 169,491 bytes/review.
// Round down, with no credit for compression, free tiers or volume pricing.
const (
	Limit = 169_000
	// ApplicationTarget leaves at least 33 KB for platform and workload variance.
	ApplicationTarget = 136_000
)

const (
	// PlatformBytes reserves warm/cold Lambda runtime records per invocation.
	// This is unconfirmed until measured on an installation.
	PlatformBytes = 1_500
	// EventBytes is PutLogEvents request overhead per record. Its applicability
	// to billed ingestion is unconfirmed. Never add it to IncomingBytes.
	EventBytes = 26

	PreparationLimit  = 12 * time.Minute
	CompletionReserve = reviewer.CompletionReserve
	// DiagnosticReserve is the existing cutoff for durable timing uploads.
	DiagnosticReserve = 16 * time.Second

	// Synthetic deployed-width identities for boundary tests.
	RequestID = "00000000-0000-4000-8000-000000000001"
	TaskARN   = "arn:aws:ecs:us-east-1:123456789012:task/MultiAgentReviewer-ReviewCluster-0123456789ab/0123456789abcdef0123456789abcdef"
	// WorkRoot is the stage containers' work directory (cloudstage.WorkRoot).
	WorkRoot = "/work"
)

type Unit string

const (
	WebhookAccepted   Unit = "webhook accepted"
	WebhookIgnored    Unit = "webhook ignored"
	WebhookReplay     Unit = "webhook redelivery"
	Admission         Unit = "admission"
	PrepareLambda     Unit = "preparation Lambda"
	PrepareCapacity   Unit = "preparation Lambda capacity failure"
	PrepareTask       Unit = "preparation ECS fallback"
	Review            Unit = "native review"
	Normalize         Unit = "normalization"
	NormalizeFailed   Unit = "failed normalization"
	Consolidate       Unit = "consolidation"
	ConsolidateFailed Unit = "consolidation cut off by deadline"
	PublishStage      Unit = "publish stage"
	PublishRun        Unit = "publication and history"
	TaskCommand       Unit = "stage command and stdout"
	ResourceSample    Unit = "final task resource summary"
	AgentHeartbeat    Unit = "agent heartbeat"

	Completion        Unit = "completion broker"
	Recorder          Unit = "recorder delivery"
	RecorderError     Unit = "recorder failed delivery"
	TaskStopped       Unit = "ordinary STOPPED"
	TaskKilled        Unit = "kill STOPPED"
	KillReplay        Unit = "kill STOPPED redelivery"
	StopRequest       Unit = "stop request"
	Report            Unit = "report"
	Join              Unit = "join report"
	Queue             Unit = "status queue delivery"
	QueueFailed       Unit = "failed status callback"
	QueueReplay       Unit = "status callback redelivery"
	NormalizeStatus   Unit = "normalization status"
	NormalizeRecorded Unit = "recorded normalization status"
	NormalizeRetry    Unit = "normalization launch retry"
	Reconcile         Unit = "reviewer launch reconciliation"

	Wake Unit = "review-caused lifecycle wake"
)

// Allocation includes the event reserve. Target is enforced by boundary tests
// at the installation's default level. Observed is the largest offline
// sample for the unit. Target adds about 10 percent for field-width variance.
type Allocation struct {
	Target   int
	Observed int
	Lambda   bool
}

var allocations = map[Unit]Allocation{
	WebhookAccepted:   {Target: 3_480, Observed: 3_155, Lambda: true},
	WebhookIgnored:    {Target: 1_240, Observed: 1_120, Lambda: true},
	WebhookReplay:     {Target: 2_470, Observed: 2_245, Lambda: true},
	Admission:         {Target: 1_680, Observed: 1_526, Lambda: true},
	PrepareLambda:     {Target: 1_610, Observed: 1_458, Lambda: true},
	PrepareCapacity:   {Target: 1_910, Observed: 1_729, Lambda: true},
	PrepareTask:       {Target: 1_050, Observed: 946},
	Review:            {Target: 1_960, Observed: 1_773},
	Normalize:         {Target: 1_550, Observed: 1_408},
	NormalizeFailed:   {Target: 3_760, Observed: 3_412},
	Consolidate:       {Target: 1_600, Observed: 1_452},
	ConsolidateFailed: {Target: 2_920, Observed: 2_646},
	PublishStage:      {Target: 11_750, Observed: 10_650},
	PublishRun:        {Target: 1_680, Observed: 1_524},
	TaskCommand:       {Target: 570, Observed: 510},
	ResourceSample:    {Target: 1_260, Observed: 1_137},
	AgentHeartbeat:    {Target: 650, Observed: 583},
	Completion:        {Target: 840, Observed: 763, Lambda: true},
	Recorder:          {Target: 910, Observed: 824, Lambda: true},
	RecorderError:     {Target: 2_050, Observed: 1_858, Lambda: true},
	TaskStopped:       {Target: 490, Observed: 439, Lambda: true},
	TaskKilled:        {Target: 1_000, Observed: 903, Lambda: true},
	KillReplay:        {Target: 940, Observed: 850, Lambda: true},
	StopRequest:       {Target: 350, Observed: 313},
	Report:            {Target: 1_250, Observed: 1_136},
	Join:              {Target: 1_790, Observed: 1_627},
	Queue:             {Target: 380, Observed: 342, Lambda: true},
	QueueFailed:       {Target: 1_520, Observed: 1_374, Lambda: true},
	QueueReplay:       {Target: 800, Observed: 720, Lambda: true},
	NormalizeStatus:   {Target: 2_330, Observed: 2_111, Lambda: true},
	NormalizeRecorded: {Target: 850, Observed: 743, Lambda: true},
	NormalizeRetry:    {Target: 380, Observed: 344, Lambda: true},
	Reconcile:         {Target: 2_960, Observed: 2_689, Lambda: true},
	Wake:              {Target: 800, Observed: 725, Lambda: true},
}

func Allowance(unit Unit) Allocation {
	a, ok := allocations[unit]
	if !ok {
		panic("no log budget for " + string(unit))
	}
	return a
}

// Workload models one original review, with parallel branches sharing one
// wall clock. Minutes below are task lifetimes per branch, including cleanup.
type Workload struct {
	Name           string
	Elapsed        time.Duration
	PreparationEnd time.Duration
	Tasks          []TaskGroup
	Units          map[Unit]int
}

// TaskGroup contains parallel copies of one stage with the same lifetime.
// Start is relative to the original execution's start.
type TaskGroup struct {
	Stage      Unit
	Count      int
	Start      time.Duration
	Duration   time.Duration
	HardKilled bool
}

func (g TaskGroup) End() time.Duration { return g.Start + g.Duration }

// Counts includes default-level application records and stage stdout.
func (w Workload) Counts() map[Unit]int {
	counts := make(map[Unit]int, len(w.Units))
	for unit, n := range w.Units {
		counts[unit] = n
	}
	for _, task := range w.Tasks {
		counts[task.Stage] += task.Count
		switch task.Stage {
		case Review, Normalize, NormalizeFailed, Consolidate, ConsolidateFailed:
			// Startup and minute ticks before the modeled task end.
			counts[AgentHeartbeat] += (1 + int((task.Duration-1)/time.Minute)) * task.Count
		}
		if !task.HardKilled {
			counts[TaskCommand] += task.Count
			counts[ResourceSample] += task.Count
		}
	}
	// Each STOPPED delivery and the execution's terminal event reaches
	// the recorder. A replay is another platform invocation.
	counts[Recorder] = counts[TaskStopped] + counts[TaskKilled] + counts[KillReplay] + 1
	return counts
}

// Workloads counts the units one original review causes. Reports, queue
// deliveries, normalization status calls, completions and task starts follow the
// live review workflow in infrastructure/lib/stack.ts: every report state the
// execution reaches (preparation, one provider report per branch, the join,
// normalized and complete) and every RUNNING and terminal refresh is one
// status-queue delivery and, at batch size 1, one invocation; each branch that
// extracts calls the normalization status function once; the completion broker
// serves review, normalization and consolidation tasks, not publication or
// preparation; every ECS task's STOPPED event invokes the STOPPED writer once,
// review, normalization and consolidation through the evidence rules (which store a
// receipt) and preparation and publication through the log-only rule for the
// reported machines (which stores none). The STOPPED writer logs the
// invocation start. The recorder logs the stop-report commit phase.
// Assumptions only an
// installation can confirm: one accepted, two ignored and one redelivered
// webhook delivery (reference §7.2); a lifecycle wake for every STOPPED
// delivery and the terminal execution plus two review-history database
// events; the task lifetimes below; and no delivery or invocation repeated
// beyond what a case names.
func Workloads(reviewers int) []Workload {
	r := reviewers
	review := func(units map[Unit]int) map[Unit]int {
		for unit, n := range map[Unit]int{
			WebhookAccepted: 1, WebhookIgnored: 2, WebhookReplay: 1,
			Admission: 1, PrepareLambda: 1, Join: 1,
		} {
			units[unit] += n
		}
		return units
	}
	// Reference normal wall time is about 12.5 minutes and task time about
	// 17 minutes. Choose integral-minute ticks within those observations;
	// four 2-minute reviewers and four 1-minute normalization results are parallel.
	// Healthy branches use the measured recorded-status path. PublishStage
	// already covers the logs from publish.Run within the stage invocation.
	normal := func(name string, elapsed, preparationEnd, start time.Duration) Workload {
		tasks := 2*r + 2                     // reviews, normalization results, consolidation, publication
		reports := 1 + r + 1 + 1 + tasks + 1 // prepared, providers, normalized, complete, RUNNING, terminal
		return Workload{name, elapsed, preparationEnd, []TaskGroup{
			{Review, r, start, 2 * time.Minute, false},
			{Normalize, r, start + 2*time.Minute, time.Minute, false},
			{Consolidate, 1, start + 4*time.Minute, 4 * time.Minute, false},
			{PublishStage, 1, start + 8*time.Minute, time.Minute, false},
		}, review(map[Unit]int{
			Report: reports, Queue: reports + 1, NormalizeRecorded: r,
			Completion: tasks - 1, TaskStopped: tasks, Wake: tasks + 1 + 2,
		})}
	}
	typical := normal("normal", 12*time.Minute+30*time.Second, 3*time.Minute, 3*time.Minute)

	// The full hour has one clock: 10 minutes for admission and preparation,
	// 28 for reviews, then normalization results and consolidation. Consolidation gets a minute
	// of native time before the reserve. Charge the whole shutdown window,
	// a broker invocation, and the stop/kill records possible if it overruns.
	// The consolidation boundary test measures both a timeout at the native cutoff
	// and one that reaches the hard deadline and logs the late timing events.
	// A shutdown that ends at the cutoff lets the workflow report the
	// normalized result and run publication in the rest of the reserve;
	// charge those too, with publication at its two-minute work limit.
	groupStart := time.Hour - CompletionReserve - time.Minute
	tasks := 2*r + 2                     // reviews, normalization results, consolidation, publication
	reports := 1 + r + 1 + 1 + tasks + 1 // prepared, providers, normalized, complete, RUNNING, terminal
	hour := Workload{"slow / full hour", time.Hour, 10 * time.Minute, []TaskGroup{
		{Review, r, 10 * time.Minute, 28 * time.Minute, false},
		{Normalize, r, 38 * time.Minute, groupStart - 38*time.Minute, false},
		{ConsolidateFailed, 1, groupStart, time.Hour - groupStart, false},
		{PublishStage, 1, time.Hour - 2*time.Minute, 2 * time.Minute, false},
	}, review(map[Unit]int{
		Report: reports, Queue: reports + 1, NormalizeStatus: r,
		Completion: tasks - 1, TaskStopped: tasks - 1, TaskKilled: 1, StopRequest: 2,
		Wake: tasks + 1 + 2,
	})}

	// One review launch and one normalization launch fail before their containers
	// start: neither reaches RUNNING, a completion or a report, and a
	// TaskFailedToStart receipt writes no kill record. The review failure is
	// reconciled once and the normalization failure probed once, each allowing a
	// retry. One status delivery's callback fails; its redelivery replays only
	// the callback. Recovered dependency attempts are Debug.
	retrying := normal("retrying", 20*time.Minute, 3*time.Minute, 9*time.Minute)
	retrying.Units[Reconcile], retrying.Units[NormalizeRetry] = 1, 1
	retrying.Units[TaskStopped] += 2
	retrying.Units[Wake] += 2
	// One recorder PUT fails before the successful delivery already counted.
	retrying.Units[RecorderError] = 1
	retrying.Units[Queue]-- // that delivery is charged as QueueFailed
	retrying.Units[QueueFailed], retrying.Units[QueueReplay] = 1, 1

	// An out-of-memory kill ends one reviewer, whose STOPPED event is
	// redelivered to both receipt targets; the redelivery finds its receipt
	// already stored. Its launch reconciliation finds it unreconciled; its
	// branch still sends a provider report but skips Normalize. One sibling
	// normalization fails to store its result and exits non-zero, so its retry
	// probe refuses a retry before the branch reports. The command calls the
	// completion root only when the stage returns no error
	// (cmd/reviewer runCloudStage), so neither failed task completes. The
	// blocked join fails the execution before Consolidate.
	tasks = 2*r - 1
	reports = 1 + r + tasks + 1 // prepared, providers, RUNNING, terminal
	failed := Workload{"failing", 25 * time.Minute, 3 * time.Minute, []TaskGroup{
		{Review, r - 1, 3 * time.Minute, 2 * time.Minute, false},
		{Review, 1, 3 * time.Minute, 12 * time.Minute, true},
		{Normalize, r - 2, 5 * time.Minute, time.Minute, false},
		{NormalizeFailed, 1, 5 * time.Minute, time.Minute, false},
	}, review(map[Unit]int{
		Report: reports, Queue: reports + 1, NormalizeStatus: r - 1, NormalizeRetry: 1,
		Completion: tasks - 2, TaskStopped: tasks - 1, TaskKilled: 1, KillReplay: 1,
		Wake: tasks + 1 + 1 + 2, Reconcile: 1,
	})}

	// Optional capacity fallback uses the original preparation window. It is
	// an alternative to a successful preparation Lambda, on a shorter clock
	// than the slow case above. Its ECS task adds a RUNNING refresh, one
	// log-only STOPPED writer invocation (no receipt) and a wake; preparation
	// uses .sync without the broker.
	fallback := normal("slow / preparation fallback", 30*time.Minute, 10*time.Minute, 10*time.Minute)
	fallback.Tasks = append(fallback.Tasks, TaskGroup{PrepareTask, 1, 2 * time.Minute, 8 * time.Minute, false})
	delete(fallback.Units, PrepareLambda)
	fallback.Units[PrepareCapacity] = 1
	for _, unit := range []Unit{TaskStopped, Wake, Queue, Report} {
		fallback.Units[unit]++
	}
	return []Workload{typical, hour, retrying, failed, fallback}
}
