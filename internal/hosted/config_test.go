package hosted

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type fakeSSM struct {
	val *string
	err error
}

func TestLoadDeploymentFailsOnMissingOrInvalidConfiguration(t *testing.T) {
	for _, api := range []*fakeSSM{
		{err: errors.New("missing")}, {},
		{val: aws.String(`not json`)},
		{val: aws.String(`{"schema_version":1}`)},
	} {
		if _, err := LoadDeployment(context.Background(), api, deployment.Parameter); err == nil {
			t.Fatal("accepted unavailable or invalid deployment configuration")
		}
	}
	if _, err := LoadDeployment(context.Background(), nil, ""); err == nil {
		t.Fatal("accepted unconfigured snapshot loader")
	}
}

func TestLoadDeploymentPreservesSafeServiceDiagnosis(t *testing.T) {
	_, err := LoadDeployment(context.Background(), &fakeSSM{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "sensitive response must not escape"}}, deployment.Parameter)
	details, ok := artifacts.ServiceDetails(err)
	if !ok || details.Service != "SSM" || details.Operation != "GetParameter" || details.Code != "AccessDeniedException" || strings.Contains(err.Error(), "sensitive response") {
		t.Fatalf("lost safe service diagnosis: %+v %v", details, err)
	}
	// The authored detail names what could not be read, not only the code.
	if detail := reviewer.FailureMessage(err); !strings.HasPrefix(detail, "deployment snapshot could not be read: ") || !strings.Contains(detail, "code=AccessDeniedException") {
		t.Fatalf("detail=%q", detail)
	}
}

func (f *fakeSSM) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.val == nil {
		return &ssm.GetParameterOutput{}, nil
	}
	return &ssm.GetParameterOutput{
		Parameter: &ssmtypes.Parameter{Value: f.val},
	}, nil
}

func (f *fakeSSM) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, errors.New("put not implemented")
}

func (f *fakeSSM) DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	return nil, errors.New("delete not implemented")
}

func TestLoadOutputsValid(t *testing.T) {
	jsonVal := `{"stateMachineArn":"arn:sm","fixtureStateMachineArn":"arn:fix","bucket":"test-bucket"}`
	api := &fakeSSM{val: aws.String(jsonVal)}
	outputs, err := LoadOutputs(context.Background(), api)
	if err != nil {
		t.Fatalf("LoadOutputs err=%v", err)
	}
	if outputs.StateMachineArn != "arn:sm" || outputs.FixtureStateMachineArn != "arn:fix" || outputs.Bucket != "test-bucket" {
		t.Fatalf("unexpected outputs: %+v", outputs)
	}
	if outputs.LifecycleTable != "" || outputs.LifecycleFixtureDefinitions != nil {
		t.Fatalf("unexpected optional lifecycle configuration: %+v", outputs)
	}
}

func TestLoadOutputsRetainsLifecycleConfiguration(t *testing.T) {
	jsonVal := `{
		"stateMachineArn":"arn:aws:states:us-east-1:123456789012:stateMachine:mar-review",
		"fixtureStateMachineArn":"arn:aws:states:us-east-1:123456789012:stateMachine:mar-fixture",
		"bucket":"mar-artifacts-123456789012",
		"githubAppId":4697897,
		"githubInstallationId":"156094796",
		"lifecycleTable":"mar-lifecycle",
		"lifecycleFixtureDefinitions":[
			"arn:aws:ecs:us-east-1:123456789012:task-definition:mar-fixture-head:12",
			"arn:aws:ecs:us-east-1:123456789012:task-definition:mar-fixture-base:9"
		]
	}`
	outputs, err := LoadOutputs(context.Background(), &fakeSSM{val: aws.String(jsonVal)})
	if err != nil {
		t.Fatalf("LoadOutputs err=%v", err)
	}
	if outputs.LifecycleTable != "mar-lifecycle" {
		t.Errorf("LifecycleTable = %q, want mar-lifecycle", outputs.LifecycleTable)
	}
	wantDefinitions := []string{
		"arn:aws:ecs:us-east-1:123456789012:task-definition:mar-fixture-head:12",
		"arn:aws:ecs:us-east-1:123456789012:task-definition:mar-fixture-base:9",
	}
	if !slices.Equal(outputs.LifecycleFixtureDefinitions, wantDefinitions) {
		t.Errorf("LifecycleFixtureDefinitions = %v, want %v", outputs.LifecycleFixtureDefinitions, wantDefinitions)
	}
}

