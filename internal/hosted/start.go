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
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type StartOptions struct {
	Automatic         bool
	Settings          *reviewsettings.Snapshot
	Repository        string
	PullNumber        int
	Providers         []string
	Bucket            string
	Fixture           bool
	UsageLimitFixture bool
	// ResumeCanary starts the deployment's resume-canary workflow on its one
	// configured repository: live preparation, Checks, recovery and
	// publication, with fixture reviewers whose Codex review and normalization results
	// hit an injected usage limit on the original attempt only.
	ResumeCanary bool
	// ExpectUnreconciledFailure injects an uncommitted Grok branch. The
	// reconciler cannot prove its outcome, so the fixture execution must fail
	// with provider_reconciliation_failed before normalization.
	ExpectUnreconciledFailure bool
	LaunchFailedProvider      string
	Stdout                    io.Writer
}

// Started identifies a started execution and the work it was given, so the
// caller can verify committed artifacts after Wait.
type Started struct {
	ARN                    string
	RunID                  string
	Bucket                 string
	ConsolidationAttemptID string
	Providers              []cloudstage.ProviderWork
	// Fixture reports injected provider outcomes, including a resume canary's.
	Fixture bool
}

type ExecutionInput struct {
	LifecycleEpoch         int64                          `json:"lifecycle_epoch,omitempty"`
	StageAgents            *cloudstage.StageAgents        `json:"stage_agents,omitempty"`
	StoredInputPath        string                         `json:"stored_input_path,omitempty"`
	Recovery               *cloudstage.RecoveryReference  `json:"recovery,omitempty"`
	Deployment             *manifests.FixedObjectIdentity `json:"deployment,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	Automatic              bool                           `json:"automatic"`
	Settings               *reviewsettings.Snapshot       `json:"settings,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository"`
	PullNumber             int                            `json:"pull_number"`
	Bucket                 string                         `json:"bucket"`
	ConsolidationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []cloudstage.ProviderWork      `json:"providers"`
}

// Start stores the execution input and starts the hosted review or fixture
// execution. A failure after the run ID is minted returns a Started with only
// RunID set, so the caller's failure record is correlated with the run's
// service failure records.
func Start(ctx context.Context, opts StartOptions, clients Clients, outputs Outputs) (Started, error) {
	if !opts.Fixture && outputs.SettingsTable != "" && opts.Settings == nil {
		return Started{}, failure.New("resolve repository settings before starting a hosted review")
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
		return Started{}, err
	}
	machine := outputs.StateMachineArn
	if opts.Fixture {
		machine = outputs.FixtureStateMachineArn
	}
	if opts.ResumeCanary {
		machine = outputs.ResumeCanaryStateMachineArn
	}
	input, err := NewExecutionInput(opts)
	if err != nil {
		return Started{}, err
	}
	// Service failure records from here on carry the run's correlation, and
	// every failure returns the run ID so the caller's record carries it too.
	ctx = logctx.With(ctx, "run_id", input.RunID)
	minted := Started{RunID: input.RunID}
	var barrier maintenance.Store
	if outputs.LifecycleTable != "" {
		api := clients.Barrier
		if api == nil {
			if raw, ok := clients.Dynamo.(maintenance.API); ok {
				api = raw
			}
		}
		if api == nil {
			return minted, failure.New("retained review admission is not configured")
		}
		barrier = maintenance.Store{API: api, Table: outputs.LifecycleTable}
		epoch, e := barrier.Epoch(ctx)
		if e != nil {
			return minted, e
		}
		input.LifecycleEpoch = epoch

	}
	if !opts.Fixture && outputs.DeploymentParameter != "" {
		snapshot, err := LoadDeployment(ctx, clients.SSM, outputs.DeploymentParameter)
		if err != nil {
			return minted, err
		}
		input.Deployment, err = deployment.Retain(ctx, clients.Store, input.Bucket, snapshot)
		if err != nil {
			return minted, err
		}
	} else if !opts.Fixture {
		return minted, failure.New("hosted deployment snapshot parameter is missing")
	}
	raw, err := EncodeExecution(ctx, input, clients.Store)
	if err != nil {
		return minted, failure.Wrap("execution input could not be stored or encoded: "+reviewer.FailureMessage(err), err)
	}
	if opts.Stdout != nil {
		if opts.Fixture {
			fmt.Fprintln(opts.Stdout, "fixture execution input:")
		} else {
			fmt.Fprintln(opts.Stdout, "execution input:")
		}
		fmt.Fprintln(opts.Stdout, string(raw))
	}
	request := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String(input.RunID), Input: aws.String(string(raw))}
	var out *sfn.StartExecutionOutput
	if outputs.LifecycleTable != "" {
		out, err = barrier.StartExecution(ctx, clients.SFN, request)
	} else {
		out, err = clients.SFN.StartExecution(ctx, request)
	}
	if err != nil {
		return minted, serviceFailure(ctx, "hosted execution could not be started", "StepFunctions", "StartExecution", machine, err)
	}
	arn := aws.ToString(out.ExecutionArn)
	if opts.Stdout != nil {
		fmt.Fprintln(opts.Stdout, "execution:", arn)
		fmt.Fprintln(opts.Stdout, "run id:", input.RunID)
	}
	return Started{
		ARN:                    arn,
		RunID:                  input.RunID,
		Bucket:                 input.Bucket,
		ConsolidationAttemptID: input.ConsolidationAttemptID,
		Providers:              input.Providers,
		Fixture:                opts.Fixture || opts.ResumeCanary,
	}, nil
}

// serviceFailure keeps a fixed MAR message and appends only the allowlisted
// AWS metadata (error code, HTTP status, request ID, transport) rendered by
// artifacts.ServiceFailure. SDK error text is never rendered; the SDK error
// stays reachable through errors.Is/As.
func serviceFailure(ctx context.Context, message, service, operation, resource string, err error) error {
	sf := artifacts.ServiceFailure(ctx, service, operation, resource, err)
	detail, _ := artifacts.ServiceMessage(sf)
	return failure.Wrap(message+": "+detail, sf)
}

func NewExecutionInput(opts StartOptions) (ExecutionInput, error) {
	if opts.ExpectUnreconciledFailure && opts.LaunchFailedProvider != "" {
		return ExecutionInput{}, failure.New("launch-failed and unreconciled-failure fixtures are mutually exclusive")
	}
	if opts.Settings != nil {
		if err := opts.Settings.Validate(); err != nil {
			return ExecutionInput{}, err
		}
		// Refused before any ID is minted or anything is retained or started;
		// the error matches reviewsettings.ErrTooManyReviewers. Settings saved
		// before the limit existed still load, so this is checked here too.
		if err := opts.Settings.Settings.ValidateRoster(); err != nil {
			return ExecutionInput{}, err
		}
		if opts.Fixture {
			return ExecutionInput{}, failure.New("fixture execution cannot use live review settings")
		}
		allowed := opts.Settings.Settings.Enabled()
		if len(allowed) == 0 {
			return ExecutionInput{}, failure.New("all reviewers are disabled for this repository")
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
				return ExecutionInput{}, failure.New(p + " is disabled in repository settings")
			}
		}
	}
	// Codex's injected failure makes the run recoverable; a successful
	// sibling is what recovery must reuse, so both are required.
	if opts.ResumeCanary && (opts.Fixture || opts.UsageLimitFixture || opts.ExpectUnreconciledFailure || opts.LaunchFailedProvider != "" || opts.Automatic || opts.Settings == nil || !slices.Contains(providers, reviewer.Codex) || len(providers) < 2) {
		return ExecutionInput{}, failure.New("resume canary requires a manual start with repository settings that enable Codex and at least one other reviewer")
	}
	if opts.UsageLimitFixture && (!opts.Fixture || opts.ExpectUnreconciledFailure || opts.LaunchFailedProvider != "" || !slices.Contains(providers, reviewer.Codex)) {
		return ExecutionInput{}, failure.New("usage-limit proof requires an otherwise unmodified fixture with Codex selected")
	}
	if opts.ExpectUnreconciledFailure && !opts.Fixture {
		return ExecutionInput{}, failure.New("unreconciled-failure proof requires a fixture execution")
	}
	if opts.ExpectUnreconciledFailure && !slices.Contains(providers, reviewer.Grok) {
		return ExecutionInput{}, failure.New("unreconciled-failure fixture requires grok in the selected providers")
	}
	if opts.LaunchFailedProvider != "" && (!opts.Fixture || !slices.Contains(providers, opts.LaunchFailedProvider)) {
		return ExecutionInput{}, failure.New("launch-failed fixture provider must be selected")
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
		if opts.Fixture || opts.ResumeCanary {
			item.ProductOutcome = fixtureOutcome(provider, opts.ExpectUnreconciledFailure, opts.LaunchFailedProvider)
			if opts.UsageLimitFixture || opts.ResumeCanary {
				item.ProductOutcome = "extraction_usage_limit"
				if provider == reviewer.Codex {
					item.ProductOutcome = "usage_limit"
				}
			}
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
		ConsolidationAttemptID: normAttempt,
		Providers:              work,
	}, nil
}

func fixtureOutcome(provider string, expectUnreconciledFailure bool, launchFailedProvider string) string {
	if provider == launchFailedProvider {
		return "launch_failed"
	}
	if expectUnreconciledFailure && provider == reviewer.Grok {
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

// ProvedUnreconciledFailure reports the terminal error the unreconciled-failure
// fixture must produce. Only the Step Functions error name is trusted; Cause
// is free text and never proves an outcome.
func (r WaitResult) ProvedUnreconciledFailure() bool {
	return r.Failed() && r.Error == "provider_reconciliation_failed"
}

func rejectActiveAuth(ctx context.Context, api ECSAPI, outputs Outputs) error {
	if len(outputs.Auth) == 0 {
		return nil
	}
	if api == nil || outputs.ClusterName == "" {
		return failure.New("hosted auth configuration is invalid")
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
			return serviceFailure(ctx, "hosted auth tasks could not be listed", "ECS", "ListTasks", family, err)
		}
		if len(out.TaskArns) > 0 {
			return failure.New("hosted authentication is already running")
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
		return "", failure.New("hosted auth task definition is invalid")
	}
	return name, nil
}

func validateStart(opts StartOptions, outputs Outputs) error {
	if _, _, err := prepare.ParseRepository(opts.Repository); err != nil {
		return err
	}
	if opts.PullNumber < 1 {
		return failure.New("pull request number is required")
	}
	bucket := opts.Bucket
	if bucket == "" {
		bucket = outputs.Bucket
	}
	if !artifacts.ValidBucket(bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if opts.Fixture {
		if outputs.FixtureStateMachineArn == "" {
			return failure.New("fixture state machine is not configured")
		}
		return nil
	}
	if opts.ResumeCanary {
		if outputs.ResumeCanaryStateMachineArn == "" {
			return failure.New("this deployment has no resume canary; synthesize it with the resumeCanaryRepository context")
		}
		if !strings.EqualFold(opts.Repository, outputs.ResumeCanaryRepository) {
			return failure.New("resume canary serves only " + outputs.ResumeCanaryRepository)
		}
		return nil
	}
	if outputs.StateMachineArn == "" {
		return failure.New("live state machine is not configured")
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
			return WaitResult{}, serviceFailure(ctx, "hosted execution could not be described", "StepFunctions", "DescribeExecution", arn, err)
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
			return result, failure.New("hosted execution " + strings.ToLower(string(out.Status)))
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
		return "", failure.New("handoff id could not be minted")
	}
	return hex.EncodeToString(buf), nil
}
