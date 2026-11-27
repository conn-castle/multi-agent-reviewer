package hosted

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const maxAuthResponseBytes = 4096

const (
	hostedAuthTimeout = 15 * time.Minute
	cleanupTimeout    = 10 * time.Second
)

type AuthOptions struct {
	Provider   string
	SetupToken string
	Stdout     io.Writer
	// Cancellation closes ResponseReader to interrupt a pending input read.
	ResponseReader io.ReadCloser
	// Progress, when set, receives the attempt ID and ECS task ARN as soon as
	// the auth task is running, so the operator can correlate the task's
	// provider_auth_progress logs before the login finishes or fails.
	Progress func(attemptID, taskARN string)
}

// AuthFailureReason is the stable step that failed during a hosted login.
func AuthFailureReason(err error) string {
	var typed *authFailure
	if errors.As(err, &typed) {
		return typed.reason
	}
	return "authentication_failed"
}

type authFailure struct {
	reason string
	cause  error
}

func (e *authFailure) Error() string    { return reviewer.FailureMessage(e.cause) }
func (e *authFailure) Unwrap() error    { return e.cause }
func (e *authFailure) AuthoredFailure() {}

func Authenticate(ctx context.Context, opts AuthOptions, clients Clients, outputs Outputs) (resultErr error) {
	reason := "provider_invalid"
	defer func() {
		if resultErr != nil {
			resultErr = &authFailure{reason: reason, cause: resultErr}
		}
	}()
	authCtx, cancel := context.WithTimeout(ctx, hostedAuthTimeout)
	defer cancel()
	ctx = authCtx

	providers, err := reviewer.SelectIDs([]string{opts.Provider})
	if err != nil {
		return err
	}
	provider := providers[0]
	if provider == reviewer.Claude {
		reason = "setup_token_store_failed"
		logctx.Phase(ctx, "commit_credentials", "command", "hosted-auth", logctx.Provider, provider)
		return writeClaudeToken(ctx, clients.SSM, outputs.ClaudeSetupTokenParameter, opts.SetupToken)
	}
	reason = "task_unconfigured"
	task, ok := outputs.Auth[provider]
	if !ok || task.TaskDefinition == "" {
		return failure.New("hosted auth task is not configured for " + provider + "; update this installation")
	}
	if outputs.LifecycleTable == "" || clients.Barrier == nil {
		return failure.New("hosted auth requires the lifecycle table; check the installation outputs")
	}
	reason = "active_auth_check_failed"
	if err := rejectActiveAuth(ctx, clients.ECS, outputs); err != nil {
		return err
	}
	reason = "attempt_creation_failed"
	attemptID, err := artifacts.NewID()
	if err != nil {
		return err
	}
	// Service failure records from here on carry the attempt's correlation.
	ctx = logctx.With(ctx, "provider", provider, "attempt_id", attemptID)
	reason = "handoff_creation_failed"
	handoffID, err := NewHandoffID()
	if err != nil {
		return err
	}
	prefix := strings.TrimSuffix(outputs.AuthHandoffPrefix, "/")
	if prefix == "" {
		prefix = cloudstage.AuthHandoffPrefix
	}
	checkpoint := prefix + "/" + attemptID + "/checkpoint"
	response := prefix + "/" + attemptID + "/response"
	req := cloudstage.AuthRequest{
		Provider:            provider,
		AttemptID:           attemptID,
		HandoffID:           handoffID,
		CheckpointParameter: checkpoint,
	}
	if provider == reviewer.Antigravity {
		req.ResponseParameter = response
	}
	reason = "request_encoding_failed"
	raw, err := json.Marshal(req)
	if err != nil {
		return failure.Wrap("auth request could not be encoded", err)
	}
	reason = "task_start_failed"
	token := sha256.Sum256([]byte("hosted-auth/" + attemptID))
	request := &ecs.RunTaskInput{
		ClientToken:    aws.String(hex.EncodeToString(token[:])),
		StartedBy:      aws.String(hex.EncodeToString(token[:])[:36]),
		Cluster:        aws.String(outputs.ClusterName),
		TaskDefinition: aws.String(task.TaskDefinition),
		LaunchType:     ecstypes.LaunchTypeFargate,
		NetworkConfiguration: &ecstypes.NetworkConfiguration{
			AwsvpcConfiguration: &ecstypes.AwsVpcConfiguration{
				Subnets:        task.Subnets,
				SecurityGroups: task.SecurityGroups,
				AssignPublicIp: ecstypes.AssignPublicIpEnabled,
			},
		},
		Overrides: &ecstypes.TaskOverride{
			ContainerOverrides: []ecstypes.ContainerOverride{{
				Name: aws.String("host"),
				Environment: []ecstypes.KeyValuePair{{
					Name:  aws.String(cloudstage.RequestEnv),
					Value: aws.String(string(raw)),
				}},
			}},
		},
	}
	logctx.Phase(ctx, "launch_sign_in_task", "command", "hosted-auth")
	run, err := (maintenance.Store{API: clients.Barrier, Table: outputs.LifecycleTable}).RunTask(ctx, clients.ECS, request)
	if err != nil {
		return serviceFailure(ctx, "hosted auth task could not be started", "ECS", "RunTask", task.TaskDefinition, err)
	}
	taskARN, startErr := taskARNFromRun(run)
	if startErr != nil {
		return startErr
	}
	ctx = logctx.With(ctx, "task_arn", taskARN)
	if opts.Progress != nil {
		opts.Progress(attemptID, taskARN)
	}
	reason = "handoff_setup_failed"
	handoff, err := authhandoff.New(clients.SSM, authhandoff.Binding{
		Provider:            provider,
		AttemptID:           attemptID,
		HandoffID:           handoffID,
		CheckpointParameter: checkpoint,
		ResponseParameter:   req.ResponseParameter,
	})
	if err != nil {
		return abortAuthTask(ctx, nil, clients.ECS, outputs.ClusterName, taskARN, err)
	}
	reason = "task_observation_failed"
	observeErr := observeAuth(ctx, handoff, opts, taskARN, clients, outputs.ClusterName)
	if observeErr != nil {
		return abortAuthTask(ctx, handoff, clients.ECS, outputs.ClusterName, taskARN, observeErr)
	}
	reason = "task_wait_failed"
	waitErr := waitTaskStop(ctx, clients.ECS, outputs.ClusterName, taskARN)
	if waitErr != nil {
		return abortAuthTask(ctx, handoff, clients.ECS, outputs.ClusterName, taskARN, waitErr)
	}
	reason = "handoff_cleanup_failed"
	return cleanupHandoff(ctx, handoff)
}

