package githubonboarding

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

type fakeCloudFormation struct {
	stack  types.Stack
	update *cloudformation.UpdateStackInput
}

type connectSSM struct{ values map[string]string }

func (s *connectSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	value, ok := s.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}
func (s *connectSSM) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		if value, ok := s.values[name]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(value)})
		}
	}
	return out, nil
}
func (s *connectSSM) GetParametersByPath(_ context.Context, in *ssm.GetParametersByPathInput, _ ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	out := &ssm.GetParametersByPathOutput{}
	for name, value := range s.values {
		if strings.HasPrefix(name, aws.ToString(in.Path)) {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(value)})
		}
	}
	return out, nil
}
func (s *connectSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	name := aws.ToString(in.Name)
	if _, ok := s.values[name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	s.values[name] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}
func (s *connectSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	name := aws.ToString(in.Name)
	if _, ok := s.values[name]; !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	delete(s.values, name)
	return &ssm.DeleteParameterOutput{}, nil
}

func (f *fakeCloudFormation) DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	return &cloudformation.DescribeStacksOutput{Stacks: []types.Stack{f.stack}}, nil
}
func (f *fakeCloudFormation) UpdateStack(_ context.Context, in *cloudformation.UpdateStackInput, _ ...func(*cloudformation.Options)) (*cloudformation.UpdateStackOutput, error) {
	f.update = in
	f.stack.StackStatus = types.StackStatusUpdateComplete
	for _, p := range in.Parameters {
		if p.ParameterValue == nil {
			continue
		}
		for i := range f.stack.Parameters {
			if aws.ToString(f.stack.Parameters[i].ParameterKey) == aws.ToString(p.ParameterKey) {
				f.stack.Parameters[i].ParameterValue = p.ParameterValue
			}
		}
	}
	return &cloudformation.UpdateStackOutput{}, nil
}

func TestConnectionUpdatePreservesEveryOtherParameter(t *testing.T) {
	f := &fakeCloudFormation{stack: types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusUpdateComplete, Parameters: []types.Parameter{{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}}
	if err := updateConnection(context.Background(), f, &f.stack, 123, 456, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !aws.ToBool(f.update.UsePreviousTemplate) {
		t.Fatal("did not preserve template")
	}
	for _, p := range f.update.Parameters {
		switch aws.ToString(p.ParameterKey) {
		case "GitHubAppId":
			if aws.ToString(p.ParameterValue) != "123" {
				t.Fatal("wrong app ID")
			}
		case "GitHubInstallationId":
			if aws.ToString(p.ParameterValue) != "456" {
				t.Fatal("wrong installation ID")
			}
		default:
			if !aws.ToBool(p.UsePreviousValue) || p.ParameterValue != nil {
				t.Fatal("other parameter not preserved")
			}
		}
	}
}

func TestRolledBackOwnedStackCanResume(t *testing.T) {
	f := &fakeCloudFormation{stack: types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusUpdateRollbackComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("release")}}}}
	if _, err := loadOwnedStack(context.Background(), f, "release"); err != nil {
		t.Fatalf("rollback blocked retry: %v", err)
	}
}

func TestInstallationValidationAllowsSelectedAndAllButNoPermissionDrift(t *testing.T) {
	for _, selection := range []string{"selected", "all"} {
		i := installation{ID: 2, RepositorySelection: selection, Permissions: permissions()}
		i.Permissions["metadata"] = "read"
		if err := validateInstallation(i); err != nil {
			t.Fatalf("%s: %v", selection, err)
		}
	}
	i := installation{ID: 2, RepositorySelection: "selected", Permissions: permissions()}
	i.Permissions["administration"] = "write"
	if validateInstallation(i) == nil {
		t.Fatal("accepted excess permission")
	}
}

