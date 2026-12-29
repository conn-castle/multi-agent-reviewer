package managementconfig

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

type fakeParameters struct {
	value   string
	put     *ssm.PutParameterInput
	absent  bool
	gets    int
	batches int
}

func (p *fakeParameters) lookup(name string) (*ssmtypes.Parameter, error) {
	if name == OutputsParameter {
		return &ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(`{"url":"https://workspace.example/"}`)}, nil
	}
	if p.absent {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(p.value)}, nil
}
func (p *fakeParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	p.gets++
	param, err := p.lookup(aws.ToString(in.Name))
	if err != nil {
		return nil, err
	}
	return &ssm.GetParameterOutput{Parameter: param}, nil
}
func (p *fakeParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	p.batches++
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		param, err := p.lookup(name)
		if err != nil {
			out.InvalidParameters = append(out.InvalidParameters, name)
			continue
		}
		out.Parameters = append(out.Parameters, *param)
	}
	return out, nil
}
func (p *fakeParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.put = in
	if p.value != "" && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	p.value = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func TestConfigureGeneratedOwnerSecureStorageAndPreservesIdentity(t *testing.T) {
	p := &fakeParameters{}
	ctx := context.Background()
	err := ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(p.put.Name) != ConfigParameter || p.put.Type != ssmtypes.ParameterTypeSecureString || aws.ToBool(p.put.Overwrite) {
		t.Fatal("unsafe config write")
	}
	getsBefore, batchesBefore := p.gets, p.batches
	c, err := LoadConfig(ctx, p)
	if err != nil || c.Owner.ID != 10 || c.Owner.Login != "owner" || c.Origin != "https://workspace.example" {
		t.Fatal("owner not bound to stable ID")
	}
	if p.batches-batchesBefore != 1 || p.gets != getsBefore {
		t.Fatalf("config load was not one GetParameters call: batches=%d gets=%d", p.batches-batchesBefore, p.gets-getsBefore)
	}
	if err = ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret"); err != nil {
		t.Fatalf("same generated configuration did not resume: %v", err)
	}
	if err = ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "different"); err == nil {
		t.Fatal("generated configuration replaced a different secret")
	}
	if err = ConfigureGeneratedOwner(ctx, p, User{ID: 20, Login: "alice", Type: "User"}, "client", "secret"); err == nil {
		t.Fatal("owner silently replaced")
	}
	next, err := LoadConfig(ctx, p)
	if err != nil || next.Generation != c.Generation || next.Owner.ID != c.Owner.ID {
		t.Fatal("refused owner change modified the saved generation or owner")
	}
	for _, origin := range []string{"http://localhost", "https://host/path", "https://host?x=1", "https://user:pass@host"} {
		next.Origin = origin
		if next.Valid() {
			t.Fatalf("accepted unsafe origin %s", origin)
		}
	}
	var stored map[string]any
	if json.Unmarshal([]byte(p.value), &stored) != nil {
		t.Fatal("invalid stored config")
	}
	if _, exists := stored["origin"]; exists {
		t.Fatal("deployment origin duplicated in secret")
	}
	p.absent = true
	if _, err := LoadConfig(ctx, p); !errors.Is(err, ErrMissing) {
		t.Fatal("missing config not distinguished")
	}
}

type generatedRaceParameters struct {
	stored      string
	configLoads int
}

func (p *generatedRaceParameters) outputs() ssmtypes.Parameter {
	return ssmtypes.Parameter{Name: aws.String(OutputsParameter), Value: aws.String(`{"url":"https://workspace.example/"}`)}
}

func (p *generatedRaceParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) != OutputsParameter {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	out := p.outputs()
	return &ssm.GetParameterOutput{Parameter: &out}, nil
}

func (p *generatedRaceParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	p.configLoads++
	out := &ssm.GetParametersOutput{Parameters: []ssmtypes.Parameter{p.outputs()}}
	if p.configLoads > 1 {
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(ConfigParameter), Value: aws.String(p.stored)})
		return out, nil
	}
	out.InvalidParameters = append(out.InvalidParameters, ConfigParameter)
	return out, nil
}