// cleanupContext bounds cleanup after parent ends; it keeps parent's
// correlation values but not its cancellation.
func cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
}

func cleanupHandoff(parent context.Context, handoff *authhandoff.Handoff) error {
	ctx, cancel := cleanupContext(parent)
	defer cancel()
	return handoff.Cleanup(ctx)
}

func abortAuthTask(ctx context.Context, handoff *authhandoff.Handoff, api ECSAPI, cluster, arn string, cause error) error {
	stopErr := stopAuthTask(ctx, api, cluster, arn)
	var cleanErr error
	if handoff != nil {
		cleanErr = cleanupHandoff(ctx, handoff)
	}
	if stopErr == nil && cleanErr == nil {
		return cause
	}
	// The primary cause leads the authored message and stays first in the
	// joined chain, so neither the detail nor errors.Is/As lose it to the
	// secondary stop or cleanup failure.
	message := reviewer.FailureMessage(cause)
	if stopErr != nil {
		message += "; stop also failed: " + reviewer.FailureMessage(stopErr)
	}
	if cleanErr != nil {
		message += "; cleanup also failed: " + reviewer.FailureMessage(cleanErr)
	}
	return failure.Wrap(message, errors.Join(cause, stopErr, cleanErr))
}

// endedOr returns interrupted(ctx) when the auth context has ended and err
// otherwise, so a DescribeTasks or SSM call cut short by the 15-minute
// deadline or an operator interrupt is reported as that, not as a service
// failure.
func endedOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return interrupted(ctx)
	}
	return err
}

// interrupted describes why the caller's context ended the auth wait: the
// fixed hosted auth deadline or an operator interrupt. The context error stays
// reachable for errors.Is.
func interrupted(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return failure.Wrap("hosted authentication did not complete within "+hostedAuthTimeout.String(), ctx.Err())
	}
	return failure.Wrap("hosted authentication was interrupted", ctx.Err())
}

func stopAuthTask(parent context.Context, api ECSAPI, cluster, arn string) error {
	if api == nil || arn == "" {
		return nil
	}
	ctx, cancel := cleanupContext(parent)
	defer cancel()
	state, err := inspectAuthTask(ctx, api, cluster, arn)
	if err == nil && state.stopped {
		return nil
	}
	logctx.StopTaskRequested(ctx, "sign_in_ended", arn)
	_, stopErr := api.StopTask(ctx, &ecs.StopTaskInput{
		Cluster: aws.String(cluster),
		Task:    aws.String(arn),
		Reason:  aws.String(logctx.HostedAuthECSStopReason),
	})
	if stopErr != nil {
		return serviceFailure(ctx, "hosted auth task could not be stopped", "ECS", "StopTask", arn, stopErr)
	}
	return nil
}

func taskARNFromRun(run *ecs.RunTaskOutput) (string, error) {
	if run == nil || len(run.Failures) > 0 {
		return "", failure.New("hosted auth task could not be started; ECS reported a placement failure")
	}
	if len(run.Tasks) == 0 || aws.ToString(run.Tasks[0].TaskArn) == "" {
		return "", failure.New("hosted auth task could not be started; ECS returned no task")
	}
	return aws.ToString(run.Tasks[0].TaskArn), nil
}

