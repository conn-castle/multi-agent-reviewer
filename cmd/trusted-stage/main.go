// trusted-stage is the preparation entrypoint in the existing trusted image.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type preparationInput struct {
	Request            string    `json:"request"`
	Execution          string    `json:"execution_arn"`
	ExecutionStartedAt time.Time `json:"execution_started_at"`
	StageStartedAt     time.Time `json:"stage_started_at"`
	RedriveCount       int32     `json:"redrive_count"`
}

func main() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		panic("preparation AWS configuration unavailable")
	}
	store, _, err := artifacts.LoadDefault(context.Background())
	if err != nil {
		panic("preparation artifact configuration unavailable")
	}
	parameters := ssm.NewFromConfig(cfg)
	workflows := sfn.NewFromConfig(cfg, func(o *sfn.Options) {
		o.Retryer = retry.NewStandard(func(r *retry.StandardOptions) { r.MaxAttempts = 3; r.MaxBackoff = time.Second })
	})
	lambda.Start(func(ctx context.Context, input preparationInput) (cloudstage.Outcome, error) {
		check := func(ctx context.Context) error {
			bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			out, err := workflows.DescribeExecution(bounded, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(input.Execution), IncludedData: st.IncludedDataMetadataOnly})
			if err != nil {
				return artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", input.Execution, err)
			}
			if out == nil || aws.ToString(out.ExecutionArn) != input.Execution || out.Status != st.ExecutionStatusRunning || aws.ToInt32(out.RedriveCount) != input.RedriveCount {
				return errors.New("preparation workflow is no longer running in this generation")
			}
			return nil
		}
		return handlePreparation(ctx, input, os.Getenv("MAR_PREPARE_MODE"), "/tmp", store, check, func(root string) cloudstage.Host {
			return cloudstage.Host{PrepareRoot: root, CapacityCheck: cloudstage.IsStorageExhausted, TokenRunner: func(token string) prepare.Runner { return scopedRunner(token, root, githubcli.Run) }, Mint: func(ctx context.Context, owner, repo string, _ bool) (string, error) {
				parameter := os.Getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")
				out, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(parameter), WithDecryption: aws.Bool(true)})
				if err != nil {
					return "", artifacts.ServiceFailure(ctx, "SSM", "GetParameter", parameter, err)
				}
				if out == nil || out.Parameter == nil || aws.ToString(out.Parameter.Value) == "" {
					return "", errors.New("preparation GitHub key unavailable")
				}
				app, _ := strconv.ParseInt(os.Getenv("MAR_GITHUB_APP_ID"), 10, 64)
				installation, _ := strconv.ParseInt(os.Getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
				return (githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: app, InstallationID: installation}}).Mint(ctx, repo, aws.ToString(out.Parameter.Value))
			}}
		})
	})
}

