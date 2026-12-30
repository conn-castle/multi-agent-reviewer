package hosted

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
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
	LifecycleTable              string              `json:"lifecycleTable"`
	DeploymentParameter         string              `json:"deploymentParameter"`
	GitHubAppID                 int64               `json:"githubAppId"`
	GitHubInstallationID        int64               `json:"githubInstallationId"`
	StateMachineArn             string              `json:"stateMachineArn"`
	ResumeCanaryStateMachineArn string              `json:"resumeCanaryStateMachineArn,omitempty"`
	ResumeCanaryRepository      string              `json:"resumeCanaryRepository,omitempty"`
	Bucket                      string              `json:"bucket"`
	AuthHandoffPrefix           string              `json:"authHandoffPrefix"`
	Auth                        map[string]AuthTask `json:"auth"`

	// Each lifecycle operation decodes only its group so malformed fields
	// for another operation cannot prevent it from running.
	ReviewCluster
	History
	Migration
	Replay
	Status
}

type ReviewCluster struct {
	ClusterName string `json:"clusterName"`
}

type History struct {
	HistoryCluster      string `json:"historyCluster"`
	HistoryReaderSecret string `json:"historyReaderSecret"`
}

type Migration struct {
	LifecycleSQL SQLTask `json:"lifecycleSQL"`
}

type SQLTask struct {
	Cluster, Definition     string
	Subnets, SecurityGroups []string
}

type Replay struct {
	LifecycleReplayFunction string `json:"lifecycleReplayFunction"`
	SettingsTable           string `json:"settingsTable"`
}

type Status struct {
	LifecycleStatusFunction string `json:"lifecycleStatusFunction"`
}

// ParameterReader reads the deployed configuration parameters.
type ParameterReader interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

// LoadSecret returns the decrypted value and whether the parameter exists.
// An existing parameter can have a nil value.
func LoadSecret(ctx context.Context, api ParameterReader, name string) (*string, bool, error) {
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err != nil || out == nil || out.Parameter == nil {
		return nil, false, err
	}
	return out.Parameter.Value, true, nil
}

func LoadOutputs(ctx context.Context, api ParameterReader) (Outputs, error) {
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil {
		return Outputs{}, serviceFailure(ctx, "hosted operational configuration could not be read", "SSM", "GetParameter", OutputsParameter, err)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return Outputs{}, failure.New("hosted operational configuration could not be read")
	}
	var decoded struct {
		Outputs
		GitHubAppID          json.RawMessage `json:"githubAppId"`
		GitHubInstallationID json.RawMessage `json:"githubInstallationId"`
	}
	if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &decoded) != nil || decoded.LifecycleTable == "" || decoded.StateMachineArn == "" || decoded.Bucket == "" || (decoded.ResumeCanaryStateMachineArn == "") != (decoded.ResumeCanaryRepository == "") {
		return Outputs{}, failure.New("hosted operational configuration is invalid")
	}
	appID, appErr := parseGitHubID(decoded.GitHubAppID)
	installationID, installationErr := parseGitHubID(decoded.GitHubInstallationID)
	if appErr != nil || installationErr != nil {
		return Outputs{}, failure.New("hosted operational configuration is invalid")
	}
	decoded.Outputs.GitHubAppID = appID
	decoded.Outputs.GitHubInstallationID = installationID
	return decoded.Outputs, nil
}

func LoadDeployment(ctx context.Context, api ParameterReader, parameter string) (deployment.Snapshot, error) {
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
