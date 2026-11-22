package ecscompletion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacapacity"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Root holds the capability only in root memory. It is never an environment
// assignment, log field, command argument, or retained completion artifact.
type Root struct{ capability, broker string }

const completionBudget = 15 * time.Second

// Begin is called before native work. The hard exit bounds root even if a
// cancelled SDK or deferred cleanup hangs after early completion. It shares
// PR1's original deadline transport and the original SFN stage entry bound.
func Begin(ctx context.Context) (context.Context, func(), *Root, error) {
	token, broker := os.Getenv(TokenEnv), os.Getenv(BrokerEnv)
	_ = os.Unsetenv(TokenEnv)
	if token == "" && broker == "" {
		return ctx, func() {}, nil, nil
	}
	if token == "" || broker == "" || os.Geteuid() != 0 {
		return ctx, func() {}, nil, errors.New("trusted ECS completion configuration is invalid")
	}
	deadline, err := time.Parse(time.RFC3339Nano, os.Getenv(DeadlineEnv))
	if err != nil || !time.Now().Before(deadline) {
		return ctx, func() {}, nil, errors.New("trusted ECS completion deadline expired or invalid")
	}
	deadlineCause := context.DeadlineExceeded
	if v := os.Getenv("MAR_EXECUTION_DEADLINE"); v != "" {
		original, err := time.Parse(time.RFC3339Nano, v)
		if err != nil || !time.Now().Before(original) {
			return ctx, func() {}, nil, errors.New("original review execution deadline expired or invalid")
		}
		if !original.After(deadline) {
			deadline = original
			deadlineCause = cloudstage.ErrExecutionDeadline
		}
	}
	if deadline.After(time.Now().Add(time.Hour)) {
		return ctx, func() {}, nil, errors.New("trusted ECS completion deadline exceeds original hour")
	}
	// The callback cap must retain the original hour's cause when it binds;
	// a shorter native/stage deadline keeps its own ordinary failure cause.
	bounded, cancel := context.WithDeadlineCause(ctx, deadline, deadlineCause)
	// Timing must leave the existing callback budget plus a stdout/exit margin.
	// Use the effective bound: the parent can be earlier than the hard timer.
	effective, _ := bounded.Deadline()
	bounded = telemetry.WithDiagnosticDeadline(bounded, effective.Add(-completionBudget-time.Second))
	if deadlineCause == cloudstage.ErrExecutionDeadline {
		bounded = logctx.WithStopCause(bounded, "execution_deadline", deadlineCause)
	} else {
		bounded = logctx.WithDeadlineStopReason(bounded, ctx, "completion_deadline")
	}
	// Native work ends a reserve before the bound, so its shutdown can finish.
	bounded = cloudstage.WithNativeDeadline(bounded, effective.Add(-reviewer.CompletionReserve))
	timer := time.AfterFunc(time.Until(deadline), func() {
		logctx.StopRequested(bounded, "completion_deadline", "own_process")
		os.Exit(1)
	})
	return bounded, func() { timer.Stop(); cancel() }, &Root{capability: capability(token), broker: broker}, nil
}

// Complete reports the committed result for this task. taskARN is the
// container's task identity reader; Complete calls it within its own budget.
func (r *Root) Complete(ctx context.Context, taskARN func(context.Context) (string, error), mode string, raw []byte) error {
	if r == nil {
		return nil
	}
	work, cancel := context.WithTimeout(ctx, completionBudget)
	defer cancel()
	if err := reviewer.VerifyContainerNativeTerminated(); err != nil {
		return failure.Wrap("native termination proof failed before ECS completion", err)
	}
	arn, err := taskARN(work)
	if err != nil || arn == "" {
		return failure.Wrap("canonical task identity unavailable before ECS completion", err)
	}
	cfg, err := awsbody.LoadConfig(work)
	if err != nil {
		return failure.Wrap("trusted ECS completion client unavailable", err)
	}
	store, _, err := artifacts.LoadDefault(work)
	if err != nil {
		return failure.Wrap("trusted ECS completion result store unavailable", err)
	}
	sum, err := cloudstage.CompletionResult(work, mode, raw, store)
	if err != nil {
		return failure.Wrap("exact committed result unavailable before ECS completion", err)
	}
	payload, err := json.Marshal(Request{TaskARN: arn, Capability: r.capability, NativeTerminated: true, ResultSHA256: sum})
	if err != nil {
		return failure.Wrap("trusted ECS completion request invalid", err)
	}
	defer clear(payload)
	out, err := lambdacapacity.Invoke(work, lambda.NewFromConfig(cfg), &lambda.InvokeInput{FunctionName: aws.String(r.broker), Payload: payload})
	if err != nil || out == nil || out.FunctionError != nil || out.StatusCode != 200 {
		return failure.Wrap("trusted ECS completion delivery failed; awaiting native sync failure path", err)
	}
	var got Result
	if err = json.Unmarshal(out.Payload, &got); err != nil || got.TaskARN != arn || got.Stage != mode || got.ResultSHA256 != sum {
		return failure.Wrap("trusted ECS completion acknowledgement invalid", err)
	}
	return nil
}
