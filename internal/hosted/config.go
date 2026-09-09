package hosted

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const OutputsParameter = "/multi-agent-reviewer/hosted/outputs"

type AuthTask struct {
	TaskDefinition string   `json:"taskDefinition"`
	Subnets        []string `json:"subnets"`
	SecurityGroups []string `json:"securityGroups"`
}

type Outputs struct {
	SettingsTable             string              `json:"settingsTable"`
	GitHubAppID               int64               `json:"githubAppId"`
	GitHubInstallationID      int64               `json:"githubInstallationId"`
	StateMachineArn           string              `json:"stateMachineArn"`
	FixtureStateMachineArn    string              `json:"fixtureStateMachineArn"`
	ClusterName               string              `json:"clusterName"`
	Bucket                    string              `json:"bucket"`
	ClaudeSetupTokenParameter string              `json:"claudeSetupTokenParameter"`
	AuthHandoffPrefix         string              `json:"authHandoffPrefix"`
	Auth                      map[string]AuthTask `json:"auth"`
}

type Clients struct {
	Dynamo reviewsettings.DynamoAPI
	SSM    SSMAPI
	SFN    SFNAPI
	ECS    ECSAPI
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
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return Clients{}, fmt.Errorf("AWS configuration could not be loaded: %w", err)
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return Clients{}, fmt.Errorf("AWS region is not configured")
	}
	return Clients{
		Dynamo: dynamodb.NewFromConfig(cfg),
		SSM:    ssm.NewFromConfig(cfg),
		SFN:    sfn.NewFromConfig(cfg),
		ECS:    ecs.NewFromConfig(cfg),
	}, nil
}

func LoadOutputs(ctx context.Context, api SSMAPI) (Outputs, error) {
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil || out.Parameter == nil || out.Parameter.Value == nil {
		return Outputs{}, fmt.Errorf("hosted operational configuration could not be read")
	}
	var outputs Outputs
	if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &outputs) != nil || outputs.StateMachineArn == "" || outputs.FixtureStateMachineArn == "" || outputs.Bucket == "" {
		return Outputs{}, fmt.Errorf("hosted operational configuration is invalid")
	}
	return outputs, nil
}
