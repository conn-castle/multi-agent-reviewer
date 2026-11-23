package ecscompletion

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// RetainStopped runs only as an EventBridge-targeted handler. Its role has no
// callback permissions; the native roles cannot invoke it or write its prefix.
// ECS event overrides are intentionally never decoded or copied into evidence.
func (b Broker) RetainStopped(ctx context.Context, raw json.RawMessage) error {
	var event struct {
		Source string `json:"source"`
		ID     string `json:"id"`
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
	if event.Source != "aws.ecs" || event.Type != "ECS Task State Change" || e.Cluster != b.Cluster || !canonicalTask(b.Cluster, e.Task) || e.Last != "STOPPED" || e.Desired != "STOPPED" || e.StoppedAt.IsZero() {
		return errors.New("ECS stop event outside trusted namespace")
	}
	receipt := taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: e.Cluster, Task: e.Task, Group: e.Group, Definition: e.Definition, StoppedAt: e.StoppedAt, StopCode: e.StopCode}
	split := strings.LastIndexByte(e.Definition, ':')
	if split >= 0 {
		if task, ok := b.StopOnlyTasks[e.Definition[:split]]; ok {
			workflow := trustedGroup(e.Group, task.executions)
			directAuth := task.directAuth && e.Group == "family:"+task.family
			if !workflow && !directAuth && (task.stack == "" || e.Group != task.stack) {
				return errors.New("ECS stop event outside trusted namespace")
			}
			revisionText := e.Definition[split+1:]
			revision, err := strconv.Atoi(revisionText)
			if err != nil || revision <= 0 || strconv.Itoa(revision) != revisionText {
				return errors.New("ECS stop event task definition unrecognized")
			}
			observeStopped(ctx, raw, receipt, task.family, workflow, directAuth, event.ID, false)()
			return nil
		}
	}
	if !trustedGroup(e.Group, b.ExecutionPrefixes) {
		return errors.New("ECS stop event outside trusted namespace")
	}
	// STOPPED is a fact about the exact event task, not callback ownership.
	// Keep delayed events across ordinary task-definition revision updates.
	// Families are derived from configured native definitions, never the caller.
	known := false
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
	ctx = maintenance.WithParent(ctx, e.Group)
	family := e.Definition[strings.LastIndexByte(e.Definition[:split], '/')+1 : split]
	observed := observeStopped(ctx, raw, receipt, family, true, false, event.ID, true)
	if err := taskproof.Write(ctx, b.Store, b.Bucket, receipt); err != nil {
		return err
	}
	// Every accepted delivery is evaluated, so a redelivered event writes the
	// line again rather than a kill going unreported.
	observed()
	return nil
}

func stoppedContext(ctx context.Context, receipt taskproof.Stopped, family string, workflow, trustedReceipt bool, eventID string) context.Context {
	if workflow {
		ctx = logctx.With(ctx, "execution_arn", logctx.ExecutionARN(receipt.Group))
		if trustedReceipt || logctx.IsReviewWorkflow(receipt.Group) {
			ctx = logctx.ReviewExecution(ctx, receipt.Group)
		}
	} else if strings.HasPrefix(receipt.Group, "arn:") {
		ctx = logctx.With(ctx, "stack_arn", logctx.CloudFormationID(receipt.Group))
	}
	return logctx.With(ctx, logctx.TaskARN, logctx.LogTaskARN(receipt.Task),
		"task_definition_family", logctx.Token(family), "event_id", logctx.Token(eventID))
}

