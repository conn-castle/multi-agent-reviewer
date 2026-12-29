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

// SQLTask is the database task binding, published in Outputs and passed to the
// schema provisioning custom resource.
type SQLTask struct {
	Cluster, Definition     string
	Subnets, SecurityGroups []string
}

// Outputs are the deployed operational identities. The resume canary
// exists only in a deployment synthesized with the resumeCanaryRepository
// context, and serves only that repository.
type Outputs struct {
	LifecycleTable              string              `json:"lifecycleTable"`
	DeploymentParameter         string              `json:"deploymentParameter"`
	SettingsTable               string              `json:"settingsTable"`
	GitHubAppID                 int64               `json:"githubAppId"`
	GitHubInstallationID        int64               `json:"githubInstallationId"`
	StateMachineArn             string              `json:"stateMachineArn"`
	FixtureStateMachineArn      string              `json:"fixtureStateMachineArn,omitempty"`
	ResumeCanaryStateMachineArn string              `json:"resumeCanaryStateMachineArn,omitempty"`
	ResumeCanaryRepository      string              `json:"resumeCanaryRepository,omitempty"`
	ClusterName                 string              `json:"clusterName"`
	Bucket                      string              `json:"bucket"`
	ClaudeSetupTokenParameter   string              `json:"claudeSetupTokenParameter"`
	AuthHandoffPrefix           string              `json:"authHandoffPrefix"`
	Auth                        map[string]AuthTask `json:"auth"`
	HistoryCluster              string              `json:"historyCluster"`
	HistoryReaderSecret         string              `json:"historyReaderSecret"`
	LifecycleSQL                SQLTask             `json:"lifecycleSQL"`
	LifecycleReplayFunction     string              `json:"lifecycleReplayFunction"`
	LifecycleStatusFunction     string              `json:"lifecycleStatusFunction"`
}

// UnmarshalJSON accepts each GitHub ID as a number or, as the stack publishes
// it, a string. Readers check that the fields they need are present.
func (o *Outputs) UnmarshalJSON(raw []byte) error {
	type fields Outputs
	decoded := struct {
		*fields
		GitHubAppID          json.RawMessage `json:"githubAppId"`
		GitHubInstallationID json.RawMessage `json:"githubInstallationId"`
	}{fields: (*fields)(o)}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	var err error
	if o.GitHubAppID, err = parseGitHubID(decoded.GitHubAppID); err != nil {
		return err
	}
	o.GitHubInstallationID, err = parseGitHubID(decoded.GitHubInstallationID)
	return err
}

// ParameterReader reads the deployed configuration parameters.
type ParameterReader interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

func LoadOutputs(ctx context.Context, api ParameterReader) (Outputs, error) {
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil {
		return Outputs{}, serviceFailure(ctx, "hosted operational configuration could not be read", "SSM", "GetParameter", OutputsParameter, err)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return Outputs{}, failure.New("hosted operational configuration could not be read")
	}
	var outputs Outputs
	if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &outputs) != nil || outputs.LifecycleTable == "" || outputs.StateMachineArn == "" || outputs.Bucket == "" || (outputs.ResumeCanaryStateMachineArn == "") != (outputs.ResumeCanaryRepository == "") {
		return Outputs{}, failure.New("hosted operational configuration is invalid")
	}
	return outputs, nil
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