func TestLoadOutputsMissingParameterOrError(t *testing.T) {
	api := &fakeSSM{err: errors.New("parameter not found")}
	_, err := LoadOutputs(context.Background(), api)
	if err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("unexpected err=%v", err)
	}

	nilValApi := &fakeSSM{val: nil}
	_, err = LoadOutputs(context.Background(), nilValApi)
	if err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("unexpected err=%v", err)
	}
}

func TestLoadOutputsInvalidJSONOrMissingFields(t *testing.T) {
	badJSON := &fakeSSM{val: aws.String(`not json`)}
	_, err := LoadOutputs(context.Background(), badJSON)
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("unexpected err=%v", err)
	}

	missingField := &fakeSSM{val: aws.String(`{"state_machine_arn":"arn:sm","bucket":"b"}`)}
	_, err = LoadOutputs(context.Background(), missingField)
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("unexpected err=%v", err)
	}
	// A resume canary is deployed with its one repository or not at all.
	for _, canary := range []string{`"resumeCanaryStateMachineArn":"arn:canary"`, `"resumeCanaryRepository":"acme/canary"`} {
		half := &fakeSSM{val: aws.String(`{"stateMachineArn":"arn:sm","fixtureStateMachineArn":"arn:fx","bucket":"b","githubAppId":1,"githubInstallationId":2,` + canary + `}`)}
		if _, err := LoadOutputs(context.Background(), half); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("%s: err=%v", canary, err)
		}
	}
}

func TestLoadOutputsAcceptsNumericOrStringGitHubIDs(t *testing.T) {
	for _, val := range []string{
		`{"stateMachineArn":"arn:sm","fixtureStateMachineArn":"arn:fix","bucket":"test-bucket","githubAppId":4697897,"githubInstallationId":156094796}`,
		`{"stateMachineArn":"arn:sm","fixtureStateMachineArn":"arn:fix","bucket":"test-bucket","githubAppId":"4697897","githubInstallationId":"156094796"}`,
	} {
		outputs, err := LoadOutputs(context.Background(), &fakeSSM{val: aws.String(val)})
		if err != nil || outputs.GitHubAppID != 4697897 || outputs.GitHubInstallationID != 156094796 {
			t.Fatalf("%s: %+v %v", val, outputs, err)
		}
	}
	_, err := LoadOutputs(context.Background(), &fakeSSM{val: aws.String(`{"stateMachineArn":"arn:sm","fixtureStateMachineArn":"arn:fix","bucket":"test-bucket","githubAppId":"not-a-number"}`)})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("invalid github id accepted: %v", err)
	}
}

func TestLoadClientsWrapsConfigurationError(t *testing.T) {
	t.Setenv("AWS_PROFILE", "nonexistent-profile-12345")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	_, err := LoadClients(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "AWS configuration could not be loaded") {
		t.Fatalf("unexpected error message: %v", err)
	}
	// The SDK text names the profile; only the MAR message is rendered.
	if detail := reviewer.FailureMessage(err); detail != err.Error() || strings.Contains(detail, "nonexistent-profile-12345") {
		t.Fatalf("detail=%q", detail)
	}
}

func TestLoadClientsValidatesRegion(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	_, err := LoadClients(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AWS region is not configured") {
		t.Fatalf("expected 'AWS region is not configured', got %v", err)
	}
}

func TestLoadClientsSucceedsWithConfiguredRegion(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	t.Setenv("AWS_REGION", "us-east-1")
	clients, err := LoadClients(context.Background())
	if err != nil {
		t.Fatalf("expected success with region, got %v", err)
	}
	if clients.SSM == nil || clients.SFN == nil || clients.ECS == nil {
		t.Fatal("expected non-nil SSM, SFN, and ECS clients")
	}
}

func TestLoadOutputsKeepsServiceCodeNotSDKText(t *testing.T) {
	cause := &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "sensitive SDK text"}
	_, err := LoadOutputs(context.Background(), &fakeSSM{err: cause})
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Service != "SSM" || detail.Operation != "GetParameter" || detail.Code != "ParameterNotFound" || !errors.Is(err, cause) {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if !strings.HasPrefix(err.Error(), "hosted operational configuration could not be read: ") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("err=%v", err)
	}
}
