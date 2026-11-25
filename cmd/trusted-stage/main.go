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
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/trustedworkflow"
)

func main() {
	mode := os.Getenv("MAR_HANDLER_MODE")
	component := "trusted-stage"
	if mode == "prepare" || mode == "fixture-prepare" {
		component = mode
	}
	logctx.Start(os.Stdout, component)
	cfg, err := awsbody.LoadConfig(context.Background())
	if err != nil {
		preparationStartupFailed("aws_config_unavailable", err)
		os.Exit(1)
	}
	if cfg.Region == "" {
		preparationStartupFailed("region_missing", nil)
		os.Exit(1)
	}
	store, _, err := artifacts.LoadDefault(context.Background())
	if err != nil {
		preparationStartupFailed("artifact_config_unavailable", err)
		os.Exit(1)
	}
	if component == "trusted-stage" {
		preparationStartupFailed("handler_mode_invalid", nil)
		os.Exit(1)
	}
	lambda.Start(invocation(mode, cfg, store, os.Getenv("MAR_LIFECYCLE_TABLE")))
}

func preparationStartupFailed(reason string, err error) {
	attrs := []any{"reason", reason}
	if err != nil {
		attrs = append(attrs, "error_type", fmt.Sprintf("%T", err))
	}
	slog.Error("preparation_startup_failed", attrs...)
}

func invocation(mode string, cfg aws.Config, store artifacts.Store, table string) lambda.Handler {
	workflows := sfn.NewFromConfig(cfg, func(o *sfn.Options) {
		o.Retryer = retry.NewStandard(func(r *retry.StandardOptions) { r.MaxAttempts = 3; r.MaxBackoff = time.Second })
	})
	parameters := ssm.NewFromConfig(cfg)
	return logctx.LambdaWithStart(maintenance.Wrap(func(ctx context.Context, input preparationInput) (preparationResponse, error) {
		check := trustedworkflow.Checker{API: workflows, Identity: input.Identity()}.Check
		return preparationInvocation(ctx, input, mode, "/tmp", store, check, func(root string) cloudstage.Host {
			return cloudstage.Host{PrepareRoot: root, CapacityCheck: cloudstage.IsStorageExhausted, TokenRunner: func(token string) prepare.Runner { return scopedRunner(token, root, githubcli.Run) }, Mint: func(ctx context.Context, owner, repo string, _ bool) (string, error) {
				return mintGitHubToken(ctx, parameters, owner, repo)
			}}
		})
	}, cfg, table))
}

type preparationInput = trustedworkflow.StageInput