func writeClaudeToken(ctx context.Context, api SSMAPI, name, token string) error {
	token = strings.TrimSpace(token)
	if name == "" {
		return failure.New("the Claude setup-token parameter is not configured; update this installation")
	}
	if token == "" {
		return failure.New("the Claude setup token is required on stdin")
	}
	// A malformed value must never replace a working hosted credential.
	if !reviewer.ValidClaudeSetupToken(token) {
		return failure.New("the Claude setup token is invalid")
	}
	_, err := api.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(name),
		Type:      ssmtypes.ParameterTypeSecureString,
		Value:     aws.String(token),
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return serviceFailure(ctx, "the Claude setup token could not be stored", "SSM", "PutParameter", name, err)
	}
	return nil
}

func observeAuth(ctx context.Context, handoff *authhandoff.Handoff, opts AuthOptions, taskARN string, clients Clients, cluster string) error {
	for {
		state, err := inspectAuthTask(ctx, clients.ECS, cluster, taskARN)
		if err != nil {
			return endedOr(ctx, err)
		}
		if state.failed {
			return state.failure()
		}
		checkpoint, found, err := handoff.TakeCheckpoint(ctx)
		if err != nil {
			return endedOr(ctx, err)
		}
		if found {
			if opts.Stdout != nil {
				fmt.Fprintln(opts.Stdout, "Open this verification URL:")
				fmt.Fprintln(opts.Stdout, checkpoint.URL)
				if checkpoint.Code != "" {
					fmt.Fprintln(opts.Stdout, "Device code:", checkpoint.Code)
				}
			}
			if checkpoint.ResponseShape == "authorization-code" {
				if opts.ResponseReader == nil {
					return failure.New("authorization response is missing")
				}
				stopClose := context.AfterFunc(ctx, func() { _ = opts.ResponseReader.Close() })
				line, err := readResponseLine(opts.ResponseReader, maxAuthResponseBytes)
				stopClose()
				if ctx.Err() != nil {
					return interrupted(ctx)
				}
				if err != nil {
					return err
				}
				if err := handoff.PutResponse(ctx, line); err != nil {
					return endedOr(ctx, err)
				}
			}
			return nil
		}
		if state.stopped {
			return nil // A zero-exit auth stage has already persisted its credentials.
		}
		select {
		case <-ctx.Done():
			return interrupted(ctx)
		case <-time.After(2 * time.Second):
		}
	}
}

func readResponseLine(r io.Reader, max int) (string, error) {
	if max < 1 {
		return "", failure.New("authorization response is invalid")
	}
	reader := bufio.NewReaderSize(io.LimitReader(r, int64(max+2)), max+1)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", failure.Wrap("authorization response could not be read", err)
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", failure.New("authorization response is missing")
	}
	if len(line) > max {
		return "", failure.New("authorization response exceeds the size limit")
	}
	return line, nil
}

// authTaskState is the observed ECS state of one auth task. A failed task
// carries the first failing container's exit code and the task's ECS stop code.
type authTaskState struct {
	stopped  bool
	failed   bool
	exitCode *int32
	stopCode ecstypes.TaskStopCode
}

// failure names the exit code and ECS stop code, both allowlisted values, so
// the operator can tell a native login failure from an ECS-initiated stop.
func (s authTaskState) failure() error {
	exit := "unavailable"
	if s.exitCode != nil {
		exit = strconv.Itoa(int(*s.exitCode))
	}
	stop := "unavailable"
	if slices.Contains(s.stopCode.Values(), s.stopCode) {
		stop = string(s.stopCode)
	}
	return failure.New("hosted auth task failed (exit code " + exit + ", stop code " + stop + ")")
}

func inspectAuthTask(ctx context.Context, api ECSAPI, cluster, arn string) (authTaskState, error) {
	out, err := api.DescribeTasks(ctx, &ecs.DescribeTasksInput{
		Cluster: aws.String(cluster),
		Tasks:   []string{arn},
	})
	if err != nil {
		return authTaskState{}, serviceFailure(ctx, "hosted auth task could not be described", "ECS", "DescribeTasks", arn, err)
	}
	if out == nil || len(out.Tasks) == 0 {
		return authTaskState{}, failure.New("hosted auth task could not be described; ECS returned no task")
	}
	task := out.Tasks[0]
	if aws.ToString(task.LastStatus) != "STOPPED" {
		return authTaskState{}, nil
	}
	state := authTaskState{stopped: true, failed: len(task.Containers) == 0, stopCode: task.StopCode}
	for _, c := range task.Containers {
		if c.ExitCode == nil || aws.ToInt32(c.ExitCode) != 0 {
			state.failed, state.exitCode = true, c.ExitCode
			break
		}
	}
	return state, nil
}

func waitTaskStop(ctx context.Context, api ECSAPI, cluster, arn string) error {
	for {
		state, err := inspectAuthTask(ctx, api, cluster, arn)
		if err != nil {
			return endedOr(ctx, err)
		}
		if state.failed {
			return state.failure()
		}
		if state.stopped {
			return nil
		}
		select {
		case <-ctx.Done():
			return interrupted(ctx)
		case <-time.After(5 * time.Second):
		}
	}
}
