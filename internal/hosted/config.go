package hosted

import (
	"context"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const OutputsParameter = "/multi-agent-reviewer/hosted/outputs"

type AuthTask struct {
	TaskDefinition string   `json:"taskDefinition"`
	Subnets        []string `json:"subnets"`
	SecurityGroups []string `json:"securityGroups"`
}

// Outputs are the deployed operational identities. The resume canary
// exists only in a deployment synthesized with the resumeCanaryRepository
// context, and serves only that repository.
type Outputs struct {
	LifecycleFixtureDefinitions []string            `json:"lifecycleFixtureDefinitions,omitempty"`
	LifecycleTable              string              `json:"lifecycleTable,omitempty"`
	DeploymentParameter         string              `json:"deploymentParameter"`
	SettingsTable               string              `json:"settingsTable"`
	GitHubAppID                 int64               `json:"githubAppId"`
	GitHubInstallationID        int64               `json:"githubInstallationId"`
	StateMachineArn             string              `json:"stateMachineArn"`
	FixtureStateMachineArn      string              `json:"fixtureStateMachineArn"`
	ResumeCanaryStateMachineArn string              `json:"resumeCanaryStateMachineArn,omitempty"`
	ResumeCanaryRepository      string              `json:"resumeCanaryRepository,omitempty"`
	ClusterName                 string              `json:"clusterName"`
	Bucket                      string              `json:"bucket"`
	ClaudeSetupTokenParameter   string              `json:"claudeSetupTokenParameter"`
	AuthHandoffPrefix           string              `json:"authHandoffPrefix"`
	Auth                        map[string]AuthTask `json:"auth"`
}

type Clients struct {
	Barrier maintenance.API
	Store   artifacts.Store
	Dynamo  reviewsettings.DynamoAPI
	SSM     SSMAPI
	SFN     SFNAPI
	ECS     ECSAPI
}

type SSMAPI interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(ctx context.Context, params *ssm.PutParameterInput, optFns ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	DeleteParameter(ctx context.Context, params *ssm.DeleteParameterInput, optFns ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

type SFNAPI interface {
	ListExecutions(ctx context.Context, params *sfn.ListExecutionsInput, optFns ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error)
	StartExecution(ctx context.Context, params *sfn.StartExecutionInput, optFns ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	DescribeExecution(ctx context.Context, params *sfn.DescribeExecutionInput, optFns ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}

type ECSAPI interface {
	RunTask(ctx context.Context, params *ecs.RunTaskInput, optFns ...func(*ecs.Options)) (*ecs.RunTaskOutput, error)
	StopTask(ctx context.Context, params *ecs.StopTaskInput, optFns ...func(*ecs.Options)) (*ecs.StopTaskOutput, error)
	ListTasks(ctx context.Context, params *ecs.ListTasksInput, optFns ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(ctx context.Context, params *ecs.DescribeTasksInput, optFns ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

func LoadClients(ctx context.Context) (Clients, error) {
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		// The SDK text can name profiles and file paths; only the MAR
		// message is rendered, and the cause stays reachable.
		return Clients{}, failure.Wrap("AWS configuration could not be loaded; check AWS_PROFILE and the shared AWS config and credentials files", err)
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return Clients{}, failure.New("AWS region is not configured; set AWS_REGION or the profile's region")
	}
	barrier := dynamodb.NewFromConfig(cfg)
	cfg = maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))
	return Clients{
		Barrier: barrier,
		Store:   &artifacts.S3{Client: s3.NewFromConfig(cfg)},
		Dynamo:  dynamodb.NewFromConfig(cfg),
		SSM:     ssm.NewFromConfig(cfg),
		SFN:     sfn.NewFromConfig(cfg),
		ECS:     ecs.NewFromConfig(cfg),
	}, nil
}

func LoadOutputs(ctx context.Context, api SSMAPI) (Outputs, error) {
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil {
		return Outputs{}, serviceFailure(ctx, "hosted operational configuration could not be read", "SSM", "GetParameter", OutputsParameter, err)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return Outputs{}, failure.New("hosted operational configuration could not be read")
	}
	var decoded struct {
		LifecycleFixtureDefinitions []string            `json:"lifecycleFixtureDefinitions,omitempty"`
		LifecycleTable              string              `json:"lifecycleTable,omitempty"`
		DeploymentParameter         string              `json:"deploymentParameter"`
		SettingsTable               string              `json:"settingsTable"`
		GitHubAppID                 json.RawMessage     `json:"githubAppId"`
		GitHubInstallationID        json.RawMessage     `json:"githubInstallationId"`
		StateMachineArn             string              `json:"stateMachineArn"`
		FixtureStateMachineArn      string              `json:"fixtureStateMachineArn"`
		ResumeCanaryStateMachineArn string              `json:"resumeCanaryStateMachineArn,omitempty"`
		ResumeCanaryRepository      string              `json:"resumeCanaryRepository,omitempty"`
		ClusterName                 string              `json:"clusterName"`
		Bucket                      string              `json:"bucket"`
		ClaudeSetupTokenParameter   string              `json:"claudeSetupTokenParameter"`
		AuthHandoffPrefix           string              `json:"authHandoffPrefix"`
		Auth                        map[string]AuthTask `json:"auth"`
	}
	if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &decoded) != nil || decoded.StateMachineArn == "" || decoded.FixtureStateMachineArn == "" || decoded.Bucket == "" || (decoded.ResumeCanaryStateMachineArn == "") != (decoded.ResumeCanaryRepository == "") {
		return Outputs{}, failure.New("hosted operational configuration is invalid")
	}
	appID, appErr := parseGitHubID(decoded.GitHubAppID)
	installationID, installationErr := parseGitHubID(decoded.GitHubInstallationID)
	if appErr != nil || installationErr != nil {
		return Outputs{}, failure.New("hosted operational configuration is invalid")
	}
	return Outputs{
		LifecycleFixtureDefinitions: decoded.LifecycleFixtureDefinitions,
		LifecycleTable:              decoded.LifecycleTable,
		DeploymentParameter:         decoded.DeploymentParameter,
		SettingsTable:               decoded.SettingsTable,
		GitHubAppID:                 appID,
		GitHubInstallationID:        installationID,
		StateMachineArn:             decoded.StateMachineArn,
		FixtureStateMachineArn:      decoded.FixtureStateMachineArn,
		ResumeCanaryStateMachineArn: decoded.ResumeCanaryStateMachineArn,
		ResumeCanaryRepository:      decoded.ResumeCanaryRepository,
		ClusterName:                 decoded.ClusterName,
		Bucket:                      decoded.Bucket,
		ClaudeSetupTokenParameter:   decoded.ClaudeSetupTokenParameter,
		AuthHandoffPrefix:           decoded.AuthHandoffPrefix,
		Auth:                        decoded.Auth,
	}, nil
}

func LoadDeployment(ctx context.Context, api SSMAPI, parameter string) (deployment.Snapshot, error) {
	if api == nil || parameter != deployment.Parameter {
		return deployment.Snapshot{}, failure.New("deployment snapshot parameter configuration is invalid")
	}
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(parameter)})
	if err != nil {
		return deployment.Snapshot{}, serviceFailure(ctx, "deployment snapshot could not be read", "SSM", "GetParameter", parameter, err)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return deployment.Snapshot{}, failure.New("deployment snapshot configuration could not be read")
	}
	return deployment.Decode([]byte(*out.Parameter.Value))
}

func parseGitHubID(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n, nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return 0, failure.New("invalid")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	return n, nil
}
