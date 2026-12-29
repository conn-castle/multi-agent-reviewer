package ecscompletion

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// ObserveStopped runs only as an EventBridge-targeted handler. Its role has no
// callback permissions; the native roles cannot invoke it.
// ECS event overrides are never decoded or logged.
func (b Broker) ObserveStopped(ctx context.Context, raw json.RawMessage) error {
	var event struct {
		Source string                  `json:"source"`
		ID     string                  `json:"id"`
		Type   string                  `json:"detail-type"`
		Detail taskproof.StoppedDetail `json:"detail"`
	}
	if len(raw) > 256<<10 || json.Unmarshal(raw, &event) != nil {
		return errors.New("ECS stop event invalid")
	}
	e := event.Detail
	var code string
	if len(e.StopCode) > 0 && json.Unmarshal(e.StopCode, &code) != nil {
		return errors.New("ECS stop event invalid")
	}
	if event.Source != "aws.ecs" || event.Type != "ECS Task State Change" || !e.ValidFor(b.Cluster) {
		return errors.New("ECS stop event outside trusted namespace")
	}
	familyARN, ok := taskproof.DefinitionFamily(e.Definition)
	if !ok {
		return errors.New("ECS stop event task definition unrecognized")
	}
	if task, ok := b.StopOnlyTasks[familyARN]; ok {
		workflow := trustedGroup(e.Group, task.executions)
		directAuth := task.directAuth && e.Group == "family:"+task.family
		if !workflow && !directAuth && (task.stack == "" || e.Group != task.stack) {
			return errors.New("ECS stop event outside trusted namespace")
		}
		observeStopped(ctx, e, code, task.family, workflow, directAuth, event.ID, false)
		return nil
	}
	if !trustedGroup(e.Group, b.ExecutionPrefixes) {
		return errors.New("ECS stop event outside trusted namespace")
	}
	// STOPPED is a fact about the exact event task, not callback ownership.
	// Keep delayed events across ordinary task-definition revision updates.
	// Families are derived from configured native definitions, never the caller.
	for definition := range b.Definitions {
		if configured, ok := taskproof.DefinitionFamily(definition); ok && configured == familyARN {
			ctx = maintenance.WithParent(ctx, e.Group)
			family := familyARN[strings.LastIndexByte(familyARN, '/')+1:]
			observeStopped(ctx, e, code, family, true, false, event.ID, true)
			return nil
		}
	}
	return errors.New("ECS stop event task definition unrecognized")
}

func stoppedContext(ctx context.Context, stopped taskproof.StoppedDetail, family string, workflow, nativeReview bool, eventID string) context.Context {
	if workflow {
		ctx = logctx.With(ctx, "execution_arn", logctx.ExecutionARN(stopped.Group))
		if nativeReview || logctx.IsReviewWorkflow(stopped.Group) {
			ctx = logctx.ReviewExecution(ctx, stopped.Group)
		}
	} else if strings.HasPrefix(stopped.Group, "arn:") {
		ctx = logctx.With(ctx, "stack_arn", logctx.CloudFormationID(stopped.Group))
	}
	return logctx.With(ctx, logctx.TaskARN, logctx.LogTaskARN(stopped.Task),
		"task_definition_family", logctx.Token(family), "event_id", logctx.Token(eventID))
}

func observeStopped(ctx context.Context, stopped taskproof.StoppedDetail, code, family string, workflow, directAuth bool, eventID string, nativeReview bool) {
	if code == "TaskFailedToStart" {
		return
	}
	host, _ := stopped.Host()
	var last string
	if host == nil || json.Unmarshal(host.Last, &last) != nil || last != "STOPPED" {
		return
	}
	exitCode, _ := host.Exit()
	if exitCode == nil && !validStart(host.StartedAt) && !validStart(stopped.StartedAt) {
		return
	}

	taskReason, taskMissing := taskproof.StopReason(stopped.StoppedReason, stopped.Group)
	hostReason, hostMissing := taskproof.StopReason(host.Reason, stopped.Group)
	intentional := workflow && taskReason == taskproof.ReasonWorkflowEnded || directAuth && taskReason == taskproof.ReasonSignInEnded
	marStop := intentional || workflow && taskReason == taskproof.ReasonTaskStateAborted
	if exitCode != nil && *exitCode == 137 && !marStop && taskReason != taskproof.ReasonOutOfMemory && hostReason != taskproof.ReasonOutOfMemory {
		switch code {
		case "", "EssentialContainerExited":
			category := "not_reported"
			if taskReason == taskproof.ReasonEssentialContainerExited {
				category = taskReason
			} else if taskReason != "" || hostReason != "" || taskMissing == "not_categorised" || hostMissing == "not_categorised" {
				category = "uncategorized"
			}
			slog.WarnContext(stoppedContext(ctx, stopped, family, workflow, nativeReview, eventID), "task_kill_unexplained",
				"operation", "observe_stopped_task", "exit_code", *exitCode, "stop_code", logctx.Token(code), "reason", category)
		}
	}

	level := slog.LevelError
	var stoppedReason, containerReason string
	switch code {
	case "UserInitiated":
		if intentional {
			level, stoppedReason = slog.LevelWarn, taskReason
		}
	case "ServiceSchedulerInitiated", "SpotInterruption", "TerminationNotice":
		// The stop code provides independent evidence of an external stop.
	case "EssentialContainerExited":
		if taskReason == taskproof.ReasonOutOfMemory {
			stoppedReason = taskReason
		}
		if hostReason == taskproof.ReasonOutOfMemory {
			containerReason = hostReason
		}
		if stoppedReason == "" && containerReason == "" {
			return
		}
	default:
		return
	}
	var attrs []slog.Attr
	if code := logctx.Token(code); code != "" {
		attrs = append(attrs, slog.String("stop_code", code))
	}
	if task := logctx.ECSTaskARN(stopped.Task); task != "" {
		attrs = append(attrs, slog.String(logctx.TaskARN, task))
	}
	if family != "" && !nativeReview {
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
	slog.LogAttrs(ctx, level, "task_killed", attrs...)
}

func validStart(raw json.RawMessage) bool {
	var started time.Time
	return json.Unmarshal(raw, &started) == nil && !started.IsZero()
}
