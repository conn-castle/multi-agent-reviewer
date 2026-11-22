package recorder

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const (
	ReportPrefix          = "ecs-stop-reports/"
	StopReportSchema      = "ecs-stop-report.v1"
	MaxStoppedReasonBytes = 64
	maxStopReportBytes    = 16 << 10
)

// StopReport is the full STOPPED event of one review task, kept beside the
// v1 receipt. A fact the event lacks is named in Unavailable.
type StopReport struct {
	SchemaVersion   string            `json:"schema_version"`
	Cluster         string            `json:"cluster_arn"`
	Task            string            `json:"task_arn"`
	Group           string            `json:"group"`
	Definition      string            `json:"task_definition_arn"`
	StoppedAt       time.Time         `json:"stopped_at"`
	StopCode        *string           `json:"stop_code,omitempty"`
	ExitCode        *int              `json:"exit_code,omitempty"`
	StoppedReason   *string           `json:"stopped_reason,omitempty"`
	ContainerReason *string           `json:"container_reason,omitempty"`
	CreatedAt       *time.Time        `json:"created_at,omitempty"`
	PullStartedAt   *time.Time        `json:"pull_started_at,omitempty"`
	PullStoppedAt   *time.Time        `json:"pull_stopped_at,omitempty"`
	StartedAt       *time.Time        `json:"started_at,omitempty"`
	StoppingAt      *time.Time        `json:"stopping_at,omitempty"`
	Unavailable     map[string]string `json:"unavailable,omitempty"`
}

func ReportKey(task string) string {
	sum := sha256.Sum256([]byte(task))
	return ReportPrefix + hex.EncodeToString(sum[:]) + ".json"
}

func validStopCode(code string) bool {
	switch code {
	case "TaskFailedToStart", "EssentialContainerExited", "UserInitiated", "ServiceSchedulerInitiated",
		"SpotInterruption", "TerminationNotice", "InfrastructureHealth":
		return true
	default:
		return false
	}
}

// DecodeStopReport decodes a stored report for the expected task identity.
func DecodeStopReport(body []byte, cluster, task, group string) (StopReport, error) {
	var report StopReport
	if len(body) > maxStopReportBytes || artifacts.DecodeRecord(body, &report) != nil {
		return StopReport{}, errors.New("ECS stop report invalid")
	}
	if err := report.validate(cluster, task, group); err != nil {
		return StopReport{}, err
	}
	return report, nil
}

func (s StopReport) validate(cluster, task, group string) error {
	if s.SchemaVersion != StopReportSchema || cluster == "" || task == "" || group == "" ||
		s.Cluster != cluster || s.Task != task || s.Group != group || !strings.Contains(s.Definition, ":task-definition/") || s.StoppedAt.IsZero() {
		return errors.New("ECS stop report identity invalid")
	}
	if s.StopCode != nil && !validStopCode(*s.StopCode) {
		return errors.New("ECS stop report stop code invalid")
	}
	for _, reason := range []*string{s.StoppedReason, s.ContainerReason} {
		if reason != nil && !validCategory(*reason) {
			return errors.New("ECS stop report reason invalid")
		}
	}
	fields := map[string]bool{
		"stop_code": s.StopCode != nil, "exit_code": s.ExitCode != nil,
		"stopped_reason": s.StoppedReason != nil, "container_reason": s.ContainerReason != nil,
	}
	for name, value := range map[string]*time.Time{
		"created_at": s.CreatedAt, "pull_started_at": s.PullStartedAt, "pull_stopped_at": s.PullStoppedAt,
		"started_at": s.StartedAt, "stopping_at": s.StoppingAt,
	} {
		if value != nil && value.IsZero() {
			return errors.New("ECS stop report time invalid")
		}
		fields[name] = value != nil
	}
	for name, present := range fields {
		if _, unavailable := s.Unavailable[name]; present == unavailable {
			return errors.New("ECS stop report fact is missing or contradictory")
		}
	}
	for name, reason := range s.Unavailable {
		if _, ok := fields[name]; !ok {
			return errors.New("ECS stop report unavailable field invalid")
		}
		switch reason {
		case "not_reported", "invalid":
		case "not_categorised":
			if name != "stopped_reason" && name != "container_reason" {
				return errors.New("ECS stop report unavailable reason invalid")
			}
		default:
			return errors.New("ECS stop report unavailable reason invalid")
		}
	}
	return nil
}
