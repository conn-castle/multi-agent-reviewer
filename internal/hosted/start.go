package hosted

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type StartOptions struct {
	Automatic              bool
	Settings               *reviewsettings.Snapshot
	Repository             string
	PullNumber             int
	Providers              []string
	Bucket                 string
	Fixture                bool
	ExpectFinalizerFailure bool
	LaunchFailedProvider   string
	Stdout                 io.Writer
}

type ExecutionInput struct {
	Deployment             *manifests.FixedObjectIdentity `json:"deployment,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	Automatic              bool                           `json:"automatic"`
	Settings               *reviewsettings.Snapshot       `json:"settings,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository"`
	PullNumber             int                            `json:"pull_number"`
	Bucket                 string                         `json:"bucket"`
	NormalizationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []cloudstage.ProviderWork      `json:"providers"`
}

func Start(ctx context.Context, opts StartOptions, clients Clients, outputs Outputs) (string, error) {
	if !opts.Fixture && outputs.SettingsTable != "" && opts.Settings == nil {
		return "", fmt.Errorf("resolve repository settings before starting a hosted review")
	}
	if opts.Bucket == "" {
		opts.Bucket = outputs.Bucket
	}
	if opts.Fixture && opts.PullNumber < 1 {
		opts.PullNumber = 1
	}
	if opts.Fixture && strings.TrimSpace(opts.Repository) == "" {
		opts.Repository = "acme/widget"
	}
	if err := validateStart(opts, outputs); err != nil {
		return "", err
	}
	machine := outputs.StateMachineArn
	if opts.Fixture {
		machine = outputs.FixtureStateMachineArn
	}
	input, err := NewExecutionInput(opts)
	if err != nil {
		return "", err
	}
	if !opts.Fixture && outputs.DeploymentParameter != "" {
		snapshot, err := LoadDeployment(ctx, clients.SSM, outputs.DeploymentParameter)
		if err != nil {
			return "", err
		}
		input.Deployment, err = deployment.Retain(ctx, clients.Store, input.Bucket, snapshot)
		if err != nil {
			return "", err
		}
	} else if !opts.Fixture {
		return "", fmt.Errorf("hosted deployment snapshot parameter is missing")
	}
	raw, err := EncodeExecution(ctx, input, clients.Store)
	if err != nil {
		return "", fmt.Errorf("execution input could not be stored or encoded: %w", err)
	}
	if opts.Stdout != nil {
		if opts.Fixture {
			fmt.Fprintln(opts.Stdout, "fixture execution input:")
		} else {
			fmt.Fprintln(opts.Stdout, "execution input:")
		}
		fmt.Fprintln(opts.Stdout, string(raw))
	}
	out, err := clients.SFN.StartExecution(ctx, &sfn.StartExecutionInput{
		StateMachineArn: aws.String(machine),
		Name:            aws.String(input.RunID),
		Input:           aws.String(string(raw)),
	})
	if err != nil {
		return "", fmt.Errorf("hosted review execution could not be started")
	}
	arn := aws.ToString(out.ExecutionArn)
	if opts.Stdout != nil {
		fmt.Fprintln(opts.Stdout, "execution:", arn)
		fmt.Fprintln(opts.Stdout, "run id:", input.RunID)
	}
	return arn, nil
}

func NewExecutionInput(opts StartOptions) (ExecutionInput, error) {
	if opts.ExpectFinalizerFailure && opts.LaunchFailedProvider != "" {
		return ExecutionInput{}, fmt.Errorf("launch-failed and finalizer-failure fixtures are mutually exclusive")
	}
	if opts.Settings != nil {
		if err := opts.Settings.Validate(); err != nil {
			return ExecutionInput{}, err
		}
		if opts.Fixture {
			return ExecutionInput{}, fmt.Errorf("fixture execution cannot use live review settings")
		}
		allowed := opts.Settings.Settings.Enabled()
		if len(allowed) == 0 {
			return ExecutionInput{}, fmt.Errorf("all reviewers are disabled for this repository")
		}
		if len(opts.Providers) == 0 {
			opts.Providers = allowed
		}
	}
	providers, err := reviewer.SelectIDs(opts.Providers)
	if err != nil {
		return ExecutionInput{}, err
	}
	if opts.Settings != nil {
		allowed := opts.Settings.Settings.Enabled()
		for _, p := range providers {
			if !slices.Contains(allowed, p) {
				return ExecutionInput{}, fmt.Errorf("%s is disabled in repository settings", p)
			}
		}
	}
	if opts.ExpectFinalizerFailure && !slices.Contains(providers, reviewer.Grok) {
		return ExecutionInput{}, fmt.Errorf("finalizer-failure fixture requires grok in the selected providers")
	}
	if opts.LaunchFailedProvider != "" && (!opts.Fixture || !slices.Contains(providers, opts.LaunchFailedProvider)) {
		return ExecutionInput{}, fmt.Errorf("launch-failed fixture provider must be selected")
	}
	runID, err := artifacts.NewID()
	if err != nil {
		return ExecutionInput{}, err
	}
	normAttempt, err := artifacts.NewID()
	if err != nil {
		return ExecutionInput{}, err
	}
	work := make([]cloudstage.ProviderWork, 0, len(providers))
	instances := []reviewsettings.Instance{}
	if opts.Settings != nil {
		for _, item := range opts.Settings.Settings.ReviewerInstances() {
			if item.Enabled && slices.Contains(providers, item.Provider) {
				instances = append(instances, item)
			}
		}
	} else {
		for _, provider := range providers {
			instances = append(instances, reviewsettings.Instance{ID: provider, Provider: provider})
		}
	}
	for _, instance := range instances {
		provider := instance.Provider
		providerAttempt, err := artifacts.NewID()
		if err != nil {
			return ExecutionInput{}, err
		}
		item := cloudstage.ProviderWork{
			ReviewerID:        instance.ID,
			Provider:          provider,
			ProviderAttemptID: providerAttempt,
		}
		if opts.Fixture {
			item.ProductOutcome = fixtureOutcome(provider, opts.ExpectFinalizerFailure, opts.LaunchFailedProvider)
		}
		work = append(work, item)
	}
	return ExecutionInput{
		Automatic:              opts.Automatic,
		Settings:               opts.Settings,
		RunID:                  runID,
		Repository:             opts.Repository,
		PullNumber:             opts.PullNumber,
		Bucket:                 opts.Bucket,
		NormalizationAttemptID: normAttempt,
		Providers:              work,
	}, nil
}

func fixtureOutcome(provider string, expectFinalizerFailure bool, launchFailedProvider string) string {
	if provider == launchFailedProvider {
		return "launch_failed"
	}
	if expectFinalizerFailure && provider == reviewer.Grok {
		return "uncommitted"
	}
	if provider == reviewer.Claude {
		return "native_failed"
	}
	return "success"
}

type WaitResult struct {
	Status string
	Error  string
	Cause  string
	Output string
}

func (r WaitResult) Failed() bool {
	return r.Status == string(types.ExecutionStatusFailed) || r.Status == string(types.ExecutionStatusTimedOut) || r.Status == string(types.ExecutionStatusAborted)
}

func (r WaitResult) ProvedFinalizerFailure() bool {
	return r.Failed() && r.Error == "finalizer_failed"
}

func rejectActiveAuth(ctx context.Context, api ECSAPI, outputs Outputs) error {
	if len(outputs.Auth) == 0 {
		return nil
	}
	if api == nil || outputs.ClusterName == "" {
		return fmt.Errorf("hosted auth configuration is invalid")
	}
	for _, task := range outputs.Auth {
		family, err := taskDefinitionFamily(task.TaskDefinition)
		if err != nil {
			return err
		}
		out, err := api.ListTasks(ctx, &ecs.ListTasksInput{
			Cluster:       aws.String(outputs.ClusterName),
			Family:        aws.String(family),
			DesiredStatus: ecstypes.DesiredStatusRunning,
			MaxResults:    aws.Int32(1),
		})
		if err != nil {
			return fmt.Errorf("hosted auth tasks could not be listed")
		}
		if len(out.TaskArns) > 0 {
			return fmt.Errorf("hosted authentication is already running")
		}
	}
	return nil
}

func taskDefinitionFamily(arn string) (string, error) {
	name := arn
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		name = name[slash+1:]
	}
	if colon := strings.LastIndexByte(name, ':'); colon >= 0 {
		name = name[:colon]
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("hosted auth task definition is invalid")
	}
	return name, nil
}

func validateStart(opts StartOptions, outputs Outputs) error {
	if _, _, err := prepare.ParseRepository(opts.Repository); err != nil {
		return err
	}
	if opts.PullNumber < 1 {
		return fmt.Errorf("pull request number is required")
	}
	bucket := opts.Bucket
	if bucket == "" {
		bucket = outputs.Bucket
	}
	if !artifacts.ValidBucket(bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
	}
	if opts.Fixture {
		if outputs.FixtureStateMachineArn == "" {
			return fmt.Errorf("fixture state machine is not configured")
		}
		return nil
	}
	if outputs.StateMachineArn == "" {
		return fmt.Errorf("live state machine is not configured")
	}
	return nil
}

func Wait(ctx context.Context, api SFNAPI, arn string) (WaitResult, error) {
	for {
		out, err := api.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
		if err != nil {
			if ctx.Err() != nil {
				return WaitResult{}, ctx.Err()
			}
			return WaitResult{}, fmt.Errorf("hosted execution could not be described: %w", err)
		}
		result := WaitResult{
			Status: string(out.Status),
			Error:  aws.ToString(out.Error),
			Cause:  aws.ToString(out.Cause),
			Output: aws.ToString(out.Output),
		}
		switch out.Status {
		case types.ExecutionStatusSucceeded:
			return result, nil
		case types.ExecutionStatusFailed, types.ExecutionStatusTimedOut, types.ExecutionStatusAborted:
			return result, fmt.Errorf("hosted execution %s", strings.ToLower(string(out.Status)))
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func NewHandoffID() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("handoff id could not be minted")
	}
	return hex.EncodeToString(buf), nil
}
