// Package trustedworkflow cancels trusted Lambda work when its owning Standard
// workflow stops. It grants no execution or callback authority to native work.
package trustedworkflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"

	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const PollInterval = time.Second
const CheckTimeout = 5 * time.Second

type Identity struct {
	Execution    string `json:"execution"`
	RedriveCount int32  `json:"redrive_count"`
}

// StageInput is the SFN-owned preparation invocation contract.
// Unknown fields, including the superseded execution_started_at, fail closed.
type StageInput struct {
	Request           string    `json:"request"`
	Execution         string    `json:"execution_arn"`
	ExecutionDeadline string    `json:"execution_deadline"`
	StageStartedAt    time.Time `json:"stage_started_at"`
	RedriveCount      int32     `json:"redrive_count"`
}

func (i StageInput) Identity() Identity {
	return Identity{Execution: i.Execution, RedriveCount: i.RedriveCount}
}
func (i *StageInput) UnmarshalJSON(raw []byte) error {
	type wire StageInput
	var decoded wire
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return err
	}
	*i = StageInput(decoded)
	return nil
}

type Describer interface {
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}

type Checker struct {
	API      Describer
	Identity Identity
}

func (c Checker) Check(ctx context.Context) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	a, err := arn.Parse(c.Identity.Execution)
	parts := strings.Split(a.Resource, ":")
	if err != nil || a.Service != "states" || a.Region == "" || len(a.AccountID) != 12 || len(parts) != 3 || parts[0] != "execution" || parts[1] == "" || parts[2] == "" || c.Identity.RedriveCount < 0 || c.API == nil {
		return failure.New("trusted workflow execution identity missing or invalid")
	}
	checkCtx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	out, err := c.API.DescribeExecution(checkCtx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(c.Identity.Execution), IncludedData: types.IncludedDataMetadataOnly})
	if err != nil {
		return artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", c.Identity.Execution, err)
	}
	if out == nil || aws.ToString(out.ExecutionArn) != c.Identity.Execution {
		return failure.New("trusted workflow canonical execution identity unavailable")
	}
	if out.Status != types.ExecutionStatusRunning {
		switch out.Status {
		case types.ExecutionStatusAborted, types.ExecutionStatusFailed, types.ExecutionStatusTimedOut, types.ExecutionStatusSucceeded, types.ExecutionStatusPendingRedrive:
			return failure.New("trusted workflow is not running: " + string(out.Status))
		default:
			return failure.New("trusted workflow canonical status unavailable")
		}
	}
	if aws.ToInt32(out.RedriveCount) != c.Identity.RedriveCount {
		return failure.New("trusted workflow execution generation changed")
	}
	return nil
}

// Guard owns one bounded poller. Stop cancels and joins it before the handler
// returns; Check also reads canonical status at each irreversible boundary.
type Guard struct {
	Context context.Context
	check   func(context.Context) error
	cancel  context.CancelCauseFunc
	done    chan struct{}
	mu      sync.Mutex
	parent  context.Context
	// lost is the failure of the guard's own check, kept only when the parent
	// was still live both before and after the guard cancelled.
	lost atomic.Pointer[error]
}

func Start(ctx context.Context, check func(context.Context) error, interval time.Duration) (*Guard, error) {
	if check == nil {
		return nil, failure.New("trusted workflow checker missing")
	}
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	g := &Guard{check: check, cancel: cancel, done: make(chan struct{}), parent: parent}
	g.Context = logctx.WithStopReason(ctx, "liveness_lost", func(_ context.Context, cause error) bool {
		lost := g.lost.Load()
		return lost != nil && errors.Is(cause, *lost)
	})
	if err := g.Check(ctx); err != nil {
		cancel(err)
		return nil, err
	}
	if interval <= 0 {
		interval = PollInterval
	}
	go func() {
		defer close(g.done)
		timer := time.NewTicker(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if g.Check(ctx) != nil {
					return
				}
			}
		}
	}()
	return g, nil
}
func (g *Guard) Check(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Context.Err() != nil {
		return context.Cause(g.Context)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err := g.check(ctx); err != nil {
		// Record before cancelling: a stop site woken by the cancel reads it.
		live := g.parent.Err() == nil
		if live {
			g.lost.Store(&err)
		}
		g.cancel(err)
		if live && g.parent.Err() != nil {
			// The parent ended around the cancel, so which cause won is
			// unknown; no reason is better than a wrong one.
			g.lost.Store(nil)
		}
		return err
	}
	if g.Context.Err() != nil {
		return context.Cause(g.Context)
	}
	return nil
}
func (g *Guard) Stop() { g.cancel(context.Canceled); <-g.done }
