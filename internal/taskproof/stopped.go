// Package taskproof verifies immutable token-free ECS STOPPED evidence.
package taskproof

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const Prefix = "ecs-stopped/"
const maxStoppedBytes = 16 << 10

type Stopped struct {
	Version    string    `json:"version"`
	Cluster    string    `json:"cluster_arn"`
	Task       string    `json:"task_arn"`
	Group      string    `json:"group"`
	Definition string    `json:"task_definition_arn"`
	StoppedAt  time.Time `json:"stopped_at"`
	StopCode   string    `json:"stop_code"`
}

func Key(task string) string {
	sum := sha256.Sum256([]byte(task))
	return Prefix + hex.EncodeToString(sum[:]) + ".json"
}

func (s Stopped) validate(cluster, task, group string) error {
	if s.Version != "ecs-stopped.v1" || s.Cluster != cluster || s.Task != task || s.Group != group || s.StoppedAt.IsZero() || !strings.Contains(s.Definition, ":task-definition/") {
		return errors.New("retained ECS STOPPED evidence identity invalid")
	}
	if !validStopCode(s.StopCode) {
		return errors.New("retained ECS stop code invalid")
	}
	return nil
}

func validStopCode(code string) bool {
	switch code {
	case "EssentialContainerExited", "TaskFailedToStart", "UserInitiated", "ServiceSchedulerInitiated", "SpotInterruption", "TerminationNotice":
		return true
	default:
		return false
	}
}

// Confirm requires exact retained STOPPED proof for this task. A legacy
// receipt can supply proof if the full report is absent or has no valid code.
func Confirm(ctx context.Context, store artifacts.Store, bucket, cluster, task, group string) error {
	body, err := readStopProof(ctx, store, bucket, ReportKey(task))
	if err != nil {
		return err
	}
	absentProof := "retained ECS STOPPED evidence missing"
	if body != nil {
		report, err := decodeStopReport(body, cluster, task, group)
		if err != nil {
			return err
		}
		if report.StopCode != nil && ValidReportStopCode(*report.StopCode) {
			return nil
		}
		absentProof = "retained ECS stop report lacks a valid stop code"
	}
	body, err = readStopProof(ctx, store, bucket, Key(task))
	if err != nil {
		return err
	}
	if body == nil {
		return errors.New(absentProof)
	}
	var version struct {
		SchemaVersion json.RawMessage `json:"schema_version"`
	}
	if json.Unmarshal(body, &version) != nil {
		return errors.New("retained ECS stop evidence invalid")
	}
	if version.SchemaVersion != nil {
		report, err := DecodeStoppedV2(body, cluster, task, group)
		if err != nil {
			return err
		}
		// A valid v2 report can name any fact unavailable. Proof still needs
		// the stop time and stop code that every v1 report carries.
		if report.StoppedAt == nil || report.StopCode == nil {
			return errors.New("retained ECS stop report lacks the stop time or stop code")
		}
		return nil
	}
	_, err = DecodeStopped(body, cluster, task, group)
	return err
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

// DecodeStopped validates the original v1 receipt against its expected identity.
func DecodeStopped(body []byte, cluster, task, group string) (Stopped, error) {
	var s Stopped
	if json.Unmarshal(body, &s) != nil {
		return Stopped{}, errors.New("retained ECS stop evidence invalid")
	}
	if err := s.validate(cluster, task, group); err != nil {
		return Stopped{}, err
	}
	return s, nil
}