// Lambda serializes invocations in one environment. The poller is joined and
// Git command groups are terminated before the handler returns to that runtime.
func handlePreparation(ctx context.Context, input preparationInput, mode, scratch string, store artifacts.Store, check func(context.Context) error, makeHost func(string) cloudstage.Host) (out cloudstage.Outcome, err error) {
	failed := func(err error) (cloudstage.Outcome, error) {
		kind := "PreparationFailed"
		if errors.Is(err, cloudstage.ErrExecutionDeadline) {
			kind = cloudstage.ExecutionDeadlineFailure
		}
		var capacity *cloudstage.PrepareCapacity
		if ctx.Err() == nil && errors.As(err, &capacity) {
			kind = "PrepareCapacity"
		}
		return out, messages.InvokeResponse_Error{Type: kind, Message: reviewer.FailureMessage(err)}
	}
	if mode != "prepare" && mode != "fixture-prepare" {
		return failed(errors.New("invalid preparation mode"))
	}
	if input.Execution == "" || input.ExecutionStartedAt.IsZero() || input.StageStartedAt.IsZero() || input.RedriveCount < 0 || check == nil {
		return failed(errors.New("original preparation identity or budget missing"))
	}
	now := time.Now()
	if input.ExecutionStartedAt.After(now.Add(cloudstage.ExecutionClockSkewAllowance)) || input.StageStartedAt.After(now.Add(cloudstage.ExecutionClockSkewAllowance)) {
		return failed(failure.New("original preparation start timestamp exceeds the five-second clock skew allowance; verify the execution/stage timestamps and clock synchronization"))
	}
	hour := input.ExecutionStartedAt.Add(time.Hour)
	// An expired original hour takes priority even if an old stage ended earlier.
	if !now.Before(hour) {
		return out, messages.InvokeResponse_Error{Type: cloudstage.ExecutionDeadlineFailure, Message: "original review execution hour exhausted"}
	}
	runtime, ok := ctx.Deadline()
	if !ok {
		return failed(errors.New("preparation runtime deadline missing"))
	}
	localHour := now.Add(time.Hour)
	ctx, cancelLocal := context.WithDeadlineCause(ctx, localHour, cloudstage.ErrLocalExecutionCeiling)
	defer cancelLocal()
	ctx, cancelExecution := cloudstage.WithExecutionDeadline(ctx, hour)
	defer cancelExecution()
	// Keep canonical original-hour identity, including an earlier parent cap.
	hour, _ = cloudstage.ExecutionBound(ctx)
	deadline := input.StageStartedAt.Add(900 * time.Second)
	if localStage := now.Add(900 * time.Second); localStage.Before(deadline) {
		deadline = localStage
	}
	deadlineCause := context.DeadlineExceeded
	if localHour.Before(deadline) {
		deadline = localHour
		deadlineCause = cloudstage.ErrLocalExecutionCeiling
	}
	if !hour.After(deadline) {
		deadline = hour
		deadlineCause = cloudstage.ErrExecutionDeadline
	}
	if runtime.Before(deadline) {
		deadline = runtime
		deadlineCause = context.DeadlineExceeded
	}
	// Retain the existing exit reserve, with the actual timer's cause. Nested
	// service deadlines and poller cancellation cannot impersonate that timer.
	ctx, cancel := context.WithDeadlineCause(ctx, deadline.Add(-5*time.Second), deadlineCause)
	defer cancel()
	if ctx.Err() != nil {
		return failed(context.Cause(ctx))
	}
	ctx, stop := context.WithCancelCause(ctx)
	if err := preparationCheckError(ctx, check(ctx)); err != nil {
		stop(err)
		return failed(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if err := preparationCheckError(ctx, check(ctx)); err != nil {
					stop(err)
					return
				}
			}
		}
	}()
	defer func() { stop(context.Canceled); <-done }()
	request, decodeErr := cloudstage.DecodePrepare([]byte(input.Request))
	if decodeErr != nil {
		return failed(decodeErr)
	}
	guarded := checkedStore{Store: store, check: check, timingPrefix: artifacts.RunPrefix(request.RunID) + "/preparation/timing/"}
	host := cloudstage.Host{Store: guarded, CheckAlive: check}
	replayed, err := cloudstage.ReplayPreparation(ctx, []byte(input.Request), host)
	if err != nil {
		return failed(err)
	}
	if replayed {
		if err := preparationCheckError(ctx, check(ctx)); err != nil {
			return failed(err)
		}
		return cloudstage.Outcome{Status: cloudstage.StatusRecorded, Classification: "success"}, nil
	}
	if err := cleanWorkspaces(scratch); err != nil {
		return failed(errors.New("preparation workspace cleanup failed"))
	}
	root, err := os.MkdirTemp(scratch, "mar-prepare-")
	if err != nil {
		host.CapacityCheck = cloudstage.IsStorageExhausted
		return failed(cloudstage.ClassifyPreparationCapacity(ctx, []byte(input.Request), host, scratch, err))
	}
	defer func() {
		if cleanup := os.RemoveAll(root); cleanup != nil {
			attrs := []any{"run_id", request.RunID, "workspace", root, "error_type", fmt.Sprintf("%T", cleanup)}
			var pathError *os.PathError
			if errors.As(cleanup, &pathError) {
				attrs = append(attrs, "operation", pathError.Op, "cause", pathError.Err)
			}
			slog.ErrorContext(context.WithoutCancel(ctx), "preparation_workspace_cleanup_failed", attrs...)
			if err == nil {
				err = messages.InvokeResponse_Error{Type: "PreparationFailed", Message: "preparation workspace cleanup failed"}
			} else {
				var primary messages.InvokeResponse_Error
				if errors.As(err, &primary) {
					primary.Message += "; preparation workspace cleanup failed"
					err = primary
				}
			}
		}
	}()
	host = makeHost(root)
	host.Store = guarded
	host.CheckAlive = check
	if mode == "prepare" {
		out, err = cloudstage.Prepare(ctx, []byte(input.Request), host)
	} else {
		out, err = cloudstage.FixturePrepare(ctx, []byte(input.Request), host)
	}
	if err == nil {
		err = preparationCheckError(ctx, check(ctx))
	}
	if err != nil {
		return failed(err)
	}
	return out, nil
}

type checkedStore struct {
	artifacts.Store
	check func(context.Context) error
	// Only this invocation’s append-only timing records bypass product liveness.
	timingPrefix string
}

func (s checkedStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if s.timingPrefix != "" && strings.HasPrefix(key, s.timingPrefix) {
		return s.Store.PutImmutable(ctx, bucket, key, body, size, sum, kind)
	}
	if err := s.check(ctx); err != nil {
		return err
	}
	return s.Store.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

// Preserve the optional authoritative existence probe used by replay/fallback.
func (s checkedStore) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	present, probed, err := artifacts.ProbeExists(ctx, s.Store, bucket, key)
	if err != nil {
		return false, err
	}
	if !probed {
		return false, errors.New("preparation store cannot prove object absence")
	}
	return present, nil
}

func scopedRunner(token, root string, run githubcli.Runner) githubcli.Runner {
	return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		var env []string
		for _, pair := range opts.Env {
			key, _, _ := strings.Cut(pair, "=")
			switch key {
			case "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "HOME", "GH_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TMPDIR":
				continue
			}
			env = append(env, pair)
		}
		opts.ManageProcessGroup = true
		opts.Env = append(env, "GH_TOKEN="+token, "HOME="+root, "GH_CONFIG_DIR="+root+"/gh", "XDG_CONFIG_HOME="+root+"/xdg", "XDG_STATE_HOME="+root+"/state", "TMPDIR="+root)
		return run(ctx, name, args, opts)
	}
}

func cleanWorkspaces(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "mar-prepare-") {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || !ok || owner.Uid != uint32(os.Geteuid()) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// Plain context signals from the supplied check belong to this operation's
// context. Wrapped dependency timeouts need their own recorded cause; a later
// cleanup deadline must not give them the original-hour label.
func preparationCheckError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil && err == ctx.Err() {
		return errors.Join(err, context.Cause(ctx))
	}
	return err
}
