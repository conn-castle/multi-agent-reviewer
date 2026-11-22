// Package taskproof holds immutable token-free ECS STOPPED evidence. Only the
// EventBridge writer can create it; native task roles cannot write this prefix.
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

func Write(ctx context.Context, store artifacts.Store, bucket string, s Stopped) error {
	if err := s.validate(s.Cluster, s.Task, s.Group); err != nil {
		return err
	}
	body, err := json.Marshal(s)
	if err != nil {
		return errors.New("ECS stop evidence encoding failed")
	}
	size, sum := artifacts.HashBytes(body)
	return artifacts.PutVerified(ctx, store, bucket, Key(s.Task), bytes.NewReader(body), size, sum, "application/json")
}

// Confirm never treats missing/denied/malformed evidence as STOPPED. The
// caller can still use historical or live stop proof when this record is absent.
func Confirm(ctx context.Context, store artifacts.Store, bucket, cluster, task, group string) error {
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, Key(task))
	if err != nil {
		return err
	}
	if probed && !found {
		return errors.New("retained ECS STOPPED evidence missing")
	}
	var body bytes.Buffer
	_, _, err = store.GetExact(ctx, bucket, Key(task), &body, maxStoppedBytes)
	if err != nil {
		return err
	}
	var version struct {
		SchemaVersion json.RawMessage `json:"schema_version"`
	}
	if json.Unmarshal(body.Bytes(), &version) != nil {
		return errors.New("retained ECS stop evidence invalid")
	}
	if version.SchemaVersion != nil {
		report, err := DecodeStoppedV2(body.Bytes(), cluster, task, group)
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
	_, err = DecodeStopped(body.Bytes(), cluster, task, group)
	return err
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
