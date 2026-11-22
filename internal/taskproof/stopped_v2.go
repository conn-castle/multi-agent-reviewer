package taskproof

import (
	"errors"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const StoppedV2Schema = "ecs-stopped.v2"

// StoppedV2 is a trusted observation of a stopped review task. Reasons are
// the same screened classifications used by task_killed.
type StoppedV2 struct {
	SchemaVersion   string            `json:"schema_version"`
	Cluster         string            `json:"cluster_arn"`
	Task            string            `json:"task_arn"`
	Group           string            `json:"group"`
	Definition      string            `json:"task_definition_arn"`
	ExitCode        *int              `json:"exit_code,omitempty"`
	StoppedReason   *string           `json:"stopped_reason,omitempty"`
	ContainerReason *string           `json:"container_reason,omitempty"`
	StopCode        *string           `json:"stop_code,omitempty"`
	CreatedAt       *time.Time        `json:"created_at,omitempty"`
	PullStartedAt   *time.Time        `json:"pull_started_at,omitempty"`
	PullStoppedAt   *time.Time        `json:"pull_stopped_at,omitempty"`
	StartedAt       *time.Time        `json:"started_at,omitempty"`
	StoppingAt      *time.Time        `json:"stopping_at,omitempty"`
	StoppedAt       *time.Time        `json:"stopped_at,omitempty"`
	Unavailable     map[string]string `json:"unavailable,omitempty"`
}

// DecodeStoppedV2 decodes the retained bytes and validates the expected identity.
func DecodeStoppedV2(body []byte, cluster, task, group string) (StoppedV2, error) {
	var report StoppedV2
	if len(body) > maxStoppedBytes || artifacts.DecodeRecord(body, &report) != nil {
		return StoppedV2{}, errors.New("retained ECS stop report invalid")
	}
	if err := report.Validate(cluster, task, group); err != nil {
		return StoppedV2{}, err
	}
	return report, nil
}

// Validate can also be used by a writer before storing the report.
func (s StoppedV2) Validate(cluster, task, group string) error {
	if s.SchemaVersion != StoppedV2Schema || cluster == "" || task == "" || group == "" ||
		s.Cluster != cluster || s.Task != task || s.Group != group || !strings.Contains(s.Definition, ":task-definition/") {
		return errors.New("retained ECS STOPPED evidence identity invalid")
	}
	if s.StopCode != nil && !validStopCode(*s.StopCode) {
		return errors.New("retained ECS stop code invalid")
	}
	if s.StoppedReason != nil {
		switch *s.StoppedReason {
		case "workflow_ended", "sign_in_ended", "out_of_memory":
		default:
			return errors.New("retained ECS stopped reason invalid")
		}
	}
	if s.ContainerReason != nil && *s.ContainerReason != "out_of_memory" {
		return errors.New("retained ECS container reason invalid")
	}
	fields := map[string]bool{
		"exit_code":        s.ExitCode != nil,
		"stopped_reason":   s.StoppedReason != nil,
		"container_reason": s.ContainerReason != nil,
		"stop_code":        s.StopCode != nil,
	}
	times := map[string]*time.Time{
		"created_at": s.CreatedAt, "pull_started_at": s.PullStartedAt, "pull_stopped_at": s.PullStoppedAt,
		"started_at": s.StartedAt, "stopping_at": s.StoppingAt, "stopped_at": s.StoppedAt,
	}
	for name, value := range times {
		if value != nil && value.IsZero() {
			return errors.New("retained ECS stop report time invalid")
		}
		fields[name] = value != nil
	}
	for name, present := range fields {
		_, unavailable := s.Unavailable[name]
		if present == unavailable {
			return errors.New("retained ECS stop report fact is missing or contradictory")
		}
	}
	for name, reason := range s.Unavailable {
		if _, ok := fields[name]; !ok {
			return errors.New("retained ECS stop report unavailable field invalid")
		}
		switch reason {
		case "not_reported", "withheld", "invalid":
		default:
			return errors.New("retained ECS stop report unavailable reason invalid")
		}
	}
	return nil
}
