package recorder

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func (r *recorder) reviewTaskStop(raw json.RawMessage) (StopReport, bool) {
	var e struct {
		Cluster    string    `json:"clusterArn"`
		Task       string    `json:"taskArn"`
		Group      string    `json:"group"`
		Definition string    `json:"taskDefinitionArn"`
		Last       string    `json:"lastStatus"`
		Desired    string    `json:"desiredStatus"`
		StoppedAt  time.Time `json:"stoppedAt"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Cluster != r.cluster || !canonicalTask(r.cluster, e.Task) ||
		e.Last != "STOPPED" || e.Desired != "STOPPED" || e.StoppedAt.IsZero() {
		return StopReport{}, false
	}
	family, revisionText, ok := cutLast(e.Definition, ':')
	revision, err := strconv.Atoi(revisionText)
	if !ok || err != nil || revision <= 0 || strconv.Itoa(revision) != revisionText {
		return StopReport{}, false
	}
	machine, ok := executionMachine(e.Group)
	if !ok || r.families[family]&r.machines[machine] == 0 {
		return StopReport{}, false
	}
	return StopReport{SchemaVersion: StopReportSchema, Cluster: e.Cluster, Task: e.Task, Group: e.Group,
		Definition: e.Definition, StoppedAt: e.StoppedAt.UTC()}, true
}

type stoppedDetail struct {
	StopCode      json.RawMessage `json:"stopCode"`
	StoppedReason json.RawMessage `json:"stoppedReason"`
	CreatedAt     json.RawMessage `json:"createdAt"`
	PullStartedAt json.RawMessage `json:"pullStartedAt"`
	PullStoppedAt json.RawMessage `json:"pullStoppedAt"`
	StartedAt     json.RawMessage `json:"startedAt"`
	StoppingAt    json.RawMessage `json:"stoppingAt"`
	Containers    json.RawMessage `json:"containers"`
}

type stoppedContainer struct {
	Name     string          `json:"name"`
	ExitCode json.RawMessage `json:"exitCode"`
	Reason   json.RawMessage `json:"reason"`
}

func stopReport(raw json.RawMessage, receipt StopReport) StopReport {
	var detail stoppedDetail
	// The identity and stop time are already verified. A malformed optional
	// field is named invalid.
	_ = json.Unmarshal(raw, &detail)
	report := receipt
	report.Unavailable = map[string]string{}
	for name, field := range map[string]struct {
		raw  json.RawMessage
		dest **time.Time
	}{
		"created_at": {detail.CreatedAt, &report.CreatedAt}, "pull_started_at": {detail.PullStartedAt, &report.PullStartedAt},
		"pull_stopped_at": {detail.PullStoppedAt, &report.PullStoppedAt}, "started_at": {detail.StartedAt, &report.StartedAt},
		"stopping_at": {detail.StoppingAt, &report.StoppingAt},
	} {
		reason := readStoppedFact(field.raw, field.dest)
		if reason == "" {
			if (*field.dest).IsZero() {
				*field.dest, reason = nil, "invalid"
			} else {
				utc := (*field.dest).UTC()
				*field.dest = &utc
			}
		}
		if reason != "" {
			report.Unavailable[name] = reason
		}
	}
	var parsed *[]stoppedContainer
	hostFact := readStoppedFact(detail.Containers, &parsed)
	host := -1
	if hostFact == "" {
		for i, c := range *parsed {
			if c.Name == "host" {
				if host != -1 {
					host = -2
					break
				}
				host = i
			}
		}
	}
	if host >= 0 {
		container := (*parsed)[host]
		if reason := readStoppedFact(container.ExitCode, &report.ExitCode); reason != "" {
			report.Unavailable["exit_code"] = reason
		}
		report.ContainerReason = stoppedReason(report.Unavailable, "container_reason", container.Reason, report.Group)
	} else {
		if host == -2 {
			hostFact = "invalid"
		}
		if hostFact == "" {
			hostFact = "not_reported"
		}
		report.Unavailable["exit_code"], report.Unavailable["container_reason"] = hostFact, hostFact
	}
	report.StoppedReason = stoppedReason(report.Unavailable, "stopped_reason", detail.StoppedReason, report.Group)
	if reason := readStoppedFact(detail.StopCode, &report.StopCode); reason != "" {
		report.Unavailable["stop_code"] = reason
	} else if !validStopCode(*report.StopCode) {
		report.StopCode = nil
		report.Unavailable["stop_code"] = "invalid"
	}
	return report
}

func readStoppedFact[T any](raw json.RawMessage, dest **T) string {
	if len(raw) == 0 {
		return "not_reported"
	}
	if json.Unmarshal(raw, dest) != nil {
		*dest = nil
		return "invalid"
	}
	if *dest == nil {
		return "not_reported"
	}
	return ""
}

var reasonCategories = map[string]string{
	"OutOfMemoryError":                     "out_of_memory",
	"container killed due to memory usage": "out_of_memory",
	"Essential container in task exited":   "essential_container_exited",
	logctx.HostedAuthECSStopReason:         "sign_in_ended",
}

func stoppedReason(unavailable map[string]string, field string, raw json.RawMessage, group string) *string {
	var value *string
	if reason := readStoppedFact(raw, &value); reason != "" {
		unavailable[field] = reason
		return nil
	}
	if *value == "" {
		unavailable[field] = "not_reported"
		return nil
	}
	if name := group[strings.LastIndexByte(group, ':')+1:]; *value == "MAR: workflow "+name+" has ended" {
		category := "workflow_ended"
		return &category
	}
	// Step Functions stops the task a state was waiting on when that state is
	// aborted. This is the text a StopExecution call gave the task on an
	// installation.
	if *value == "The Task state in AWS Step Functions execution ["+group+"] which was managing this resource was aborted" {
		category := "task_state_aborted"
		return &category
	}
	if category, ok := reasonCategories[*value]; ok {
		return &category
	}
	if prefix, _, ok := strings.Cut(*value, ":"); ok {
		if category, known := reasonCategories[prefix]; prefix == "OutOfMemoryError" && known {
			return &category
		}
		if asciiCategory(prefix) {
			return &prefix
		}
	}
	unavailable[field] = "not_categorised"
	return nil
}

func asciiCategory(s string) bool {
	if len(s) > MaxStoppedReasonBytes {
		return false
	}
	hasLetterOrDigit := false
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			hasLetterOrDigit = true
		case c == ' ':
		default:
			return false
		}
	}
	return hasLetterOrDigit && !credential.Contains([]byte(s))
}

func validCategory(s string) bool {
	for _, category := range reasonCategories {
		if s == category {
			return true
		}
	}
	return s == "workflow_ended" || s == "task_state_aborted" || asciiCategory(s)
}

func cutLast(s string, separator byte) (string, string, bool) {
	i := strings.LastIndexByte(s, separator)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func canonicalTask(cluster, task string) bool {
	parts := strings.Split(cluster, ":")
	if len(parts) != 6 || parts[2] != "ecs" || !strings.HasPrefix(parts[5], "cluster/") {
		return false
	}
	prefix := strings.Join(parts[:5], ":") + ":task/" + strings.TrimPrefix(parts[5], "cluster/") + "/"
	id := strings.TrimPrefix(task, prefix)
	if !strings.HasPrefix(task, prefix) || len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}
