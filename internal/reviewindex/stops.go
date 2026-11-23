package reviewindex

import (
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

const stopBytes = 16 << 10

type stopEvidence struct {
	full, receipt               *taskproof.StoppedV2
	fullKey, receiptKey, reason string
}

func taskCluster(task string) string {
	resource, clusterAndID, _ := strings.Cut(task, ":task/")
	cluster, _, _ := strings.Cut(clusterAndID, "/")
	return resource + ":cluster/" + cluster
}

// stop reads a task's stop evidence once. Only a generation on legacy
// evidence never had full reports, so only there is a missing one excused.
func (p *projection) stop(x *execution, task, execution, bindingKey string) stopEvidence {
	id := [2]string{task, execution}
	if existing, ok := p.stops[id]; ok {
		return existing
	}
	if !taskBelongs(task, execution) {
		p.issue(bindingKey, invalid)
		return stopEvidence{reason: invalid}
	}
	cluster := taskCluster(task)
	s := stopEvidence{fullKey: recorder.ReportKey(task), receiptKey: taskproof.Key(task)}
	body, reason := p.record(s.fullKey, stopBytes)
	if reason == "" {
		reason = version(body, "schema_version", recorder.StopReportSchema)
	}
	if reason == "" {
		r, err := recorder.DecodeStopReport(body, cluster, task, execution)
		if err != nil || containsNUL(r.Definition) {
			reason = invalid
		} else {
			s.full = &taskproof.StoppedV2{Definition: r.Definition, StopCode: r.StopCode, ExitCode: r.ExitCode,
				StoppedReason: r.StoppedReason, ContainerReason: r.ContainerReason, StoppedAt: &r.StoppedAt, CreatedAt: r.CreatedAt,
				StartedAt: r.StartedAt, PullStartedAt: r.PullStartedAt, PullStoppedAt: r.PullStoppedAt, StoppingAt: r.StoppingAt,
				Unavailable: r.Unavailable}
		}
	}
	s.reason = reason
	excused := x.usesLegacyEvidence()
	if reason != "" && (reason != missing || !excused) {
		p.pending[s.fullKey] = true
		p.issue(s.fullKey, reason)
	}
	body, reason = p.record(s.receiptKey, stopBytes)
	if reason == "" {
		if _, ok := fields(body)["schema_version"]; ok {
			reason = version(body, "schema_version", taskproof.StoppedV2Schema)
			if reason == "" {
				r, err := taskproof.DecodeStoppedV2(body, cluster, task, execution)
				if err != nil || containsNUL(r.Definition) {
					reason = invalid
				} else {
					s.receipt = &r
				}
			}
		} else {
			reason = version(body, "version", "ecs-stopped.v1")
			if reason == "" {
				r, err := taskproof.DecodeStopped(body, cluster, task, execution)
				if err != nil || containsNUL(r.Definition) {
					reason = invalid
				} else {
					s.receipt = &taskproof.StoppedV2{Definition: r.Definition, StoppedAt: &r.StoppedAt, StopCode: &r.StopCode}
				}
			}
		}
	}
	if reason != "" && reason != missing {
		p.issue(s.receiptKey, reason)
		if s.full == nil && s.reason == missing {
			// The stop facts exist in a receipt that cannot be used.
			s.reason = reason
		}
	}
	if s.full != nil && s.receipt != nil && s.conflicts() {
		p.issue(s.fullKey, invalid)
		p.issue(s.receiptKey, invalid)
	}
	if s.reason == missing && excused {
		s.reason = layout
	}
	p.stops[id] = s
	return s
}

func different[T comparable](a, b *T) bool { return a != nil && b != nil && *a != *b }

func differentTimes(a, b *time.Time) bool { return a != nil && b != nil && !a.Equal(*b) }

func (s stopEvidence) conflicts() bool {
	a, b := s.full, s.receipt
	return a.Definition != b.Definition || different(a.StopCode, b.StopCode) || different(a.ExitCode, b.ExitCode) ||
		different(a.StoppedReason, b.StoppedReason) || different(a.ContainerReason, b.ContainerReason) ||
		differentTimes(a.CreatedAt, b.CreatedAt) || differentTimes(a.StartedAt, b.StartedAt) ||
		differentTimes(a.PullStartedAt, b.PullStartedAt) || differentTimes(a.PullStoppedAt, b.PullStoppedAt) ||
		differentTimes(a.StoppingAt, b.StoppingAt) || differentTimes(a.StoppedAt, b.StoppedAt)
}

func first[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

func (p *projection) projectStop(r *row, g int64, l *launch, s stopEvidence, spans bool) {
	if s.full == nil && s.receipt == nil {
		r.mark(s.reason, "task_definition_arn stop_code stop_reason container_reason")
		if _, known := r.values["container_exit_code"]; !known {
			r.mark(s.reason, "container_exit_code")
		}
		return
	}
	a, b := s.full, s.receipt
	if a == nil {
		a = &taskproof.StoppedV2{}
	}
	if b == nil {
		b = &taskproof.StoppedV2{}
	}
	if s.full != nil {
		p.sourceFor(r, s.fullKey)
	}
	if s.receipt != nil {
		p.sourceFor(r, s.receiptKey)
	}
	if a.Definition != "" && b.Definition != "" && a.Definition != b.Definition {
		r.mark(invalid, "task_definition_arn")
	} else {
		r.set("task_definition_arn", firstText(a.Definition, b.Definition))
	}
	stopFact(r, s, "stop_code", "stop_code", a.StopCode, b.StopCode)
	stopFact(r, s, "stop_reason", "stopped_reason", a.StoppedReason, b.StoppedReason)
	stopFact(r, s, "container_reason", "container_reason", a.ContainerReason, b.ContainerReason)
	if value, known := r.values["container_exit_code"]; known {
		n := value.(int)
		if different(&n, a.ExitCode) || different(&n, b.ExitCode) {
			r.mark(invalid, "container_exit_code")
			key := s.fullKey
			if s.full == nil {
				key = s.receiptKey
			}
			p.issue(key, invalid)
		}
	} else {
		stopFact(r, s, "container_exit_code", "exit_code", a.ExitCode, b.ExitCode)
	}
	if !spans {
		return
	}
	for _, span := range []struct {
		kind, startField, endField string
		aStart, aEnd, bStart, bEnd *time.Time
	}{
		{"pull", "pull_started_at", "pull_stopped_at", a.PullStartedAt, a.PullStoppedAt, b.PullStartedAt, b.PullStoppedAt},
		{"task", "started_at", "stopped_at", a.StartedAt, a.StoppedAt, b.StartedAt, b.StoppedAt},
	} {
		start, end := first(span.aStart, span.bStart), first(span.aEnd, span.bEnd)
		startReason, endReason := s.absent(span.startField), s.absent(span.endField)
		if differentTimes(span.aStart, span.bStart) {
			start, startReason = nil, invalid
		}
		if differentTimes(span.aEnd, span.bEnd) {
			end, endReason = nil, invalid
		}
		if start != nil || end != nil {
			keys := append([]string{}, l.endKeys...)
			if s.full != nil {
				keys = append(keys, s.fullKey)
			}
			if s.receipt != nil {
				keys = append(keys, s.receiptKey)
			}
			evidence := s.fullKey
			if span.aStart == nil && span.aEnd == nil {
				evidence = s.receiptKey
			}
			p.timing(g, &l.slot, spanKey(span.kind, l.slot), span.kind, start, end, nil, startReason, endReason, evidence, keys...)
		}
	}
}

func stopFact[T comparable](r *row, s stopEvidence, column, wire string, a, b *T) {
	if different(a, b) {
		r.mark(invalid, column)
	} else {
		fact(r, column, first(a, b), s.absent(wire))
	}
}

func (s stopEvidence) absent(field string) string {
	if s.full != nil {
		return orLayout(s.full.Unavailable[field])
	}
	if s.receipt != nil && s.receipt.Unavailable[field] != "" {
		return s.receipt.Unavailable[field]
	}
	return orLayout(s.reason)
}

func firstText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
