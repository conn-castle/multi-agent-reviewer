package ecscompletion

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// RetainStopped runs only as an EventBridge-targeted handler. Its role has no
// callback permissions; the native roles cannot invoke it or write its prefix.
// ECS event overrides are intentionally never decoded or copied into evidence.
func (b Broker) RetainStopped(ctx context.Context, raw json.RawMessage) error {
	var event struct {
		Source string `json:"source"`
		Type   string `json:"detail-type"`
		Detail struct {
			Cluster    string    `json:"clusterArn"`
			Task       string    `json:"taskArn"`
			Group      string    `json:"group"`
			Definition string    `json:"taskDefinitionArn"`
			Last       string    `json:"lastStatus"`
			Desired    string    `json:"desiredStatus"`
			StoppedAt  time.Time `json:"stoppedAt"`
			StopCode   string    `json:"stopCode"`
		} `json:"detail"`
	}
	if len(raw) > 256<<10 || json.Unmarshal(raw, &event) != nil {
		return errors.New("ECS stop event invalid")
	}
	e := event.Detail
	if event.Source != "aws.ecs" || event.Type != "ECS Task State Change" || e.Cluster != b.Cluster || !canonicalTask(b.Cluster, e.Task) || !trustedGroup(e.Group, b.ExecutionPrefixes) || e.Last != "STOPPED" || e.Desired != "STOPPED" || e.StoppedAt.IsZero() {
		return errors.New("ECS stop event outside trusted namespace")
	}
	// STOPPED is a fact about the exact event task, not callback ownership.
	// Keep delayed events across ordinary task-definition revision updates.
	// Families are derived from configured native definitions, never the caller.
	known := false
	split := strings.LastIndexByte(e.Definition, ':')
	if split >= 0 {
		if revision, err := strconv.Atoi(e.Definition[split+1:]); err == nil && revision > 0 {
			for definition := range b.Definitions {
				at := strings.LastIndexByte(definition, ':')
				if at >= 0 && definition[:at] == e.Definition[:split] {
					known = true
					break
				}
			}
		}
	}
	if !known {
		return errors.New("ECS stop event task definition unrecognized")
	}
	return taskproof.Write(maintenance.WithParent(ctx, e.Group), b.Store, b.Bucket, taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: e.Cluster, Task: e.Task, Group: e.Group, Definition: e.Definition, StoppedAt: e.StoppedAt, StopCode: e.StopCode})
}
