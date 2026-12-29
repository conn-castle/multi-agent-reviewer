// Package taskproof verifies immutable token-free ECS STOPPED evidence.
package taskproof

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
)

const (
	ReportPrefix          = "ecs-stop-reports/"
	StopReportSchema      = "ecs-stop-report.v1"
	MaxStoppedReasonBytes = 64
	MaxStopReportBytes    = 16 << 10
)

// StopReport is the full STOPPED event of one review task, retained by the
// recorder. A fact the event lacks is named in Unavailable.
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

// Confirm requires a retained stop report with a valid stop code for this task.
func Confirm(ctx context.Context, store artifacts.Store, bucket, cluster, task, group string) error {
	body, err := readStopProof(ctx, store, bucket, ReportKey(task))
	if err != nil {
		return err
	}
	if body == nil {
		return errors.New("retained ECS STOPPED evidence missing")
	}
	report, err := DecodeStopReport(body, cluster, task, group)
	if err != nil {
		return err
	}
	if report.StopCode == nil {
		return errors.New("retained ECS stop report lacks a valid stop code")
	}
	return nil
}

func readStopProof(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, error) {
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil || probed && !found {
		return nil, err
	}
	var body bytes.Buffer
	_, _, err = store.GetExact(ctx, bucket, key, &body, MaxStopReportBytes)
	if !probed && artifacts.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if body.Len() == 0 {
		return nil, errors.New("retained ECS STOPPED evidence empty")
	}
	return body.Bytes(), nil
}

func ReportKey(task string) string {
	sum := sha256.Sum256([]byte(task))
	return ReportPrefix + hex.EncodeToString(sum[:]) + ".json"
}

func ValidReportStopCode(code string) bool {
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
	if len(body) > MaxStopReportBytes || artifacts.DecodeRecord(body, &report) != nil {
		return StopReport{}, errors.New("ECS stop report invalid")
	}
	if err := report.validate(cluster, task, group); err != nil {
		return StopReport{}, err
	}
	if report.StopCode != nil && !ValidReportStopCode(*report.StopCode) {
		return StopReport{}, errors.New("ECS stop report stop code invalid")
	}
	return report, nil
}

func (s StopReport) validate(cluster, task, group string) error {
	if s.SchemaVersion != StopReportSchema || cluster == "" || task == "" || group == "" ||
		s.Cluster != cluster || s.Task != task || s.Group != group || !strings.Contains(s.Definition, ":task-definition/") || s.StoppedAt.IsZero() {
		return errors.New("ECS stop report identity invalid")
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
func ValidStopReasonPrefix(s string) bool {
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
	switch s {
	case ReasonOutOfMemory, ReasonEssentialContainerExited, ReasonSignInEnded, ReasonWorkflowEnded, ReasonTaskStateAborted:
		return true
	}
	return ValidStopReasonPrefix(s)
}
