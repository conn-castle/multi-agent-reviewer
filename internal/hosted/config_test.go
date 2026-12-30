package hosted

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type unavailableParameter struct{ err error }

func (f unavailableParameter) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &ssm.GetParameterOutput{}, nil
}

func TestLoadDeploymentFailsOnMissingOrInvalidConfiguration(t *testing.T) {
	for _, api := range []ParameterReader{
		testevidence.Parameters{}, unavailableParameter{},
		testevidence.Parameters{deployment.Parameter: `not json`},
		testevidence.Parameters{deployment.Parameter: `{"schema_version":1}`},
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
	_, err := LoadDeployment(context.Background(), unavailableParameter{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "sensitive response must not escape"}}, deployment.Parameter)
	details, ok := artifacts.ServiceDetails(err)
	if !ok || details.Service != "SSM" || details.Operation != "GetParameter" || details.Code != "AccessDeniedException" || strings.Contains(err.Error(), "sensitive response") {
		t.Fatalf("lost safe service diagnosis: %+v %v", details, err)
	}
	// The authored detail names what could not be read, not only the code.
	if detail := reviewer.FailureMessage(err); !strings.HasPrefix(detail, "deployment snapshot could not be read: ") || !strings.Contains(detail, "code=AccessDeniedException") {
		t.Fatalf("detail=%q", detail)
	}
}

func TestLoadOutputsValid(t *testing.T) {
	jsonVal := `{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:sm","bucket":"test-bucket"}`
	api := testevidence.Parameters{OutputsParameter: jsonVal}
	outputs, err := LoadOutputs(context.Background(), api)
	if err != nil {
		t.Fatalf("LoadOutputs err=%v", err)
	}
	if outputs.StateMachineArn != "arn:sm" || outputs.Bucket != "test-bucket" {
		t.Fatalf("unexpected outputs: %+v", outputs)
	}
	if outputs.LifecycleTable != "mar-lifecycle" {
		t.Fatalf("unexpected lifecycle configuration: %+v", outputs)
	}
}

func TestLoadOutputsRetainsLifecycleConfiguration(t *testing.T) {
	jsonVal := `{"lifecycleTable":"mar-lifecycle",
		"stateMachineArn":"arn:aws:states:us-east-1:123456789012:stateMachine:mar-review",
		"bucket":"mar-artifacts-123456789012",
		"githubAppId":4697897,
		"githubInstallationId":"156094796",
		"lifecycleTable":"mar-lifecycle"
	}`
	outputs, err := LoadOutputs(context.Background(), testevidence.Parameters{OutputsParameter: jsonVal})
	if err != nil {
		t.Fatalf("LoadOutputs err=%v", err)
	}
	if outputs.LifecycleTable != "mar-lifecycle" {
		t.Errorf("LifecycleTable = %q, want mar-lifecycle", outputs.LifecycleTable)
	}
}

func TestLoadOutputsMissingParameterOrError(t *testing.T) {
	for _, api := range []ParameterReader{testevidence.Parameters{}, unavailableParameter{}} {
		if _, err := LoadOutputs(t.Context(), api); err == nil || !strings.Contains(err.Error(), "could not be read") {
			t.Fatalf("%T: unexpected err=%v", api, err)
		}
	}
}

func TestLoadOutputsInvalidJSONOrMissingFields(t *testing.T) {
	for _, value := range []string{`not json`, `{"state_machine_arn":"arn:sm","bucket":"b"}`} {
		if _, err := LoadOutputs(t.Context(), testevidence.Parameters{OutputsParameter: value}); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("%s: unexpected err=%v", value, err)
		}
	}
	// A resume canary is deployed with its one repository or not at all.
	for _, canary := range []string{`"resumeCanaryStateMachineArn":"arn:canary"`, `"resumeCanaryRepository":"acme/canary"`} {
		half := testevidence.Parameters{OutputsParameter: `{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:sm","bucket":"b","githubAppId":1,"githubInstallationId":2,` + canary + `}`}
		if _, err := LoadOutputs(context.Background(), half); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("%s: err=%v", canary, err)
		}
	}
}

func TestLoadOutputsAcceptsNumericOrStringGitHubIDs(t *testing.T) {
	for _, val := range []string{
		`{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:sm","bucket":"test-bucket","githubAppId":4697897,"githubInstallationId":156094796}`,
		`{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:sm","bucket":"test-bucket","githubAppId":"4697897","githubInstallationId":"156094796"}`,
	} {
		outputs, err := LoadOutputs(context.Background(), testevidence.Parameters{OutputsParameter: val})
		if err != nil || outputs.GitHubAppID != 4697897 || outputs.GitHubInstallationID != 156094796 {
			t.Fatalf("%s: %+v %v", val, outputs, err)
		}
	}
	_, err := LoadOutputs(context.Background(), testevidence.Parameters{OutputsParameter: `{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:sm","bucket":"test-bucket","githubAppId":"not-a-number"}`})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("invalid github id accepted: %v", err)
	}
}

func TestLoadOutputsKeepsServiceCodeNotSDKText(t *testing.T) {
	cause := &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "sensitive SDK text"}
	_, err := LoadOutputs(context.Background(), unavailableParameter{err: cause})
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Service != "SSM" || detail.Operation != "GetParameter" || detail.Code != "ParameterNotFound" || !errors.Is(err, cause) {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if !strings.HasPrefix(err.Error(), "hosted operational configuration could not be read: ") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("err=%v", err)
	}
}