func (p *generatedRaceParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, &ssmtypes.ParameterAlreadyExists{}
}

func TestConfigureGeneratedResumesMatchingConcurrentWrite(t *testing.T) {
	stored := Config{ClientID: "client", ClientSecret: "secret", Owner: User{ID: 10, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := &generatedRaceParameters{stored: string(raw)}
	err = ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	storedConfig, err := LoadConfig(ctx, p)
	if err != nil || storedConfig.Owner.ID != 10 || storedConfig.Origin != "https://workspace.example" {
		t.Fatalf("matching concurrent write: %+v %v", storedConfig, err)
	}
	if err = ConfigureGeneratedOwner(ctx, &generatedRaceParameters{stored: string(raw)}, User{ID: 10, Login: "owner", Type: "User"}, "client", "different"); err == nil {
		t.Fatal("mismatched concurrent write accepted")
	}
}

// outputsParameters fails the deployment-outputs read with err and records
// whether configuration was written.
type outputsParameters struct {
	err   error
	wrote bool
}

func (p *outputsParameters) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return nil, p.err
}
func (p *outputsParameters) GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	return &ssm.GetParametersOutput{}, nil
}
func (p *outputsParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.wrote = true
	return &ssm.PutParameterOutput{}, nil
}

func TestConfigureDistinguishesMissingFromUnreadableOutputs(t *testing.T) {
	for _, tc := range []struct {
		name, reason, message, code string
		err                         error
	}{
		{"absent", "outputs_missing", "check the application stack and its Parameter Store outputs", "", &ssmtypes.ParameterNotFound{Message: aws.String("raw-ssm-message")}},
		{"throttled", "outputs_read_failed", "management deployment outputs could not be read (ThrottlingException); retry the saved browser setup", "ThrottlingException", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "raw-ssm-message"}},
		{"denied", "outputs_read_failed", "management deployment outputs could not be read (AccessDeniedException); retry the saved browser setup", "AccessDeniedException", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw-ssm-message"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outputsParameters{err: tc.err}
			err := ConfigureGeneratedOwner(context.Background(), p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
			if err == nil || !strings.Contains(err.Error(), tc.message) || strings.Contains(err.Error(), "raw-ssm-message") {
				t.Fatalf("configure error: %v", err)
			}
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != tc.reason {
				t.Fatalf("error %#v, want reason %s", err, tc.reason)
			}
			d, ok := artifacts.ServiceDetails(err)
			if tc.code != "" && (!ok || d.Code != tc.code || d.Service != "SSM" || d.Operation != "GetParameter") {
				t.Fatalf("service metadata: %+v %v", d, ok)
			}
			if tc.code != "" && strings.Contains(err.Error(), "install a release") {
				t.Fatal("retryable read told the operator to install a release")
			}
			if p.wrote {
				t.Fatal("configuration written without deployment outputs")
			}
		})
	}
}

func TestGeneratedOwnerKeepsApprovedIDAfterUsernameReassignment(t *testing.T) {
	ctx := context.Background()
	p := &fakeParameters{}
	// No GitHub lookup client is passed: a later owner of this handle must
	// never become the installation's administrator.
	approved := User{ID: 77, Login: "reassigned-handle", Type: "User"}
	err := ConfigureGeneratedOwner(ctx, p, approved, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	storedConfig, err := LoadConfig(ctx, p)
	if err != nil || storedConfig.Owner.ID != 77 {
		t.Fatalf("approved administrator not stored: %+v %v", storedConfig, err)
	}
	approved.Login = "renamed-owner"
	if err := ConfigureGeneratedOwner(ctx, p, approved, "client", "secret"); err != nil {
		t.Fatalf("rename prevented idempotent recovery: %v", err)
	}
	approved.ID = 999
	if err := ConfigureGeneratedOwner(ctx, p, approved, "client", "secret"); err == nil {
		t.Fatal("a different numeric identity replaced the administrator")
	}
	config, err := LoadConfig(ctx, p)
	if err != nil || config.Owner.ID != 77 {
		t.Fatalf("owner changed: %+v %v", config.Owner, err)
	}
}
