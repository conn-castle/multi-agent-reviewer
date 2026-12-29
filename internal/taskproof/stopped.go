package taskproof

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// CanonicalTask checks the long task ARN against its cluster.
func CanonicalTask(cluster, task string) bool {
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

// StoppedDetail selects ECS state change fields without decoding overrides.
// Optional facts are decoded independently so malformed values stay local.
type StoppedDetail struct {
	Cluster       string          `json:"clusterArn"`
	Task          string          `json:"taskArn"`
	Group         string          `json:"group"`
	Definition    string          `json:"taskDefinitionArn"`
	Last          string          `json:"lastStatus"`
	Desired       string          `json:"desiredStatus"`
	StoppedAt     time.Time       `json:"stoppedAt"`
	StopCode      json.RawMessage `json:"stopCode"`
	StoppedReason json.RawMessage `json:"stoppedReason"`
	CreatedAt     json.RawMessage `json:"createdAt"`
	PullStartedAt json.RawMessage `json:"pullStartedAt"`
	PullStoppedAt json.RawMessage `json:"pullStoppedAt"`
	StartedAt     json.RawMessage `json:"startedAt"`
	StoppingAt    json.RawMessage `json:"stoppingAt"`
	Containers    json.RawMessage `json:"containers"`
}

func (e StoppedDetail) ValidFor(cluster string) bool {
	return e.Cluster == cluster && CanonicalTask(cluster, e.Task) && e.Last == "STOPPED" && e.Desired == "STOPPED" && !e.StoppedAt.IsZero()
}

// DefinitionFamily strips a canonical positive revision from a definition ARN.
func DefinitionFamily(definition string) (string, bool) {
	i := strings.LastIndexByte(definition, ':')
	if i <= 0 {
		return "", false
	}
	text := definition[i+1:]
	revision, err := strconv.Atoi(text)
	if err != nil || revision <= 0 || strconv.Itoa(revision) != text {
		return "", false
	}
	return definition[:i], true
}

type StoppedContainer struct {
	Last      json.RawMessage `json:"lastStatus"`
	StartedAt json.RawMessage `json:"startedAt"`
	Name      string          `json:"name"`
	ExitCode  json.RawMessage `json:"exitCode"`
	Reason    json.RawMessage `json:"reason"`
}

// Host returns the unique host for diagnostics and the availability of its
// facts for storage. A malformed sibling invalidates retained evidence but
// does not suppress diagnostics from an unambiguous host.
func (detail StoppedDetail) Host() (*StoppedContainer, string) {
	var entries *[]json.RawMessage
	if reason := readStoppedFact(detail.Containers, &entries); reason != "" {
		return nil, reason
	}
	var host *StoppedContainer
	var unavailable string
	for _, entry := range *entries {
		var c StoppedContainer
		if json.Unmarshal(entry, &c) != nil {
			unavailable = "invalid"
			continue
		}
		if c.Name == "host" {
			if host != nil {
				return nil, "invalid"
			}
			host = &c
		}
	}
	if host == nil && unavailable == "" {
		unavailable = "not_reported"
	}
	return host, unavailable
}

func (c StoppedContainer) Exit() (*int, string) {
	var code *int
	reason := readStoppedFact(c.ExitCode, &code)
	return code, reason
}

func (detail StoppedDetail) Report() StopReport {
	report := StopReport{
		SchemaVersion: StopReportSchema, Cluster: detail.Cluster, Task: detail.Task,
		Group: detail.Group, Definition: detail.Definition, StoppedAt: detail.StoppedAt.UTC(),
		Unavailable: map[string]string{},
	}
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

	if container, hostFact := detail.Host(); hostFact == "" {
		var reason string
		report.ExitCode, reason = container.Exit()
		if reason != "" {
			report.Unavailable["exit_code"] = reason
		}
		report.ContainerReason = stoppedReason(report.Unavailable, "container_reason", container.Reason, report.Group)
	} else {
		report.Unavailable["exit_code"], report.Unavailable["container_reason"] = hostFact, hostFact
	}
	report.StoppedReason = stoppedReason(report.Unavailable, "stopped_reason", detail.StoppedReason, report.Group)
	if reason := readStoppedFact(detail.StopCode, &report.StopCode); reason != "" {
		report.Unavailable["stop_code"] = reason
	} else if !ValidReportStopCode(*report.StopCode) {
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

const (
	ReasonWorkflowEnded            = "workflow_ended"
	ReasonTaskStateAborted         = "task_state_aborted"
	ReasonSignInEnded              = "sign_in_ended"
	ReasonOutOfMemory              = "out_of_memory"
	ReasonEssentialContainerExited = "essential_container_exited"
)

var reasonCategories = map[string]string{
	"OutOfMemoryError":                     ReasonOutOfMemory,
	"container killed due to memory usage": ReasonOutOfMemory,
	"Essential container in task exited":   ReasonEssentialContainerExited,
	logctx.HostedAuthECSStopReason:         ReasonSignInEnded,
}

func stoppedReason(unavailable map[string]string, field string, raw json.RawMessage, group string) *string {
	category, reason := StopReason(raw, group)
	if reason != "" {
		unavailable[field] = reason
		return nil
	}
	return &category
}

// StopReason returns a safe category or the reason it is unavailable.
func StopReason(raw json.RawMessage, group string) (string, string) {
	var value *string
	if reason := readStoppedFact(raw, &value); reason != "" {
		return "", reason
	}
	if *value == "" {
		return "", "not_reported"
	}
	if name := group[strings.LastIndexByte(group, ':')+1:]; *value == "MAR: workflow "+name+" has ended" {
		return ReasonWorkflowEnded, ""
	}
	// Step Functions stops the task a state was waiting on when that state is
	// aborted. This is the text a StopExecution call gave the task on an
	// installation.
	if *value == "The Task state in AWS Step Functions execution ["+group+"] which was managing this resource was aborted" {
		return ReasonTaskStateAborted, ""
	}
	if category, ok := reasonCategories[*value]; ok {
		return category, ""
	}
	if prefix, _, ok := strings.Cut(*value, ":"); ok {
		if prefix == "OutOfMemoryError" {
			return ReasonOutOfMemory, ""
		}
		if ValidStopReasonPrefix(prefix) {
			return prefix, ""
		}
	}

	return "", "not_categorised"
}
