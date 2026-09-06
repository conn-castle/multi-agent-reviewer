package hosted

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
}

func Authenticate(ctx context.Context, opts AuthOptions, clients Clients, outputs Outputs) error {
	authCtx, cancel := context.WithTimeout(ctx, hostedAuthTimeout)
	defer cancel()
	ctx = authCtx

	providers, err := reviewer.SelectIDs([]string{opts.Provider})
	if err != nil {
		return err
	}
	provider := providers[0]
	if err := rejectActive(ctx, clients.SFN, outputs.StateMachineArn); err != nil {
		return err
	}
	if outputs.FixtureStateMachineArn != "" && outputs.FixtureStateMachineArn != outputs.StateMachineArn {
		if err := rejectActive(ctx, clients.SFN, outputs.FixtureStateMachineArn); err != nil {
			return err
		}
	}
	if provider == reviewer.Claude {
		return writeClaudeToken(ctx, clients.SSM, outputs.ClaudeSetupTokenParameter, opts.SetupToken)
	}
	task, ok := outputs.Auth[provider]
	if !ok || task.TaskDefinition == "" {
		return fmt.Errorf("hosted auth task is not configured")
	}
	if err := rejectActiveAuth(ctx, clients.ECS, outputs); err != nil {
		return err
	}
	attemptID, err := artifacts.NewID()
	if err != nil {
		return err
	}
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
	raw, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("auth request could not be encoded")
	}
	run, err := clients.ECS.RunTask(ctx, &ecs.RunTaskInput{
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
	})
	if err != nil {
		return fmt.Errorf("hosted auth task could not be started")
	}
	taskARN, startErr := taskARNFromRun(run)
	if startErr != nil {
		return startErr
	}
	handoff, err := authhandoff.New(clients.SSM, authhandoff.Binding{
		Provider:            provider,
		AttemptID:           attemptID,
		HandoffID:           handoffID,
		CheckpointParameter: checkpoint,
		ResponseParameter:   req.ResponseParameter,
	})
	if err != nil {
		return abortAuthTask(nil, clients.ECS, outputs.ClusterName, taskARN, err)
	}
	observeErr := observeAuth(ctx, handoff, opts, taskARN, clients, outputs.ClusterName)
	if observeErr != nil {
		return abortAuthTask(handoff, clients.ECS, outputs.ClusterName, taskARN, observeErr)
	}
	waitErr := waitTaskStop(ctx, clients.ECS, outputs.ClusterName, taskARN)
	if waitErr != nil {
		return abortAuthTask(handoff, clients.ECS, outputs.ClusterName, taskARN, waitErr)
	}
	return cleanupHandoff(handoff)
}

func cleanupHandoff(handoff *authhandoff.Handoff) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return handoff.Cleanup(ctx)
}

func abortAuthTask(handoff *authhandoff.Handoff, api ECSAPI, cluster, arn string, cause error) error {
	stopErr := stopAuthTask(api, cluster, arn)
	var cleanErr error
	if handoff != nil {
		cleanErr = cleanupHandoff(handoff)
	}
	switch {
	case stopErr != nil && cleanErr != nil:
		return fmt.Errorf("%v; stop also failed: %v; cleanup also failed: %w", cause, stopErr, cleanErr)
	case stopErr != nil:
		return fmt.Errorf("%v; stop also failed: %w", cause, stopErr)
	case cleanErr != nil:
		return fmt.Errorf("%v; cleanup also failed: %w", cause, cleanErr)
	default:
		return cause
	}
}

func stopAuthTask(api ECSAPI, cluster, arn string) error {
	if api == nil || arn == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	stopped, _, err := inspectAuthTask(ctx, api, cluster, arn)
	if err == nil && stopped {
		return nil
	}
	_, stopErr := api.StopTask(ctx, &ecs.StopTaskInput{
		Cluster: aws.String(cluster),
		Task:    aws.String(arn),
		Reason:  aws.String("hosted authentication aborted"),
	})
	if stopErr != nil {
		return fmt.Errorf("hosted auth task could not be stopped")
	}
	return nil
}

func taskARNFromRun(run *ecs.RunTaskOutput) (string, error) {
	if run == nil || len(run.Failures) > 0 {
		return "", fmt.Errorf("hosted auth task could not be started")
	}
	if len(run.Tasks) == 0 || aws.ToString(run.Tasks[0].TaskArn) == "" {
		return "", fmt.Errorf("hosted auth task could not be started")
	}
	return aws.ToString(run.Tasks[0].TaskArn), nil
}

func writeClaudeToken(ctx context.Context, api SSMAPI, name, token string) error {
	token = strings.TrimSpace(token)
	if name == "" {
		return fmt.Errorf("the Claude setup-token parameter is not configured")
	}
	if token == "" {
		return fmt.Errorf("the Claude setup token is required on stdin")
	}
	if len(token) > maxAuthResponseBytes || strings.Contains(token, "\n") {
		return fmt.Errorf("the Claude setup token is invalid")
	}
	_, err := api.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(name),
		Type:      ssmtypes.ParameterTypeSecureString,
		Value:     aws.String(token),
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("the Claude setup token could not be stored: %w", err)
	}
	return nil
}

func observeAuth(ctx context.Context, handoff *authhandoff.Handoff, opts AuthOptions, taskARN string, clients Clients, cluster string) error {
	for {
		stopped, failed, err := inspectAuthTask(ctx, clients.ECS, cluster, taskARN)
		if err != nil {
			return err
		}
		if failed {
			return fmt.Errorf("hosted auth task failed")
		}
		checkpoint, found, err := handoff.TakeCheckpoint(ctx)
		if err != nil {
			return err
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
					return fmt.Errorf("authorization response is missing")
				}
				stopClose := context.AfterFunc(ctx, func() { _ = opts.ResponseReader.Close() })
				line, err := readResponseLine(opts.ResponseReader, maxAuthResponseBytes)
				stopClose()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					return err
				}
				if err := handoff.PutResponse(ctx, line); err != nil {
					return err
				}
			}
			return nil
		}
		if stopped {
			return nil // A zero-exit auth stage has already persisted its credentials.
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func readResponseLine(r io.Reader, max int) (string, error) {
	if max < 1 {
		return "", fmt.Errorf("authorization response is invalid")
	}
	reader := bufio.NewReaderSize(io.LimitReader(r, int64(max+2)), max+1)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("authorization response could not be read")
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", fmt.Errorf("authorization response is missing")
	}
	if len(line) > max {
		return "", fmt.Errorf("authorization response is invalid")
	}
	return line, nil
}

func inspectAuthTask(ctx context.Context, api ECSAPI, cluster, arn string) (stopped, failed bool, err error) {
	out, err := api.DescribeTasks(ctx, &ecs.DescribeTasksInput{
		Cluster: aws.String(cluster),
		Tasks:   []string{arn},
	})
	if err != nil || out == nil || len(out.Tasks) == 0 {
		return false, false, fmt.Errorf("hosted auth task could not be described")
	}
	task := out.Tasks[0]
	if aws.ToString(task.LastStatus) != "STOPPED" {
		return false, false, nil
	}
	ok := false
	for _, c := range task.Containers {
		if c.ExitCode == nil || aws.ToInt32(c.ExitCode) != 0 {
			return true, true, nil
		}
		ok = true
	}
	return true, !ok, nil
}

func waitTaskStop(ctx context.Context, api ECSAPI, cluster, arn string) error {
	for {
		stopped, failed, err := inspectAuthTask(ctx, api, cluster, arn)
		if err != nil {
			return err
		}
		if failed {
			return fmt.Errorf("hosted auth task failed")
		}
		if stopped {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}