func TestAppAndWebhookConfigurationAreVerified(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	request := Request{Owner: "conn-castle", OwnerType: "Organization", WebhookURL: "https://webhook.example/"}
	hookURL := request.WebhookURL
	result := Result{ID: 123, Slug: "mar-test", ClientID: "id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing App authentication")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app":
			json.NewEncoder(w).Encode(result)
		case "/app/hook/config":
			json.NewEncoder(w).Encode(map[string]string{"url": hookURL, "insecure_ssl": "0"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := appAPI{BaseURL: server.URL, AppID: 123, Key: keyPEM, Now: func() time.Time { return time.Now().UTC() }}
	if err = a.verifyApp(context.Background(), request, result); err != nil {
		t.Fatal(err)
	}
	request.WebhookURL = "https://wrong.example/"
	if a.verifyApp(context.Background(), request, result) == nil {
		t.Fatal("accepted wrong webhook URL")
	}
}

func TestVerifyAppAcceptsSecureInsecureSSLEncodings(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	request := Request{Owner: "conn-castle", OwnerType: "Organization", WebhookURL: "https://webhook.example/"}
	result := Result{ID: 123, Slug: "mar-test", ClientID: "id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	secure := []string{
		`{"url":"https://webhook.example/","insecure_ssl":"0"}`,
		`{"url":"https://webhook.example/","insecure_ssl":0}`,
		`{"url":"https://webhook.example/","insecure_ssl":null}`,
		`{"url":"https://webhook.example/"}`,
	}
	insecure := []string{
		`{"url":"https://webhook.example/","insecure_ssl":"1"}`,
		`{"url":"https://webhook.example/","insecure_ssl":1}`,
	}
	for _, body := range secure {
		server := httptest.NewServer(hookConfigServer(t, result, body))
		a := appAPI{HTTP: server.Client(), BaseURL: server.URL, AppID: 123, Key: keyPEM, Now: func() time.Time { return time.Now().UTC() }}
		if err = a.verifyApp(context.Background(), request, result); err != nil {
			t.Fatalf("secure hook %s rejected: %v", body, err)
		}
		server.Close()
	}
	for _, body := range insecure {
		server := httptest.NewServer(hookConfigServer(t, result, body))
		a := appAPI{HTTP: server.Client(), BaseURL: server.URL, AppID: 123, Key: keyPEM, Now: func() time.Time { return time.Now().UTC() }}
		if a.verifyApp(context.Background(), request, result) == nil {
			t.Fatalf("insecure hook %s accepted", body)
		}
		server.Close()
	}
}

func hookConfigServer(t *testing.T, app Result, hookJSON string) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing App authentication")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app":
			json.NewEncoder(w).Encode(app)
		case "/app/hook/config":
			w.Write([]byte(hookJSON))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestConnectResumesAndCompletesWithoutSecretHandoff(t *testing.T) {
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	state := strings.Repeat("b", 43)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	req := Request{State: state, Owner: "conn-castle", OwnerType: "Organization", Admin: "admin-user", AppName: "MAR conn-castle test", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	result := Result{ID: 123, Slug: "mar-test", ClientID: "client-id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	reqRaw, _ := json.Marshal(req)
	resultRaw, _ := json.Marshal(result)
	if len(resultRaw) > 4096 {
		t.Fatalf("real RSA result exceeds Standard Parameter Store: %d", len(resultRaw))
	}
	params := &connectSSM{values: map[string]string{path(state, "request"): string(reqRaw), path(state, "result"): string(resultRaw), path(state, "complete"): result.Slug, management.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/admin-user":
			json.NewEncoder(w).Encode(management.User{ID: 77, Login: "admin-user", Type: "User"})
		case "/app":
			json.NewEncoder(w).Encode(result)
		case "/app/hook/config":
			json.NewEncoder(w).Encode(map[string]string{"url": req.WebhookURL, "insecure_ssl": "0"})
		case "/app/installations":
			p := permissions()
			p["metadata"] = "read"
			json.NewEncoder(w).Encode([]installation{{ID: 456, Account: Owner{Login: req.Owner, ID: 1, Type: req.OwnerType}, Permissions: p, RepositorySelection: "selected"}})
		case "/app/installations/456/access_tokens":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"token": "installation-token"})
		case "/installation/repositories":
			json.NewEncoder(w).Encode(map[string]int{"total_count": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("release")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String(req.ManagementURL)}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String(req.WebhookURL)}}, Parameters: []types.Parameter{{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	cfn := &fakeCloudFormation{stack: stack}
	var out bytes.Buffer
	err = Connect(context.Background(), ConnectOptions{Owner: req.Owner, OwnerType: req.OwnerType, Admin: req.Admin, BundleID: "release", Out: &out, Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: cfn, HTTP: server.Client(), GitHubAPI: server.URL, ManagementGitHub: management.GitHub{HTTP: server.Client(), APIURL: server.URL, OAuthURL: server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, management.ConfigParameter} {
		if params.values[name] == "" {
			t.Fatalf("missing canonical %s", name)
		}
	}
	for _, name := range []string{"request", "result", "complete", "ready", "failed"} {
		if _, ok := params.values[path(state, name)]; ok {
			t.Fatalf("temporary %s retained", name)
		}
	}
	if cfn.update == nil || !strings.Contains(out.String(), "GitHub connected as mar-test") {
		t.Fatalf("incomplete connection: %s", out.String())
	}
}

func TestConnectDoesNotPersistCanonicalSecretsWhenVerificationFails(t *testing.T) {
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	state := strings.Repeat("c", 43)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	req := Request{State: state, Owner: "conn-castle", OwnerType: "Organization", Admin: "admin-user", AppName: "MAR conn-castle test", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	result := Result{ID: 123, Slug: "mar-test", ClientID: "client-id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	reqRaw, _ := json.Marshal(req)
	resultRaw, _ := json.Marshal(result)
	params := &connectSSM{values: map[string]string{path(state, "request"): string(reqRaw), path(state, "result"): string(resultRaw), path(state, "complete"): result.Slug, management.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app":
			json.NewEncoder(w).Encode(result)
		case "/app/hook/config":
			json.NewEncoder(w).Encode(map[string]string{"url": "https://wrong.example/", "insecure_ssl": "0"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("release")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String(req.ManagementURL)}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String(req.WebhookURL)}}, Parameters: []types.Parameter{{ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	err = Connect(context.Background(), ConnectOptions{Owner: req.Owner, OwnerType: req.OwnerType, Admin: req.Admin, BundleID: "release", Out: &bytes.Buffer{}, Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: stack}, HTTP: server.Client(), GitHubAPI: server.URL, ManagementGitHub: management.GitHub{HTTP: server.Client(), APIURL: server.URL, OAuthURL: server.URL}})
	if err == nil {
		t.Fatal("verification failure accepted")
	}
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, management.ConfigParameter} {
		if params.values[name] != "" {
			t.Fatalf("canonical %s written before verification succeeded", name)
		}
	}
}

func TestConnectValidatesAdminBeforeCreatingAttempt(t *testing.T) {
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	params := &connectSSM{values: map[string]string{management.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("release")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String("https://management.example")}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String("https://webhook.example/")}}, Parameters: []types.Parameter{{ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	err := Connect(context.Background(), ConnectOptions{Owner: "conn-castle", OwnerType: "Organization", Admin: "misspelled", BundleID: "release", Out: &bytes.Buffer{}, Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: stack}, ManagementGitHub: management.GitHub{HTTP: server.Client(), APIURL: server.URL, OAuthURL: server.URL}})
	if err == nil {
		t.Fatal("missing admin accepted")
	}
	for name := range params.values {
		if strings.HasPrefix(name, Prefix) {
			t.Fatal("attempt created before admin validation")
		}
	}
}