// Lambda serializes invocations in one environment. The poller is joined and
// Git command groups are terminated before the handler returns to that runtime.
func handlePreparation(ctx context.Context, input preparationInput, mode, scratch string, store artifacts.Store, check func(context.Context) error, makeHost func(string) cloudstage.Host) (out cloudstage.Outcome, err error) {
	phase := "validate_preparation_request"
	failed := func(err error) (cloudstage.Outcome, error) {
		if phase != "" {
			attrs := append(cloudstage.StageLogAttrs([]byte(input.Request)), "phase", phase,
				"detail", reviewer.FailureMessage(err), logctx.CauseOf(err).Attr())
			slog.ErrorContext(ctx, "preparation_invocation_failed", attrs...)
		}
		kind := "PreparationFailed"
		if errors.Is(err, cloudstage.ErrExecutionDeadline) {
			kind = cloudstage.ExecutionDeadlineFailure
		}
		if errors.Is(err, stage.ErrSnapshotUnavailable) {
			kind = stage.SnapshotUnavailableFailure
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
	if input.Execution == "" || input.ExecutionDeadline == "" || input.StageStartedAt.IsZero() || input.RedriveCount < 0 || check == nil {
		return failed(errors.New("original preparation identity or budget missing"))
	}
	phase = "original_budget"
	runtime, ok := ctx.Deadline()
	ctx, cancelExecution, err := originalContext(ctx, input)
	defer cancelExecution()
	if err != nil {
		return failed(err)
	}
	if !ok {
		return failed(errors.New("preparation runtime deadline missing"))
	}
	deadline, reason, cause := stageDeadline(ctx, runtime, input.StageStartedAt, 900*time.Second, 5*time.Second)
	// Keep the final generation/liveness check's canonical request budget.
	ctx = telemetry.WithDiagnosticDeadline(ctx, deadline.Add(-trustedworkflow.CheckTimeout))
	bounded, cancel := context.WithDeadlineCause(ctx, deadline, cause)
	if cause == context.DeadlineExceeded {
		ctx = logctx.WithDeadlineStopReason(bounded, ctx, reason)
	} else {
		ctx = logctx.WithStopCause(bounded, reason, cause)
	}
	defer cancel()
	if ctx.Err() != nil {
		return failed(context.Cause(ctx))
	}
	ctx = cloudstage.WorkContext(ctx, mode, []byte(input.Request), input.Execution)
	preparationCheck := check
	phase = "verify_workflow_liveness"
	logctx.Phase(ctx, phase)
	guard, err := trustedworkflow.Start(ctx, func(checkCtx context.Context) error {
		return trustedCheckError(checkCtx, preparationCheck(checkCtx))
	}, trustedworkflow.PollInterval)
	if err != nil {
		return failed(err)
	}
	defer guard.Stop()
	ctx = guard.Context
	check = guard.Check
	phase = "decode_request"
	request, decodeErr := cloudstage.DecodePrepare([]byte(input.Request))
	if decodeErr != nil {
		return failed(decodeErr)
	}
	guarded := checkedStore{Store: store, check: check}
	host := cloudstage.Host{Store: guarded, CheckAlive: check}
	// A committed replay must succeed even when local scratch cannot be
	// cleaned or allocated. It also returns the original bare replay response.
	// The stages recheck after workspace setup and share that check with ECS.
	phase = "verify_preparation_replay"
	replayed, err := cloudstage.ReplayPreparation(ctx, []byte(input.Request), host)
	if err != nil {
		return failed(err)
	}
	if replayed {
		phase = "verify_workflow_liveness"
		if err := trustedCheckError(ctx, check(ctx)); err != nil {
			return failed(err)
		}
		slog.InfoContext(ctx, "work_skipped", "operation", "prepare_snapshot", "reason", "preparation_already_committed")
		return cloudstage.Outcome{Status: cloudstage.StatusRecorded, Classification: "success"}, nil
	}
	phase = "cleanup_workspaces"
	if err := cleanWorkspaces(scratch); err != nil {
		return failed(errors.New("preparation workspace cleanup failed"))
	}
	phase = "create_workspace"
	root, err := os.MkdirTemp(scratch, "mar-prepare-")
	if err != nil {
		host.CapacityCheck = cloudstage.IsStorageExhausted
		return failed(cloudstage.ClassifyPreparationCapacity(ctx, []byte(input.Request), host, scratch, failure.Wrap("preparation workspace could not be created", err)))
	}
	defer func() {
		if cleanup := os.RemoveAll(root); cleanup != nil {
			attrs := []any{"run_id", request.RunID, "workspace", root, "error_type", fmt.Sprintf("%T", cleanup), logctx.CauseOf(cleanup).Attr()}
			var pathError *os.PathError
			if errors.As(cleanup, &pathError) {
				attrs = append(attrs, "operation", pathError.Op)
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
	phase = "" // The stage logs its own failure.
	host = makeHost(root)
	host.Store = guarded
	host.CheckAlive = check
	if mode == "prepare" {
		out, err = cloudstage.Prepare(ctx, []byte(input.Request), host)
	} else {
		out, err = cloudstage.FixturePrepare(ctx, []byte(input.Request), host)
	}
	if err == nil {
		phase = "verify_workflow_liveness"
		err = trustedCheckError(ctx, check(ctx))
	}
	if err != nil {
		return failed(err)
	}
	return out, nil
}

type checkedStore struct {
	artifacts.Store
	check func(context.Context) error
}

func (s checkedStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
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

func mintGitHubToken(ctx context.Context, parameters *ssm.Client, owner, repo string) (string, error) {
	parameter := os.Getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")
	out, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(parameter), WithDecryption: aws.Bool(true)})
	if err != nil {
		return "", artifacts.ServiceFailure(ctx, "SSM", "GetParameter", parameter, err)
	}
	if out == nil || out.Parameter == nil || aws.ToString(out.Parameter.Value) == "" {
		return "", failure.New("GitHub key unavailable")
	}
	app, _ := strconv.ParseInt(os.Getenv("MAR_GITHUB_APP_ID"), 10, 64)
	installation, _ := strconv.ParseInt(os.Getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: app, InstallationID: installation}}
	return client.Mint(ctx, repo, aws.ToString(out.Parameter.Value))
}

// Plain context signals from the supplied check belong to this operation's
// context. Wrapped dependency timeouts need their own recorded cause; a later
// cleanup deadline must not give them the original-hour label.
func trustedCheckError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil && err == ctx.Err() {
		return errors.Join(err, context.Cause(ctx))
	}
	return err
}
