// Package logbudget defines the review log budget used by offline boundary tests.
package logbudget

import (
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// $1 / 10,000 reviews at $0.50 per decimal GB for ingestion plus
// 3 x $0.03 per GB-month for 90 days of storage gives 169,491 bytes/review.
// Round down, with no credit for compression, free tiers or volume pricing.
const Limit = 169_000

const (
	// PlatformBytes reserves warm/cold Lambda runtime records per invocation.
	// This is unconfirmed until measured on an installation.
	PlatformBytes = 1_500
	// EventBytes is PutLogEvents request overhead per record. Its applicability
	// to billed ingestion is unconfirmed. Never add it to IncomingBytes.
	EventBytes = 26
	// HeartbeatInterval and ResourceInterval are the production heartbeat
	// ticker and task resource summary periods. Tests in cmd/reviewer and
	// internal/telemetry fail when production uses another period.
	HeartbeatInterval = time.Minute
	ResourceInterval  = 5 * time.Minute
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
	WebhookAccepted Unit = "webhook accepted"
	WebhookIgnored  Unit = "webhook ignored"
	WebhookReplay   Unit = "webhook redelivery"
	Admission       Unit = "admission"
	PrepareLambda   Unit = "preparation Lambda"
	PrepareCapacity Unit = "preparation Lambda capacity failure"
	PrepareTask     Unit = "preparation ECS fallback"
	Review          Unit = "native review"
	Extract         Unit = "extraction"
	ExtractFailed   Unit = "failed extraction"
	Group           Unit = "grouping"
	GroupFailed     Unit = "grouping cut off by deadline"
	FinalizeStage   Unit = "finalization stage"
	FinalizeRun     Unit = "publication and history"
	TaskCommand     Unit = "stage command and stdout"
	Heartbeat       Unit = "heartbeat"
	ResourceSample  Unit = "resource usage snapshot"
	Completion      Unit = "completion broker"
	Recorder        Unit = "recorder delivery"
	RecorderError   Unit = "recorder failed delivery"
	TaskStopped     Unit = "ordinary STOPPED"
	TaskKilled      Unit = "kill STOPPED"
	KillReplay      Unit = "kill STOPPED redelivery"
	StopRequest     Unit = "stop request"
	Report          Unit = "report"
	Join            Unit = "join report"
	Queue           Unit = "status queue delivery"
	QueueFailed     Unit = "failed status callback"
	QueueReplay     Unit = "status callback redelivery"
	ExtractStatus   Unit = "extraction status"
	ExtractRetry    Unit = "extraction launch retry"
	Reconcile       Unit = "reviewer launch reconciliation"
	Retry           Unit = "dependency retry"
	Wake            Unit = "review-caused lifecycle wake"
)

// Allocation includes the event reserve. Interim caps are temporary regressions
// ceilings for measured paths whose existing output cannot fit the target.
type Allocation struct {
	Target   int
	Observed int
	Reason   string
	Lambda   bool
}

func (a Allocation) Cap() int {
	// Allow up to 1% (rounded up) for variable elapsed times and identifiers.
	return max(a.Target, a.Observed+(a.Observed+99)/100)
}

// Per-unit targets distribute the total after the Lambda reserve. In the
// hour case, heartbeats have the largest share. Diagnostics that can recur
// on every report or branch have smaller shares per invocation than one-off
// work such as preparation and normalization. The full-hour allocation
// for heartbeats is smaller than the current record envelope. The composition
// test reports the platform reserve at each case's modeled invocation count.
// Lambda marks a unit that is one invocation of its own. Report and Join run
// inside a status-queue delivery's invocation, which Queue carries.
// Interim caps start from repeated observed maxima with about 1% for jitter.
var allocations = map[Unit]Allocation{
	WebhookAccepted: {Target: 950, Observed: 12_009, Reason: "owner decision on delivery/operation logs (reference §10)", Lambda: true},
	WebhookIgnored:  {Target: 750, Observed: 1_603, Reason: "owner decision on ignored-delivery and operation logs (reference §10)", Lambda: true},
	WebhookReplay:   {Target: 950, Observed: 5_163, Reason: "owner decision on delivery/operation logs (reference §10)", Lambda: true},
	Admission:       {Target: 1_700, Observed: 15_400, Reason: "stage 2 admission timing record (reference §10)", Lambda: true},
	PrepareLambda:   {Target: 2_200, Observed: 14_050, Reason: "timing-object deduplication and stage 2 step timing (reference §10)", Lambda: true},
	PrepareCapacity: {Target: 2_200, Observed: 4_600, Reason: "stage 2 step timing for pre-store diagnostics (reference §10)", Lambda: true},
	PrepareTask:     {Target: 2_200, Observed: 5_330, Reason: "stage 2 step timing for pre-store diagnostics (reference §10)"},
	Review:          {Target: 1_000, Observed: 6_450, Reason: "stage 2 step timing for pre-store diagnostics (reference §10)"},
	Extract:         {Target: 850, Observed: 6_620, Reason: "stage 2 step timing and retained extraction diagnostics (reference §10)"},
	ExtractFailed:   {Target: 850, Observed: 13_600, Reason: "stage 2 step timing and retained extraction diagnostics (reference §10)"},
	Group:           {Target: 1_600, Observed: 4_400, Reason: "stage 2 step timing and retained grouping diagnostics (reference §10)"},
	GroupFailed:     {Target: 1_600, Observed: 14_000, Reason: "stage 2 step records replace the timing events logged after the diagnostic upload cutoff (reference §10)"},
	FinalizeStage:   {Target: 1_500, Observed: 6_200, Reason: "stage 2 step timing for the setup and database failure (reference §10)"},
	FinalizeRun:     {Target: 1_500, Observed: 2_100, Reason: "phase and decision records pending timing reductions"},
	TaskCommand:     {Target: 450, Observed: 1_040, Reason: "owner decision after measuring healthy ECS stdout and metadata availability"},
	Heartbeat:       {Target: 120, Observed: 469, Reason: "owner decision on heartbeat interval or allocation after AWS measurement (reference §7.6)"},
	ResourceSample:  {Target: 100, Observed: 1_140, Reason: "stage 2 CPU and memory step records (reference §10)"},
	Completion:      {Target: 100, Observed: 1_020, Reason: "phase and decision records pending timing reductions", Lambda: true},
	// Successful recorder invocations emit phase lines at INFO.
	Recorder: {Target: 100, Observed: 900, Reason: "phase and decision records pending timing reductions"},
	// An item error costs one app line. Budget the full platform reserve
	// for a failed delivery in case of WARN-level Lambda failures.
	RecorderError: {Target: 2 * 768, Lambda: true}, // Item Error and possible writer cleanup Error.
	TaskStopped:   {Target: 100, Observed: 930, Reason: "phase and decision records pending timing reductions", Lambda: true},
	TaskKilled:    {Target: 600, Observed: 1_350, Reason: "phase and decision records pending timing reductions", Lambda: true},
	KillReplay:    {Target: 600, Observed: 1_880, Reason: "owner decision on the upload reconciliation record a redelivered receipt writes", Lambda: true},
	StopRequest:   {Target: 500},
	Report:        {Target: 350, Observed: 9_370, Reason: "owner decision on report spans and retained diagnostics (reference §10)"},
	Join:          {Target: 2_200, Observed: 7_990, Reason: "owner decision on report spans and deduplication of retained join (reference §10)"},
	Queue:         {Target: 100, Observed: 400, Reason: "phase and decision records pending timing reductions", Lambda: true},
	QueueFailed:   {Target: 750, Observed: 1_480, Reason: "owner decision on logging an AWS failure only where it is handled (reference question 9)", Lambda: true},
	QueueReplay:   {Target: 150, Observed: 750, Reason: "phase and decision records pending timing reductions", Lambda: true},
	ExtractStatus: {Target: 400, Observed: 5_000, Reason: "owner decision on report spans and retained branch diagnostics (reference §10)", Lambda: true},
	ExtractRetry:  {Target: 700, Observed: 3_500, Reason: "owner decision on report spans (reference §10)", Lambda: true},
	Reconcile:     {Target: 1_300, Observed: 3_400, Reason: "phase and decision records pending timing reductions", Lambda: true},
	Retry:         {Target: 900},
	Wake:          {Target: 350, Observed: 720, Reason: "phase and decision records pending timing reductions", Lambda: true},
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

// Periodic counts include a tick exactly on the modeled boundary. A real
// handler can finish before the tick is delivered, so verify this in AWS.
func (w Workload) Counts() map[Unit]int {
	counts := make(map[Unit]int, len(w.Units))
	for unit, n := range w.Units {
		counts[unit] = n
	}
	for _, task := range w.Tasks {
		counts[task.Stage] += task.Count
		counts[Heartbeat] += task.Count * (1 + int(task.Duration/HeartbeatInterval))
		counts[ResourceSample] += task.Count * int(task.Duration/ResourceInterval)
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
// deliveries, extraction status calls, completions and task starts follow the
// live review workflow in infrastructure/lib/stack.ts: every report state the
// execution reaches (preparation, one provider report per branch, the join,
// normalized and complete) and every RUNNING and terminal refresh is one
// status-queue delivery and, at batch size 1, one invocation; each branch that
// extracts calls the extraction status function once; the completion broker
// serves review, extraction and grouping tasks, not finalization or
// preparation; every ECS task's STOPPED event invokes the STOPPED writer once,
// review, extraction and grouping through the evidence rules (which store a
// receipt) and preparation and finalization through the log-only rule for the
// reported machines (which stores none). An ordinary stop writes invocation and, for trusted evidence families,
// receipt commit phases. Assumptions only an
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
	// four 2-minute reviewers and four 1-minute extractions are parallel.
	normal := func(name string, elapsed, preparationEnd, start time.Duration) Workload {
		tasks := 2*r + 2                     // reviews, extractions, grouping, finalization
		reports := 1 + r + 1 + 1 + tasks + 1 // prepared, providers, normalized, complete, RUNNING, terminal
		return Workload{name, elapsed, preparationEnd, []TaskGroup{
			{Review, r, start, 2 * time.Minute, false},
			{Extract, r, start + 2*time.Minute, time.Minute, false},
			{Group, 1, start + 4*time.Minute, 4 * time.Minute, false},
			{FinalizeStage, 1, start + 8*time.Minute, time.Minute, false},
		}, review(map[Unit]int{
			Report: reports, Queue: reports + 1, ExtractStatus: r,
			Completion: tasks - 1, TaskStopped: tasks, Wake: tasks + 1 + 2,
			FinalizeRun: 1,
		})}
	}
	typical := normal("normal", 12*time.Minute+30*time.Second, 3*time.Minute, 3*time.Minute)

	// The full hour has one clock: 10 minutes for admission and preparation,
	// 28 for reviews, then extractions and grouping. Grouping gets a minute
	// of native time before the reserve. Charge the whole shutdown window,
	// a broker invocation, and the stop/kill records possible if it overruns.
	// The grouping boundary test measures both a timeout at the native cutoff
	// and one that reaches the hard deadline and logs the late timing events.
	// A shutdown that ends at the cutoff lets the workflow report the
	// normalized result and run finalization in the rest of the reserve;
	// charge those too, with finalization at its two-minute work limit.
	groupStart := time.Hour - CompletionReserve - time.Minute
	tasks := 2*r + 2                     // reviews, extractions, grouping, finalization
	reports := 1 + r + 1 + 1 + tasks + 1 // prepared, providers, normalized, complete, RUNNING, terminal
	hour := Workload{"slow / full hour", time.Hour, 10 * time.Minute, []TaskGroup{
		{Review, r, 10 * time.Minute, 28 * time.Minute, false},
		{Extract, r, 38 * time.Minute, groupStart - 38*time.Minute, false},
		{GroupFailed, 1, groupStart, time.Hour - groupStart, false},
		{FinalizeStage, 1, time.Hour - 2*time.Minute, 2 * time.Minute, false},
	}, review(map[Unit]int{
		Report: reports, Queue: reports + 1, ExtractStatus: r,
		Completion: tasks - 1, TaskStopped: tasks - 1, TaskKilled: 1, StopRequest: 2,
		Wake: tasks + 1 + 2, FinalizeRun: 1,
	})}

	// One review launch and one extraction launch fail before their containers
	// start: neither reaches RUNNING, a completion or a report, and a
	// TaskFailedToStart receipt writes no kill record. The review failure is
	// reconciled once and the extraction failure probed once, each allowing a
	// retry. One status delivery's callback fails; its redelivery replays only
	// the callback. Five dependency operations are retried once each.
	retrying := normal("retrying", 20*time.Minute, 3*time.Minute, 9*time.Minute)
	retrying.Units[Reconcile], retrying.Units[ExtractRetry] = 1, 1
	retrying.Units[TaskStopped] += 2
	retrying.Units[Wake] += 2
	retrying.Units[Retry] = 5
	// One recorder PUT fails before the successful delivery already counted.
	retrying.Units[RecorderError] = 1
	retrying.Units[Queue]-- // that delivery is charged as QueueFailed
	retrying.Units[QueueFailed], retrying.Units[QueueReplay] = 1, 1

	// An out-of-memory kill ends one reviewer, whose STOPPED event is
	// redelivered to both receipt targets; the redelivery finds its receipt
	// already stored. Its launch reconciliation finds it unreconciled; its
	// branch still sends a provider report but skips extraction. One sibling
	// extraction fails to store its result and exits non-zero, so its retry
	// probe refuses a retry before the branch reports. The command calls the
	// completion root only when the stage returns no error
	// (cmd/reviewer runCloudStage), so neither failed task completes. The
	// blocked join fails the execution before grouping.
	tasks = 2*r - 1
	reports = 1 + r + tasks + 1 // prepared, providers, RUNNING, terminal
	failed := Workload{"failing", 25 * time.Minute, 3 * time.Minute, []TaskGroup{
		{Review, r - 1, 3 * time.Minute, 2 * time.Minute, false},
		{Review, 1, 3 * time.Minute, 12 * time.Minute, true},
		{Extract, r - 2, 5 * time.Minute, time.Minute, false},
		{ExtractFailed, 1, 5 * time.Minute, time.Minute, false},
	}, review(map[Unit]int{
		Report: reports, Queue: reports + 1, ExtractStatus: r - 1, ExtractRetry: 1,
		Completion: tasks - 2, TaskStopped: tasks - 1, TaskKilled: 1, KillReplay: 1,
		Wake: tasks + 1 + 1 + 2, Reconcile: 1, Retry: 2,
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