// Observe before attempting storage. The returned logging action preserves the
// existing task_killed placement after a trusted receipt is retained.
func observeStopped(ctx context.Context, raw json.RawMessage, receipt taskproof.Stopped, family string, workflow, directAuth bool, eventID string, trustedReceipt bool) func() {
	noop := func() {}
	if receipt.StopCode == "TaskFailedToStart" {
		return noop
	}
	type container struct {
		Name      string          `json:"name"`
		Last      string          `json:"lastStatus"`
		StartedAt json.RawMessage `json:"startedAt"`
		ExitCode  json.RawMessage `json:"exitCode"`
		Reason    string          `json:"reason"`
	}
	var event struct {
		Detail struct {
			StartedAt     json.RawMessage `json:"startedAt"`
			StoppedReason string          `json:"stoppedReason"`
			Containers    []container     `json:"containers"`
		} `json:"detail"`
	}
	// The task identity is already verified. A malformed optional field only
	// removes that fact from the diagnosis.
	_ = json.Unmarshal(raw, &event)
	detail := event.Detail
	var host *container
	for i := range detail.Containers {
		if detail.Containers[i].Name == "host" {
			if host != nil {
				return noop
			}
			host = &detail.Containers[i]
		}
	}
	if host == nil || host.Last != "STOPPED" {
		return noop
	}
	var exitCode *int
	if json.Unmarshal(host.ExitCode, &exitCode) != nil {
		exitCode = nil
	}
	if exitCode == nil && !validStart(host.StartedAt) && !validStart(detail.StartedAt) {
		return noop
	}

	name := receipt.Group[strings.LastIndexByte(receipt.Group, ':')+1:]
	marStop := workflow && (detail.StoppedReason == "MAR: workflow "+name+" has ended" ||
		detail.StoppedReason == "The Task state in AWS Step Functions execution ["+receipt.Group+"] which was managing this resource was aborted") ||
		directAuth && detail.StoppedReason == logctx.HostedAuthECSStopReason
	if exitCode != nil && *exitCode == 137 && !marStop && !outOfMemory(detail.StoppedReason) && !outOfMemory(host.Reason) {
		switch receipt.StopCode {
		case "", "EssentialContainerExited":
			category := "not_reported"
			if detail.StoppedReason == "Essential container in task exited" {
				category = "essential_container_exited"
			} else if detail.StoppedReason != "" || host.Reason != "" {
				category = "uncategorized"
			}
			slog.WarnContext(stoppedContext(ctx, receipt, family, workflow, trustedReceipt, eventID), "task_kill_unexplained",
				"operation", "observe_stopped_task", "exit_code", *exitCode, "stop_code", logctx.Token(receipt.StopCode), "reason", category)
		}
	}

	level := slog.LevelError
	var stoppedReason, containerReason string
	switch receipt.StopCode {
	case "UserInitiated":
		name := receipt.Group[strings.LastIndexByte(receipt.Group, ':')+1:]
		if workflow && detail.StoppedReason == "MAR: workflow "+name+" has ended" {
			level, stoppedReason = slog.LevelWarn, "workflow_ended"
		} else if directAuth && detail.StoppedReason == logctx.HostedAuthECSStopReason {
			level, stoppedReason = slog.LevelWarn, "sign_in_ended"
		}
	case "ServiceSchedulerInitiated", "SpotInterruption", "TerminationNotice":
		// The stop code provides independent evidence of an external stop.
	case "EssentialContainerExited":
		if outOfMemory(detail.StoppedReason) {
			stoppedReason = "out_of_memory"
		}
		if outOfMemory(host.Reason) {
			containerReason = "out_of_memory"
		}
		if stoppedReason == "" && containerReason == "" {
			return noop
		}
	default:
		return noop
	}
	var attrs []slog.Attr
	if code := logctx.Token(receipt.StopCode); code != "" {
		attrs = append(attrs, slog.String("stop_code", code))
	}
	if task := logctx.ECSTaskARN(receipt.Task); task != "" {
		attrs = append(attrs, slog.String(logctx.TaskARN, task))
	}
	if family != "" && !trustedReceipt {
		attrs = append(attrs, slog.String("task_definition_family", family))
	}
	if exitCode != nil {
		attrs = append(attrs, slog.Int("exit_code", *exitCode))
	}
	if stoppedReason != "" {
		attrs = append(attrs, slog.String("stopped_reason", stoppedReason))
	}
	if containerReason != "" {
		attrs = append(attrs, slog.String("container_reason", containerReason))
	}
	return func() { slog.LogAttrs(ctx, level, "task_killed", attrs...) }
}

func validStart(raw json.RawMessage) bool {
	var started time.Time
	return json.Unmarshal(raw, &started) == nil && !started.IsZero()
}

func outOfMemory(reason string) bool {
	return reason == "OutOfMemoryError" || strings.HasPrefix(reason, "OutOfMemoryError:") ||
		reason == "container killed due to memory usage"
}
