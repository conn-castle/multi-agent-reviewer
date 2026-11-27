package reviewindex

import (
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

type stopEvidence struct {
	report *taskproof.StopReport
	key    string
	reason string
}

func taskCluster(task string) string {
	resource, clusterAndID, _ := strings.Cut(task, ":task/")
	cluster, _, _ := strings.Cut(clusterAndID, "/")
	return resource + ":cluster/" + cluster
}

// stop reads the retained stop report once for this task and execution.
func (p *projection) stop(task, execution, bindingKey string) stopEvidence {
	id := [2]string{task, execution}
	if existing, ok := p.stops[id]; ok {
		return existing
	}
	if !taskBelongs(task, execution) {
		p.issue(bindingKey, invalid)
		return stopEvidence{reason: invalid}
	}
	s := stopEvidence{key: taskproof.ReportKey(task)}
	body, reason := p.record(s.key, taskproof.MaxStopReportBytes)
	if reason == "" {
		reason = version(body, "schema_version", taskproof.StopReportSchema)
	}
	if reason == "" {
		report, err := taskproof.DecodeStopReport(body, taskCluster(task), task, execution)
		if err != nil || containsNUL(report.Definition) {
			reason = invalid
		} else {
			s.report = &report
		}
	}
	s.reason = reason
	if reason != "" {
		p.pending[s.key] = true
		p.issue(s.key, reason)
	}
	p.stops[id] = s
	return s
}

func differentTimes(a, b *time.Time) bool { return a != nil && b != nil && !a.Equal(*b) }

func first[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

func (p *projection) projectStop(r *row, g int64, l *launch, s stopEvidence, spans bool) {
	report := s.report
	if report == nil {
		r.mark(s.reason, "task_definition_arn stop_code stop_reason container_reason")
		if _, known := r.values["container_exit_code"]; !known {
			r.mark(s.reason, "container_exit_code")
		}
		return
	}
	p.sourceFor(r, s.key)
	r.set("task_definition_arn", report.Definition)
	reason := func(field string) string { return orLayout(report.Unavailable[field]) }
	fact(r, "stop_code", report.StopCode, reason("stop_code"))
	fact(r, "stop_reason", report.StoppedReason, reason("stopped_reason"))
	fact(r, "container_reason", report.ContainerReason, reason("container_reason"))
	if value, known := r.values["container_exit_code"]; known {
		if report.ExitCode != nil && value.(int) != *report.ExitCode {
			r.mark(invalid, "container_exit_code")
			p.issue(s.key, invalid)
		}
	} else {
		fact(r, "container_exit_code", report.ExitCode, reason("exit_code"))
	}
	if !spans {
		return
	}
	keys := append(append([]string{}, l.endKeys...), s.key)
	if report.PullStartedAt != nil || report.PullStoppedAt != nil {
		p.timing(g, &l.slot, spanKey("pull", l.slot), "pull", report.PullStartedAt, report.PullStoppedAt, nil,
			reason("pull_started_at"), reason("pull_stopped_at"), s.key, keys...)
	}
	p.timing(g, &l.slot, spanKey("task", l.slot), "task", report.StartedAt, &report.StoppedAt, nil,
		reason("started_at"), reason("stopped_at"), s.key, keys...)
}

func firstText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
