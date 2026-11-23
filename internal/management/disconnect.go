package management

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func (c *Connections) Disconnect(ctx context.Context, expected string, now time.Time) error {
	current, err := c.current(ctx)
	if err != nil {
		return err
	}
	if current.Connection == nil || current.Connection.ID != expected {
		return errAttemptStale
	}
	view, err := c.status(ctx, current, now)
	if err != nil {
		return err
	}
	// Join an uncertain removal launch with its exact name/input. Never
	// replace a running approval: its native writer may still be alive.
	if !(current.Connection.Operation == "disconnect" && view.Resume) {
		if !view.Disconnect {
			return errAttemptStale
		}
		id, err := artifacts.NewID()
		if err != nil {
			return err
		}
		handoffID, err := hosted.NewHandoffID()
		if err != nil {
			return err
		}
		retired := *current.Connection
		retired.Retired = nil
		next := Record{Connection: &ConnectionAttempt{Operation: "disconnect", Retired: &retired, Provider: c.provider(), ID: id, HandoffID: handoffID, Machine: c.Machine, Created: now.Unix(), ResultParameter: cloudstage.AuthHandoffPrefix + "/ui-" + c.provider() + "/" + id + "/result"}}
		raw, _ := json.Marshal(next.Connection.request())
		next.Connection.Input = string(raw)
		if err := c.Store.Replace(ctx, c.key(), "current", current, next); err != nil {
			if errors.Is(err, ErrExists) {
				return errAttemptStale
			}
			return fail("connection_disconnect_record_failed", "Disconnect could not be recorded", err)
		}
		current = next
	}
	// Retire the replaced attempt's approval material only after winning the
	// conditional mutation. Deletion is idempotent, so a retry after a failed
	// cleanup repeats it before starting the removal task.
	if retired := current.Connection.Retired; retired != nil {
		handoff, err := c.handoff(*retired)
		if err != nil {
			return err
		}
		if err := handoff.Cleanup(ctx); err != nil {
			return err
		}
		if err := handoff.ForgetResult(ctx); err != nil {
			return err
		}
	}
	logctx.Phase(logctx.With(ctx, logctx.Provider, c.provider(), "attempt_id", logctx.Token(current.Connection.ID), "execution_arn", logctx.ExecutionFor(c.Machine, current.Connection.ID)), "launch_disconnect_workflow")
	_, err = c.Executions.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(current.Connection.ID), Input: aws.String(current.Connection.Input)})
	var exists *types.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		return nil
	}
	if err != nil {
		return failAttempt("connection_disconnect_start_unconfirmed", "Disconnect start could not be confirmed; retry the same attempt", current.Connection.ID, err)
	}
	return nil
}
