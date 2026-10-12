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
	switch s.StopCode {
	case "EssentialContainerExited", "TaskFailedToStart", "UserInitiated", "ServiceSchedulerInitiated", "SpotInterruption", "TerminationNotice":
	default:
		return errors.New("retained ECS stop code invalid")
	}
	return nil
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
	_, _, err = store.GetExact(ctx, bucket, Key(task), &body, 16<<10)
	if err != nil {
		return err
	}
	var s Stopped
	if json.Unmarshal(body.Bytes(), &s) != nil {
		return errors.New("retained ECS stop evidence invalid")
	}
	return s.validate(cluster, task, group)
}
