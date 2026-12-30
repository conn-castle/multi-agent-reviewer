package githubonboarding

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

// fakeCloudFormation completes an update immediately unless script lists the
// statuses successive DescribeStacks calls observe after UpdateStack.
type fakeCloudFormation struct {
	stack       types.Stack
	update      *cloudformation.UpdateStackInput
	script      []types.StackStatus
	updateErr   error
	describeErr error
}

// memoryParameters is an in-memory Parameter Store; failGet, failPut and failDelete
// make GetParameter, PutParameter or DeleteParameter fail for a name with an
// AWS API error whose text must never surface. failPutSuffix does the same
// for every name with that suffix (attempt names contain a random state).
//
// pageSize > 0 splits GetParametersByPath listings into pages of that many
// parameters in name order, as SSM does with NextToken; afterList runs once
// each listing page has been read, standing in for a concurrent writer.
type memoryParameters struct {
	values                       map[string]string
	after                        string
	then                         func()
	secure                       map[string]bool
	failedPuts                   int
	failGet, failPut, failDelete map[string]string
	failPutSuffix                map[string]string
	puts, deletes                []string
	pageSize                     int
	afterList                    func()
	incompleteRead               string
}

func (s *memoryParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	name := aws.ToString(in.Name)
	// Run the competing write once, after this read has captured its result.
	if s.then != nil && name == s.after {
		defer s.then()
		s.then = nil
	}
	if s.incompleteRead != "" && name == s.incompleteRead {
		return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name}}, nil
	}
	if code := s.failGet[name]; code != "" {
		return nil, &smithy.GenericAPIError{Code: code, Message: "raw service text"}
	}
	value, ok := s.values[name]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	if s.secure[name] && !aws.ToBool(in.WithDecryption) {
		value = "opaque encrypted value"
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}
func (s *memoryParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		if value, ok := s.values[name]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(value)})
		}
	}
	return out, nil
}
func (s *memoryParameters) GetParametersByPath(_ context.Context, in *ssm.GetParametersByPathInput, _ ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	if s.afterList != nil {
		defer s.afterList()
	}
	var names []string
	for name := range s.values {
		if strings.HasPrefix(name, aws.ToString(in.Path)) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	start := 0
	if in.NextToken != nil {
		start, _ = strconv.Atoi(aws.ToString(in.NextToken))
	}
	end := len(names)
	if s.pageSize > 0 && start+s.pageSize < end {
		end = start + s.pageSize
	}
	out := &ssm.GetParametersByPathOutput{}
	for _, name := range names[start:end] {
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(s.values[name])})
	}
	if end < len(names) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
func (s *memoryParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	name := aws.ToString(in.Name)
	if code := s.failPut[name]; code != "" {
		s.failedPuts++
		return nil, &smithy.GenericAPIError{Code: code, Message: "raw service text"}
	}
	for suffix, code := range s.failPutSuffix {
		if strings.HasSuffix(name, suffix) {
			s.failedPuts++
			return nil, &smithy.GenericAPIError{Code: code, Message: "raw service text"}
		}
	}
	if _, ok := s.values[name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[name] = aws.ToString(in.Value)
	if s.secure != nil {
		s.secure[name] = in.Type == ssmtypes.ParameterTypeSecureString
	}
	s.puts = append(s.puts, name)
	return &ssm.PutParameterOutput{}, nil
}
func (s *memoryParameters) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	name := aws.ToString(in.Name)
	if code := s.failDelete[name]; code != "" {
		return nil, &smithy.GenericAPIError{Code: code, Message: "raw service text"}
	}
	if _, ok := s.values[name]; !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	delete(s.values, name)
	s.deletes = append(s.deletes, name)
	return &ssm.DeleteParameterOutput{}, nil
}

func (f *fakeCloudFormation) DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	if f.update != nil && f.describeErr != nil {
		return nil, f.describeErr
	}
	if f.update != nil && len(f.script) > 0 {
		f.stack.StackStatus, f.script = f.script[0], f.script[1:]
	}
	return &cloudformation.DescribeStacksOutput{Stacks: []types.Stack{f.stack}}, nil
}
func (f *fakeCloudFormation) UpdateStack(_ context.Context, in *cloudformation.UpdateStackInput, _ ...func(*cloudformation.Options)) (*cloudformation.UpdateStackOutput, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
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
	f := &fakeCloudFormation{stack: types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusUpdateComplete, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}, {ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}}
	if err := UpdateConnection(context.Background(), f, &f.stack, 123, 456); err != nil {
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
	f := &fakeCloudFormation{stack: types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusUpdateRollbackComplete, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}}, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}}}
	if _, err := loadOwnedStack(context.Background(), f, strings.Repeat("a", 64)); err != nil {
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
	i.Permissions["issues"] = "read"
	if err := validateInstallation(i); err != nil {
		t.Fatalf("optional issues:read rejected: %v", err)
	}
	i.Permissions["issues"] = "write"
	i.Permissions["statuses"] = "read"
	if err := validateInstallation(i); err == nil || !strings.Contains(err.Error(), "issues, statuses") {
		t.Fatalf("accepted or omitted excess permissions: %v", err)
	}
}

func TestAppAndWebhookConfigurationAreVerified(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	request := Request{AdminID: 77, Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", WebhookURL: "https://webhook.example/"}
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
	request := Request{AdminID: 77, Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", WebhookURL: "https://webhook.example/"}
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
	// The owner chose a different App name on GitHub. Connection must use
	// the returned identity rather than requiring the suggested name.
	req := Request{State: state, Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "admin-user", AdminID: 77, AppName: "MAR conn-castle", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	result := Result{ID: 123, Slug: "mar-test", ClientID: "client-id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	reqRaw, _ := json.Marshal(req)
	resultRaw, _ := json.Marshal(result)
	if len(resultRaw) > 4096 {
		t.Fatalf("real RSA result exceeds Standard Parameter Store: %d", len(resultRaw))
	}
	params := &memoryParameters{values: map[string]string{path(state, "request"): string(reqRaw), path(state, "result"): string(resultRaw), path(state, "complete"): result.Slug, managementconfig.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/admin-user":
			json.NewEncoder(w).Encode(managementconfig.User{ID: 77, Login: "admin-user", Type: "User"})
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
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String(req.ManagementURL)}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String(req.WebhookURL)}}, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}, {ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	cfn := &fakeCloudFormation{stack: stack}
	err = Connect(context.Background(), ConnectOptions{LifecycleURL: req.LifecycleURL, Owner: req.Owner, OwnerID: req.OwnerID, OwnerType: req.OwnerType, Admin: req.Admin, AdminID: req.AdminID, BundleID: strings.Repeat("a", 64), Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: cfn, HTTP: server.Client(), GitHubAPI: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, managementconfig.ConfigParameter} {
		if params.values[name] == "" {
			t.Fatalf("missing canonical %s", name)
		}
	}
	for _, name := range []string{"request", "result", "complete", "ready", "failed"} {
		if _, ok := params.values[path(state, name)]; ok {
			t.Fatalf("temporary %s retained", name)
		}
	}
	if cfn.update == nil {
		t.Fatal("connection completed without updating its saved App/installation parameters")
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
	req := Request{State: state, Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "admin-user", AdminID: 77, AppName: "MAR conn-castle test", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	result := Result{ID: 123, Slug: "mar-test", ClientID: "client-id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	reqRaw, _ := json.Marshal(req)
	resultRaw, _ := json.Marshal(result)
	params := &memoryParameters{values: map[string]string{path(state, "request"): string(reqRaw), path(state, "result"): string(resultRaw), path(state, "complete"): result.Slug, managementconfig.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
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
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String(req.ManagementURL)}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String(req.WebhookURL)}}, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	err = Connect(context.Background(), ConnectOptions{LifecycleURL: req.LifecycleURL, Owner: req.Owner, OwnerID: req.OwnerID, OwnerType: req.OwnerType, Admin: req.Admin, AdminID: req.AdminID, BundleID: strings.Repeat("a", 64), Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: stack}, HTTP: server.Client(), GitHubAPI: server.URL})
	if err == nil {
		t.Fatal("verification failure accepted")
	}
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, managementconfig.ConfigParameter} {
		if params.values[name] != "" {
			t.Fatalf("canonical %s written before verification succeeded", name)
		}
	}
}

func TestConnectValidatesAdminBeforeCreatingAttempt(t *testing.T) {
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	params := &memoryParameters{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	stack := types.Stack{StackName: aws.String("MultiAgentReviewer"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String("https://management.example")}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String("https://webhook.example/")}}, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("0")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("0")}}}
	err := Connect(context.Background(), ConnectOptions{LifecycleURL: "https://lifecycle.example", Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "misspelled", BundleID: strings.Repeat("a", 64), Now: func() time.Time { return now }}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: stack}})
	if typed := wantReason(t, err, "admin_invalid"); !strings.Contains(typed.Message, "approved numeric GitHub administrator") {
		t.Fatal("missing approved administrator identity accepted")
	}
	for name := range params.values {
		if strings.HasPrefix(name, Prefix) {
			t.Fatal("attempt created before admin validation")
		}
	}
}

func TestConnectSuggestsReadableAppNamesWithinGitHubLimit(t *testing.T) {
	for _, test := range []struct{ owner, want string }{
		{"conn-castle", "MAR conn-castle"},
		{strings.Repeat("a", 39), "MAR " + strings.Repeat("a", 30)},
	} {
		t.Run(test.owner, func(t *testing.T) {
			params := &memoryParameters{values: map[string]string{}}
			stop := errors.New("test captured the GitHub setup request")
			var offered *Request
			err := Connect(context.Background(), ConnectOptions{
				LifecycleURL: "https://lifecycle.example",
				Owner:        test.owner, OwnerType: "Organization", OwnerID: 1,
				Admin: "admin-user", AdminID: 77, BundleID: strings.Repeat("a", 64),
				OnRequest: func(req Request) error { offered = &req; return stop },
			}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: connectionStack("0", "0")}})
			if !errors.Is(err, stop) || offered == nil {
				t.Fatalf("setup request was not offered: %v", err)
			}
			if offered.AppName != test.want {
				t.Fatalf("suggested App name = %q, want %q", offered.AppName, test.want)
			}
		})
	}
}

func useFastStackPoll(t *testing.T) {
	t.Helper()
	original := stackPollInterval
	stackPollInterval = time.Millisecond
	t.Cleanup(func() { stackPollInterval = original })
}

func wantReason(t *testing.T, err error, reason string) *Error {
	t.Helper()
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != reason {
		t.Fatalf("want reason %s, got %#v", reason, err)
	}
	if strings.Contains(err.Error(), "raw service text") {
		t.Fatalf("message exposed SDK text: %v", err)
	}
	return typed
}

func connectionStack(appID, installationID string) types.Stack {
	return types.Stack{StackName: aws.String("MultiAgentReviewer"), StackId: aws.String("stack-id"), StackStatus: types.StackStatusUpdateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: []types.Output{{OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String("https://management.example")}, {OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String("https://webhook.example/")}}, Parameters: []types.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}, {ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String(appID)}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String(installationID)}}}
}

func TestUpdateConnectionFailureStatesAreNotSuccess(t *testing.T) {
	useFastStackPoll(t)
	for _, test := range []struct {
		name, reason, message string
		script                []types.StackStatus
		updateErr, describe   error
	}{
		{name: "rolled back", reason: "connection_update_rolled_back", message: "resume the saved browser setup", script: []types.StackStatus{types.StackStatusUpdateInProgress, types.StackStatusUpdateRollbackInProgress, types.StackStatusUpdateRollbackComplete}},
		{name: "failed state", reason: "connection_update_failed_state", message: "ended in UPDATE_FAILED", script: []types.StackStatus{types.StackStatusUpdateInProgress, types.StackStatusUpdateFailed}},
		{name: "describe denied", reason: "connection_update_uninspectable", message: "(AccessDenied)", describe: &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw service text"}},
		{name: "update rejected", reason: "connection_update_failed", message: "(ValidationError)", updateErr: &smithy.GenericAPIError{Code: "ValidationError", Message: "raw service text"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := logctxtest.Capture(t, "githubonboarding")
			f := &fakeCloudFormation{stack: connectionStack("0", "0"), script: test.script, updateErr: test.updateErr, describeErr: test.describe}
			err := UpdateConnection(context.Background(), f, &f.stack, 123, 456)
			if typed := wantReason(t, err, test.reason); !strings.Contains(typed.Message, test.message) {
				t.Fatalf("message %q lacks %q", typed.Message, test.message)
			}
			if test.script != nil {
				statuses := logctxtest.Records(t, logs.Bytes(), "stack_status")
				if len(statuses) != len(test.script) || statuses[len(statuses)-1]["status"] != string(test.script[len(test.script)-1]) || statuses[0]["stack_id"] != "stack-id" || statuses[0]["level"] != "DEBUG" {
					t.Fatalf("stack transitions: %v", statuses)
				}
			}
		})
	}
}

func TestUpdateConnectionWithholdsUnrecognizedStackStatus(t *testing.T) {
	useFastStackPoll(t)
	logs := logctxtest.Capture(t, "githubonboarding")
	f := &fakeCloudFormation{stack: connectionStack("0", "0"), script: []types.StackStatus{"UPDATE_FAILED: raw service text"}}
	err := UpdateConnection(context.Background(), f, &f.stack, 123, 456)
	if typed := wantReason(t, err, "connection_update_failed_state"); typed.Message != "GitHub connection stack update ended in UNRECOGNIZED" {
		t.Fatalf("message %q", typed.Message)
	}
	if strings.Contains(logs.String(), "raw service text") {
		t.Fatalf("unrecognized status logged: %s", logs.String())
	}
}

func TestVerifyConnectionRejectsMismatchedIDs(t *testing.T) {
	f := &fakeCloudFormation{stack: connectionStack("123", "999")}
	wantReason(t, verifyConnection(context.Background(), f, 123, 456), "connection_mismatch")
	if err := verifyConnection(context.Background(), f, 123, 999); err != nil {
		t.Fatal(err)
	}
}

func TestConnectCredentialReadFailuresAreRetryableNotRecovery(t *testing.T) {
	for _, test := range []struct {
		name, appID, reason, code string
	}{
		{name: "connected install", appID: "123", reason: "credentials_unreadable", code: "ThrottlingException"},
		{name: "fresh install", appID: "0", reason: "credentials_uncheckable", code: "AccessDeniedException"},
	} {
		t.Run(test.name, func(t *testing.T) {
			installationID := "0"
			if test.appID != "0" {
				installationID = "456"
			}
			params := &memoryParameters{values: map[string]string{}, failGet: map[string]string{PrivateKeyParameter: test.code}}
			err := Connect(context.Background(), ConnectOptions{LifecycleURL: "https://lifecycle.example", Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "admin-user", AdminID: 77, BundleID: strings.Repeat("a", 64)}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: connectionStack(test.appID, installationID)}})
			typed := wantReason(t, err, test.reason)
			if !strings.Contains(typed.Message, test.code) || !strings.Contains(typed.Message, "resume the saved browser setup") || strings.Contains(typed.Message, "recovery") || strings.Contains(typed.Message, "inconsistent") {
				t.Fatalf("read failure misreported: %q", typed.Message)
			}
			if len(params.puts) != 0 {
				t.Fatalf("wrote after a failed read: %v", params.puts)
			}
		})
	}
}

func TestGitHubVerificationFailureNamesOperationAndRequestID(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GitHub-Request-Id", "C0DE:42")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"secret-bearing body"}`))
	}))
	defer server.Close()
	a := appAPI{HTTP: server.Client(), BaseURL: server.URL, AppID: 123, Key: keyPEM}
	err = a.verifyApp(context.Background(), Request{}, Result{})
	typed := wantReason(t, err, "github_rejected")
	if typed.Operation != "read_app" || typed.HTTPStatus != 403 || typed.GitHubRequestID != "C0DE:42" || !strings.Contains(err.Error(), "C0DE:42") || strings.Contains(err.Error(), "secret-bearing") {
		t.Fatalf("GitHub failure detail: %#v", typed)
	}
}

// connectEnv is an installed, unconnected stack with one stored onboarding
// attempt and a GitHub API that lists the installation once installed is set.
// app, installs and repositories replace GitHub's answers when set.
type connectEnv struct {
	now          time.Time
	state        string
	req          Request
	result       Result
	params       *memoryParameters
	cfn          *fakeCloudFormation
	server       *httptest.Server
	installed    bool
	app          *Result
	installs     []installation
	repositories *int
}

func newConnectEnv(t *testing.T, state string, expiresIn time.Duration) *connectEnv {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	e := &connectEnv{now: time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC), state: state}
	e.req = Request{State: state, Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "admin-user", AdminID: 77, AppName: "MAR conn-castle " + state[:6], LifecycleURL: "https://lifecycle.example", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: e.now.Add(expiresIn)}
	e.result = Result{ID: 123, Slug: "mar-test", ClientID: "client-id", ClientSecret: "client-secret", WebhookSecret: "webhook-secret", PEM: keyPEM, Owner: Owner{Login: "conn-castle", ID: 1, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	reqRaw, _ := json.Marshal(e.req)
	e.params = &memoryParameters{values: map[string]string{path(state, "request"): string(reqRaw), managementconfig.OutputsParameter: `{"url":"https://management.example","webhook_url":"https://webhook.example/"}`}}
	e.cfn = &fakeCloudFormation{stack: connectionStack("0", "0")}
	e.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/admin-user", "/users/other-admin":
			json.NewEncoder(w).Encode(managementconfig.User{ID: 77, Login: strings.TrimPrefix(r.URL.Path, "/users/"), Type: "User"})
		case "/app":
			if e.app != nil {
				json.NewEncoder(w).Encode(e.app)
				return
			}
			json.NewEncoder(w).Encode(e.result)
		case "/app/hook/config":
			json.NewEncoder(w).Encode(map[string]string{"url": e.req.WebhookURL, "insecure_ssl": "0"})
		case "/app/installations":
			if e.installs != nil {
				json.NewEncoder(w).Encode(e.installs)
				return
			}
			installs := []installation{}
			if e.installed {
				p := permissions()
				p["metadata"] = "read"
				installs = append(installs, installation{ID: 456, Account: Owner{Login: e.req.Owner, ID: 1, Type: e.req.OwnerType}, Permissions: p, RepositorySelection: "selected"})
			}
			json.NewEncoder(w).Encode(installs)
		case "/app/installations/456/access_tokens":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"token": "installation-token"})
		case "/installation/repositories":
			total := 1
			if e.repositories != nil {
				total = *e.repositories
			}
			json.NewEncoder(w).Encode(map[string]int{"total_count": total})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.server.Close)
	return e
}

func (e *connectEnv) storeResult(t *testing.T) {
	t.Helper()
	raw, _ := json.Marshal(e.result)
	e.params.values[path(e.state, "result")] = string(raw)
	e.params.values[path(e.state, "complete")] = e.result.Slug
}

func (e *connectEnv) connect(ctx context.Context, now time.Time, admin string) error {
	return Connect(ctx, ConnectOptions{LifecycleURL: e.req.LifecycleURL, Owner: e.req.Owner, OwnerID: e.req.OwnerID, OwnerType: e.req.OwnerType, Admin: admin, AdminID: e.req.AdminID, BundleID: strings.Repeat("a", 64), Now: func() time.Time { return now }}, ConnectClients{SSM: e.params, CFN: e.cfn, HTTP: e.server.Client(), GitHubAPI: e.server.URL})
}

func (e *connectEnv) requestPuts() []string {
	var puts []string
	for _, name := range e.params.puts {
		if strings.HasSuffix(name, "/request") {
			puts = append(puts, name)
		}
	}
	return puts
}

func (e *connectEnv) wantConnectedAndCleaned(t *testing.T) {
	t.Helper()
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, managementconfig.ConfigParameter} {
		if e.params.values[name] == "" {
			t.Fatalf("missing canonical %s", name)
		}
	}
	for name := range e.params.values {
		if strings.HasPrefix(name, Prefix) {
			t.Fatalf("attempt parameter %s retained", name)
		}
	}
	if e.cfn.update == nil {
		t.Fatal("connection parameters were not updated")
	}
}

func TestConnectPausesBeforeAppCreation(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("d", 43), time.Hour)
	err := e.connect(context.Background(), e.now, "admin-user")
	if err != AwaitingAppApproval || e.params.values[path(e.state, "request")] == "" || e.cfn.update != nil {
		t.Fatalf("expected a saved App request without connecting the stack: %v", err)
	}
}

func TestConnectCanRetryAnIncompleteResultRead(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("d", 43), time.Hour)
	e.storeResult(t)
	e.params.incompleteRead = path(e.state, "result")
	wantReason(t, e.connect(context.Background(), e.now, "admin-user"), "result_unreadable")
	if e.params.values[path(e.state, "failed")] != "" {
		t.Fatal("an incomplete read permanently failed the saved App")
	}
	e.params.incompleteRead = ""
	if err := e.connect(context.Background(), e.now, "admin-user"); err != AwaitingRepositoryApproval {
		t.Fatalf("saved App did not resume after its result was readable: %v", err)
	}
}

func TestConnectResumesExpiredAttemptAfterCredentialsSecured(t *testing.T) {
	useFastStackPoll(t)
	e := newConnectEnv(t, strings.Repeat("d", 43), time.Hour)
	e.storeResult(t)
	// The first run secures the credentials and leaves repository approval
	// to the owner. A later run can still resume after the request expires.
	err := e.connect(context.Background(), e.now, "admin-user")
	if err != AwaitingRepositoryApproval {
		t.Fatalf("expected a repository approval checkpoint: %v", err)
	}
	if e.params.values[PrivateKeyParameter] == "" || e.params.values[path(e.state, "ready")] != "mar-test" {
		t.Fatal("first run did not secure credentials")
	}
	e.installed = true
	logs := logctxtest.Capture(t, "githubonboarding")
	err = e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	if err != nil {
		t.Fatalf("expired attempt with secured credentials was not resumed: %v", err)
	}
	if puts := e.requestPuts(); len(puts) != 0 {
		t.Fatalf("created another onboarding request: %v", puts)
	}
	e.wantConnectedAndCleaned(t)
	records := logctxtest.Records(t, logs.Bytes(), "github_onboarding_attempt")
	if len(records) != 1 || records[0]["action"] != "resumed" || records[0]["expired"] != true || records[0]["state_digest"] != stateDigest(e.state) || strings.Contains(logs.String(), e.state) {
		t.Fatalf("attempt record: %v", records)
	}
}

func TestConnectResumesExpiredAttemptWithUnconsumedResult(t *testing.T) {
	useFastStackPoll(t)
	e := newConnectEnv(t, strings.Repeat("e", 43), time.Hour)
	raw, _ := json.Marshal(e.result)
	e.params.values[path(e.state, "result")] = string(raw)
	e.installed = true
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	if err != nil {
		t.Fatalf("stored but unconsumed result was not resumed: %v", err)
	}
	if puts := e.requestPuts(); len(puts) != 0 {
		t.Fatalf("created another onboarding request: %v", puts)
	}
	e.wantConnectedAndCleaned(t)
}

func TestConnectRefusesNewRequestWhileAnotherAttemptHoldsCredentials(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("f", 43), time.Hour)
	e.storeResult(t)
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "other-admin")
	typed := wantReason(t, err, "attempt_settings_mismatch")
	if !strings.Contains(typed.Message, "GitHub App mar-test") || !strings.Contains(typed.Message, "administrator admin-user") || strings.Contains(typed.Message, e.state) {
		t.Fatalf("refusal does not name the attempt safely: %q", typed.Message)
	}
	if len(e.params.puts) != 0 {
		t.Fatalf("wrote while another attempt holds credentials: %v", e.params.puts)
	}
}

func TestConnectRefusesNewRequestWhileAnUnreadableAttemptHoldsCredentials(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("g", 43), time.Hour)
	e.storeResult(t)
	e.params.values[path(e.state, "request")] = "{"
	err := e.connect(context.Background(), e.now, "admin-user")
	typed := wantReason(t, err, "attempt_unreadable")
	if !strings.Contains(typed.Message, "GitHub App mar-test") || len(e.params.puts) != 0 {
		t.Fatalf("unreadable attempt: %q puts=%v", typed.Message, e.params.puts)
	}
}

func TestConnectReplacesAndRemovesExpiredAttemptWithoutCredentials(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("h", 43), time.Hour)
	e.params.values[path(e.state, "complete")] = "mar-test"
	logs := logctxtest.Capture(t, "githubonboarding")
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	if err != AwaitingAppApproval {
		t.Fatalf("expected an App approval checkpoint: %v", err)
	}
	puts := e.requestPuts()
	if len(puts) != 1 || puts[0] == path(e.state, "request") {
		t.Fatalf("expired attempt without credentials should be replaced: puts=%v", puts)
	}
	for _, name := range []string{"request", "complete"} {
		if _, ok := e.params.values[path(e.state, name)]; ok {
			t.Fatalf("expired attempt %s retained", name)
		}
	}
	var removed []map[string]any
	for _, r := range logctxtest.Records(t, logs.Bytes(), "github_onboarding_attempt") {
		if r["action"] == "expired_removed" {
			removed = append(removed, r)
		}
	}
	if len(removed) != 1 || removed[0]["level"] != "INFO" || removed[0]["state_digest"] != stateDigest(e.state) || strings.Contains(logs.String(), e.state) {
		t.Fatalf("expired removal record: %v", removed)
	}
}

func TestConnectExpiredAttemptRemovalFailureDoesNotBlockNewRequest(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("p", 43), time.Hour)
	e.params.failDelete = map[string]string{path(e.state, "request"): "ThrottlingException"}
	logs := logctxtest.Capture(t, "githubonboarding")
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	if err != AwaitingAppApproval {
		t.Fatalf("expected an App approval checkpoint: %v", err)
	}
	if puts := e.requestPuts(); len(puts) != 1 {
		t.Fatalf("new request not created after a failed removal: %v", puts)
	}
	records := logctxtest.Records(t, logs.Bytes(), "github_onboarding_cleanup_failed")
	if len(records) != 1 || records[0]["level"] != "WARN" || records[0]["reason"] != "attempt_cleanup_failed" || records[0]["error_code"] != "ThrottlingException" || records[0]["state_digest"] != stateDigest(e.state) || strings.Contains(logs.String(), "raw service text") {
		t.Fatalf("removal failure record: %v", records)
	}
}

// Only an attempt whose expiry has passed is removed: a request that is
// unusable because its expiry lies beyond the accepted window has not expired.
func TestConnectKeepsUnexpiredUnusableAttempt(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("u", 43), 30*time.Hour)
	logs := logctxtest.Capture(t, "githubonboarding")
	err := e.connect(context.Background(), e.now, "admin-user")
	if err != AwaitingAppApproval {
		t.Fatalf("expected an App approval checkpoint: %v", err)
	}
	if _, ok := e.params.values[path(e.state, "request")]; !ok {
		t.Fatal("unexpired attempt was removed")
	}
	for _, r := range logctxtest.Records(t, logs.Bytes(), "github_onboarding_attempt") {
		if r["action"] == "expired_removed" {
			t.Fatalf("unexpired attempt logged as removed: %v", r)
		}
	}
}

// A handler callback that passed its expiry check can store GitHub's result
// after the installer listed the attempt as expired without one. Removal
// deletes only what the listing found, so the one-time credentials survive and
// the next run names that attempt instead of creating a second App.
func TestConnectExpiredRemovalKeepsResultStoredAfterListing(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("x", 43), time.Hour)
	e.params.values[path(e.state, "complete")] = "mar-test"
	raw, _ := json.Marshal(e.result)
	e.params.afterList = func() {
		e.params.afterList = nil
		e.params.values[path(e.state, "result")] = string(raw)
	}
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	if err != AwaitingAppApproval {
		t.Fatalf("expected an App approval checkpoint: %v", err)
	}
	if e.params.values[path(e.state, "result")] != string(raw) {
		t.Fatal("result stored after the listing was deleted")
	}
	for _, name := range e.params.deletes {
		if !strings.HasSuffix(name, "/request") && !strings.HasSuffix(name, "/complete") {
			t.Fatalf("expired removal deleted %s, which the listing did not find", name)
		}
	}
	err = e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	typed := wantReason(t, err, "attempt_unreadable")
	if !strings.Contains(typed.Message, "attempt "+e.state[:6]) || !strings.Contains(typed.Message, "GitHub App mar-test") {
		t.Fatalf("refusal does not name the attempt holding credentials: %q", typed.Message)
	}
}

// An attempt that expired within the grace may still receive a callback that
// passed its expiry check, and an attempt with a failed marker names its own
// recovery; neither is removed.
func TestConnectKeepsExpiredAttemptsThatMayStillMatter(t *testing.T) {
	for _, test := range []struct {
		name    string
		elapsed time.Duration
		failed  bool
	}{
		{name: "within grace", elapsed: time.Hour + expiredAttemptGrace/2},
		{name: "failed marker only", elapsed: 25 * time.Hour, failed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newConnectEnv(t, strings.Repeat("y", 43), time.Hour)
			if test.failed {
				e.params.values[path(e.state, "failed")] = "result-invalid"
			}
			logs := logctxtest.Capture(t, "githubonboarding")
			err := e.connect(context.Background(), e.now.Add(test.elapsed), "admin-user")
			if err != AwaitingAppApproval {
				t.Fatalf("expected an App approval checkpoint: %v", err)
			}
			if !test.failed && len(e.requestPuts()) != 0 {
				t.Fatal("offered a second App while the original callback could still save")
			}
			for _, name := range e.params.deletes {
				if strings.HasPrefix(name, Prefix+e.state) {
					t.Fatalf("removed %s", name)
				}
			}
			if _, ok := e.params.values[path(e.state, "request")]; !ok {
				t.Fatal("expired attempt request removed")
			}
			for _, r := range logctxtest.Records(t, logs.Bytes(), "github_onboarding_attempt") {
				if r["action"] == "expired_removed" {
					t.Fatalf("attempt logged as removed: %v", r)
				}
			}
		})
	}
}

func TestConnectResumesAnExpiredCallbackThatSavesDuringGrace(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("d", 43), time.Hour)
	e.params.afterList = func() { e.storeResult(t) }
	if err := e.connect(context.Background(), e.now.Add(time.Hour+time.Minute), "admin-user"); err != AwaitingRepositoryApproval {
		t.Fatalf("GitHub credentials saved by an in-flight callback did not resume: %v", err)
	}
	if len(e.requestPuts()) != 0 || e.params.values[path(e.state, "ready")] != "mar-test" {
		t.Fatal("the installer did not preserve the original App")
	}
}

func TestValidRequestResumesWithAnOlderUnclaimedRequestStillInGrace(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("d", 43), time.Hour)
	newer := e.req
	newer.State = strings.Repeat("n", 43)
	newer.ExpiresAt = e.now.Add(2 * time.Hour)
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	e.params.values[path(newer.State, "request")] = string(raw)
	got, err := resumeAttempt(context.Background(), e.params, newer.Owner, newer.OwnerType, newer.Admin, e.now.Add(time.Hour+time.Minute))
	if err != nil || got.State != newer.State {
		t.Fatalf("the valid request was blocked by an expired unclaimed request: %v", err)
	}
}

// SSM returns an attempt's parameters across several listing pages; every
// page is read before the attempt is judged, so an expired attempt whose
// result is on a later page is resumed, never removed as result-less.
func TestConnectReadsEveryAttemptListingPage(t *testing.T) {
	useFastStackPoll(t)
	e := newConnectEnv(t, strings.Repeat("z", 43), time.Hour)
	e.storeResult(t)
	e.params.pageSize = 1
	e.installed = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := e.connect(ctx, e.now.Add(25*time.Hour), "admin-user")
	if err != nil {
		t.Fatalf("attempt split across pages was not resumed: %v", err)
	}
	if puts := e.requestPuts(); len(puts) != 0 {
		t.Fatalf("created another onboarding request: %v", puts)
	}
	e.wantConnectedAndCleaned(t)
}

// A connect failure after the attempt is known names it by state digest, so
// the failure joins the attempt's other records.
func TestConnectFailureAfterAttemptCarriesStateDigest(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("q", 43), time.Hour)
	e.result.Owner.ID = e.req.OwnerID + 1
	e.storeResult(t)
	err := e.connect(context.Background(), e.now, "admin-user")
	if typed := wantReason(t, err, "app_settings_mismatch"); typed.StateDigest != stateDigest(e.state) {
		t.Fatalf("state digest %q", typed.StateDigest)
	}
	err = e.connect(context.Background(), e.now, "admin-user")
	if typed := wantReason(t, err, "attempt_failed"); typed.StateDigest != stateDigest(e.state) {
		t.Fatalf("refusal state digest %q", typed.StateDigest)
	}
}

func TestConnectRecordsUnwritableFailedMarker(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("j", 43), time.Hour)
	e.result.Owner.ID = e.req.OwnerID + 1
	e.storeResult(t)
	e.params.failPut = map[string]string{path(e.state, "failed"): "ThrottlingException"}
	logs := logctxtest.Capture(t, "githubonboarding")
	err := e.connect(context.Background(), e.now, "admin-user")
	wantReason(t, err, "app_settings_mismatch")
	if e.params.values[PrivateKeyParameter] != "" {
		t.Fatal("stored credentials for a mismatched App")
	}
	if strings.Contains(logs.String(), e.state) || strings.Contains(logs.String(), "raw service text") {
		t.Fatalf("log exposed state or SDK text: %s", logs.String())
	}
	records := logctxtest.Records(t, logs.Bytes(), "github_onboarding_marker_failed")
	if len(records) != 1 || records[0]["level"] != "WARN" || records[0]["reason"] != "parameter_store_failed" || records[0]["error_code"] != "ThrottlingException" || records[0]["state_digest"] != stateDigest(e.state) {
		t.Fatalf("failed-marker record: %v", records)
	}
}

func TestConnectDoesNotWaitOnExpiredAttemptWithoutResult(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("k", 43), time.Hour)
	e.params.values[path(e.state, "ready")] = "mar-test"
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	wantReason(t, err, "attempt_result_missing")
	if len(e.params.puts) != 0 {
		t.Fatalf("expired attempt wrote: %v", e.params.puts)
	}
}

func TestConnectExpiredConversionWithoutResultRequiresInspectionBeforeAbandoning(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("v", 43), time.Hour)
	e.params.values[path(e.state, "conversion")] = strings.Repeat("a", 64)
	err := e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	message := wantReason(t, err, "attempt_result_missing").Message
	for _, instruction := range []string{"inspect the existing GitHub App", "before abandoning", "conversion", "request last"} {
		if !strings.Contains(message, instruction) {
			t.Fatalf("missing safe recovery instruction %q: %s", instruction, message)
		}
	}
	if len(e.params.puts) != 0 || len(e.params.deletes) != 0 {
		t.Fatal("uncertain conversion was automatically replaced or removed")
	}
}

// wantFailedAttemptRecovery asserts a message names the failed attempt and the
// exact parameters to remove without printing the state, which authorizes the
// setup link.
func wantFailedAttemptRecovery(t *testing.T, message, state, slug string) {
	t.Helper()
	for _, want := range []string{Prefix + state[:6] + "…", "result, complete, ready, failed, conversion, then request last", "resume the saved browser setup"} {
		if !strings.Contains(message, want) {
			t.Fatalf("recovery %q lacks %q", message, want)
		}
	}
	if slug != "" && !strings.Contains(message, "GitHub App "+slug) {
		t.Fatalf("recovery %q does not name App %s", message, slug)
	}
	if strings.Contains(message, state) {
		t.Fatalf("recovery printed the onboarding state: %q", message)
	}
}

func TestConnectRerunAfterAppSettingsMismatchRefusesWithRecovery(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("m", 43), time.Hour)
	e.result.Owner.ID = e.req.OwnerID + 1
	e.storeResult(t)
	err := e.connect(context.Background(), e.now, "admin-user")
	typed := wantReason(t, err, "app_settings_mismatch")
	wantFailedAttemptRecovery(t, typed.Message, e.state, "mar-test")
	if e.params.values[path(e.state, "failed")] != "app-settings-mismatch" {
		t.Fatal("failed marker was not recorded")
	}
	putsAfterFailure := len(e.params.puts)
	logs := logctxtest.Capture(t, "githubonboarding")
	for _, rerun := range []struct {
		name  string
		now   time.Time
		admin string
	}{
		{"unexpired", e.now, "admin-user"},
		{"expired", e.now.Add(25 * time.Hour), "admin-user"},
		{"other administrator", e.now.Add(25 * time.Hour), "other-admin"},
	} {
		err := e.connect(context.Background(), rerun.now, rerun.admin)
		typed := wantReason(t, err, "attempt_failed")
		wantFailedAttemptRecovery(t, typed.Message, e.state, "mar-test")
		if !strings.Contains(typed.Message, "attempt "+e.state[:6]) || !strings.Contains(typed.Message, "owner conn-castle, administrator admin-user") {
			t.Fatalf("%s: refusal does not name the attempt: %q", rerun.name, typed.Message)
		}
		if len(e.params.puts) != putsAfterFailure {
			t.Fatalf("%s: failed attempt was resumed or replaced: puts=%v", rerun.name, e.params.puts)
		}
	}
	if e.params.values[PrivateKeyParameter] != "" || e.cfn.update != nil {
		t.Fatal("failed attempt stored credentials or changed the connection")
	}
	if strings.Contains(logs.String(), e.state) {
		t.Fatalf("logs exposed the onboarding state: %s", logs.String())
	}
}

func TestConnectMarksUndecodableResultFailedAndRefusesRerun(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("n", 43), time.Hour)
	e.params.values[path(e.state, "result")] = "{"
	err := e.connect(context.Background(), e.now, "admin-user")
	typed := wantReason(t, err, "result_invalid")
	wantFailedAttemptRecovery(t, typed.Message, e.state, "")
	if e.params.values[path(e.state, "failed")] != "result-invalid" {
		t.Fatal("failed marker was not recorded")
	}
	err = e.connect(context.Background(), e.now.Add(25*time.Hour), "admin-user")
	typed = wantReason(t, err, "attempt_failed")
	wantFailedAttemptRecovery(t, typed.Message, e.state, "")
}

func TestConnectPrintedRecoveryRemovesConversionAndAllowsNewAttempt(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("r", 43), time.Hour)
	e.params.values[path(e.state, "result")] = "{"
	e.params.values[path(e.state, "conversion")] = strings.Repeat("a", 64)
	err := e.connect(context.Background(), e.now, "admin-user")
	recovery := wantReason(t, err, "result_invalid").Message
	_, order, ok := strings.Cut(recovery, "in this order: ")
	if !ok {
		t.Fatalf("missing recovery instructions: %s", recovery)
	}
	order, _, ok = strings.Cut(order, ", delete ")
	if !ok {
		t.Fatalf("missing end of deletion instructions: %s", recovery)
	}
	// Follow exactly the names the operator was instructed to remove.
	for _, step := range strings.Split(order, ", ") {
		name := strings.TrimSuffix(strings.TrimPrefix(step, "then "), " last")
		_, err := e.params.DeleteParameter(context.Background(), &ssm.DeleteParameterInput{Name: aws.String(path(e.state, name))})
		if err != nil && !managementconfig.ParameterNotFound(err) {
			t.Fatal(err)
		}
	}
	// Stop at a fresh request write, rather than waiting for another GitHub App.
	e.params.failPutSuffix = map[string]string{"/request": "AccessDeniedException"}
	err = e.connect(context.Background(), e.now, "admin-user")
	wantReason(t, err, "request_store_failed")
}

// canonicalValues stores every canonical credential of a connected App.
func canonicalValues(values map[string]string, privateKey string) map[string]string {
	values[PrivateKeyParameter] = privateKey
	values[WebhookSecretParameter] = "stored-secret"
	values[managementconfig.ConfigParameter] = `{"client_id":"id"}`
	return values
}

func TestConnectConnectionStateRefusalsNameTheExactRecovery(t *testing.T) {
	for _, test := range []struct {
		name, appID, installationID, reason string
		values                              map[string]string
		want                                []string
	}{
		{name: "one stack identifier", appID: "123", installationID: "0", reason: "connection_partial", values: map[string]string{},
			want: []string{"sets only GitHubAppId", "Preserve the connected App", AppParameterPrefix, managementconfig.ConfigParameter}},
		{name: "connected without webhook secret", appID: "123", installationID: "456", reason: "connection_inconsistent", values: map[string]string{PrivateKeyParameter: "stored-key", managementconfig.ConfigParameter: "{}"},
			want: []string{"missing " + WebhookSecretParameter + ";", "set a new webhook secret in the App's GitHub settings"}},
		{name: "connected without management sign-in", appID: "123", installationID: "456", reason: "connection_inconsistent", values: map[string]string{PrivateKeyParameter: "stored-key", WebhookSecretParameter: "stored-secret"},
			want: []string{"missing " + managementconfig.ConfigParameter + ";", "have the AWS operator repair"}},
		{name: "connected with an unusable private key", appID: "123", installationID: "456", reason: "connection_inconsistent", values: canonicalValues(map[string]string{}, "not a private key"),
			want: []string{PrivateKeyParameter + " is unusable", "generate a private key in the App's GitHub settings and store it as SecureString " + PrivateKeyParameter}},
		{name: "unconnected with only management sign-in", appID: "0", installationID: "0", reason: "credentials_without_attempt", values: map[string]string{managementconfig.ConfigParameter: "{}"},
			want: []string{"management OAuth alone", "Preserve it and inspect browser setup diagnostics"}},
		{name: "unconnected with App credentials", appID: "0", installationID: "0", reason: "credentials_without_attempt", values: map[string]string{PrivateKeyParameter: "stored-key"},
			want: []string{"GitHub credentials (" + PrivateKeyParameter + ")", "Preserve the App, stored credentials and stack"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			params := &memoryParameters{values: test.values}
			err := Connect(context.Background(), ConnectOptions{LifecycleURL: "https://lifecycle.example", Owner: "conn-castle", OwnerID: 1, OwnerType: "Organization", Admin: "admin-user", AdminID: 77, BundleID: strings.Repeat("a", 64)}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: connectionStack(test.appID, test.installationID)}})
			typed := wantReason(t, err, test.reason)
			for _, want := range test.want {
				if !strings.Contains(typed.Message, want) {
					t.Fatalf("message %q lacks %q", typed.Message, want)
				}
			}
			if len(params.puts) != 0 || len(params.deletes) != 0 {
				t.Fatalf("refusal changed parameters: puts=%v deletes=%v", params.puts, params.deletes)
			}
		})
	}
}

func TestConnectAlreadyConnectedRemovesOnlyLeftoverAttempt(t *testing.T) {
	for _, leftover := range []bool{false, true} {
		e := newConnectEnv(t, strings.Repeat("r", 43), time.Hour)
		if !leftover {
			delete(e.params.values, path(e.state, "request"))
		}
		canonicalValues(e.params.values, e.result.PEM)
		e.cfn.stack = connectionStack("123", "456")
		err := e.connect(context.Background(), e.now, "admin-user")
		if err != nil {
			t.Fatalf("leftover=%v: %v", leftover, err)
		}
		if _, ok := e.params.values[path(e.state, "request")]; ok {
			t.Fatalf("leftover attempt retained")
		}
		if (len(e.params.deletes) != 0) != leftover || e.params.values[PrivateKeyParameter] != e.result.PEM || len(e.params.puts) != 0 || e.cfn.update != nil {
			t.Fatalf("leftover=%v: deletes=%v puts=%v", leftover, e.params.deletes, e.params.puts)
		}
	}
}

func TestConnectRefusesMultipleActiveAttempts(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("s", 43), time.Hour)
	second := e.req
	second.State = strings.Repeat("u", 43)
	raw, _ := json.Marshal(second)
	e.params.values[path(second.State, "request")] = string(raw)
	err := e.connect(context.Background(), e.now, "admin-user")
	typed := wantReason(t, err, "attempts_multiple")
	if !strings.Contains(typed.Message, "attempt "+e.state[:6]) || !strings.Contains(typed.Message, "attempt "+second.State[:6]) || strings.Contains(typed.Message, e.state) || len(e.params.puts) != 0 {
		t.Fatalf("refusal %q puts=%v", typed.Message, e.params.puts)
	}
}

func TestConnectRequestStoreFailureIsReported(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("v", 43), time.Hour)
	delete(e.params.values, path(e.state, "request"))
	e.params.failPutSuffix = map[string]string{"/request": "AccessDeniedException"}
	err := e.connect(context.Background(), e.now, "admin-user")
	if typed := wantReason(t, err, "request_store_failed"); !strings.Contains(typed.Message, "AccessDeniedException") {
		t.Fatalf("message %q", typed.Message)
	}
}

func TestInstallationValidationRejectsMissingRepositorySelection(t *testing.T) {
	for _, selection := range []string{"none", ""} {
		i := installation{ID: 2, RepositorySelection: selection, Permissions: permissions()}
		wantReason(t, validateInstallation(i), "installation_scope_invalid")
	}
}

// Each run resumes a stored, unconnected attempt whose App was installed,
// with change applied to the environment first.
func TestConnectVerificationAndStorageFailures(t *testing.T) {
	useFastStackPoll(t)
	zero := 0
	for _, test := range []struct {
		name, reason, message string
		change                func(e *connectEnv)
		cause                 string
		// keyStored: the App's private key was secured before the failure;
		// connected: the stack was updated to the App before the failure.
		keyStored, connected bool
	}{
		{name: "two matching installations", reason: "installation_ambiguous", keyStored: true, change: func(e *connectEnv) {
			p := permissions()
			p["metadata"] = "read"
			one := installation{ID: 456, Account: Owner{Login: e.req.Owner, ID: 1, Type: e.req.OwnerType}, Permissions: p, RepositorySelection: "selected"}
			two := one
			two.ID = 457
			e.installs = []installation{one, two}
		}},
		{name: "no repository chosen", reason: "repository_missing", message: "at least one repository", keyStored: true, change: func(e *connectEnv) { e.repositories = &zero }},
		{name: "App permissions changed", reason: "app_settings_changed", change: func(e *connectEnv) {
			app := e.result
			app.Permissions = map[string]string{"contents": "write", "pull_requests": "write", "checks": "write"}
			e.app = &app
		}},
		{name: "App identity changed", reason: "app_identity_changed", change: func(e *connectEnv) {
			app := e.result
			app.Slug = "another-app"
			e.app = &app
		}},
		{name: "different private key stored", reason: "parameter_conflict", message: PrivateKeyParameter, change: func(e *connectEnv) {
			e.params.values[PrivateKeyParameter] = "a different key"
		}},
		{name: "management sign-in write denied", reason: "management_config_failed", message: "(AccessDeniedException)", cause: "config_write_failed", keyStored: true, change: func(e *connectEnv) {
			e.params.failPut = map[string]string{managementconfig.ConfigParameter: "AccessDeniedException"}
		}},
		{name: "attempt cleanup denied", reason: "attempt_cleanup_failed", message: "GitHub is connected", keyStored: true, connected: true, change: func(e *connectEnv) {
			e.params.failDelete = map[string]string{path(e.state, "result"): "AccessDeniedException"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newConnectEnv(t, strings.Repeat("w", 43), time.Hour)
			e.storeResult(t)
			e.installed = true
			test.change(e)
			err := e.connect(context.Background(), e.now, "admin-user")
			typed := wantReason(t, err, test.reason)
			if !strings.Contains(typed.Message, test.message) || typed.StateDigest != stateDigest(e.state) {
				t.Fatalf("message %q digest %q", typed.Message, typed.StateDigest)
			}
			if keyStored := e.params.values[PrivateKeyParameter] == e.result.PEM; keyStored != test.keyStored {
				t.Fatalf("private key stored = %v, want %v", keyStored, test.keyStored)
			}
			if connected := e.cfn.update != nil; connected != test.connected {
				t.Fatalf("stack updated = %v, want %v", connected, test.connected)
			}
			if test.cause != "" {
				if cause, ok := artifacts.ServiceDetails(err); !ok || cause.Service != "SSM" || cause.Operation != "PutParameter" || cause.Code != "AccessDeniedException" {
					t.Fatalf("management cause metadata lost: %+v %v", cause, ok)
				}
			}
		})
	}
}

func TestConnectUsesAttemptAdministratorIDWithoutResolvingHandleAgain(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("n", 43), time.Hour)
	e.req.AdminID = 77
	raw, _ := json.Marshal(e.req)
	e.params.values[path(e.state, "request")] = string(raw)
	e.storeResult(t)
	e.installed = true
	original := e.server.Config.Handler
	e.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/users/") {
			t.Error("frozen administrator was resolved again")
			http.Error(w, "handle now belongs to someone else", 404)
			return
		}
		original.ServeHTTP(w, r)
	})
	if err := e.connect(context.Background(), e.now, e.req.Admin); err != nil {
		t.Fatal(err)
	}
	config, err := managementconfig.LoadConfig(context.Background(), e.params)
	if err != nil || config.Owner.ID != 77 {
		t.Fatalf("wrong owner: %+v %v", config.Owner, err)
	}
}

func TestConnectRequiresNumericOwnerBeforeCreatingAttempt(t *testing.T) {
	params := &memoryParameters{values: map[string]string{}}
	err := Connect(context.Background(), ConnectOptions{LifecycleURL: "https://lifecycle.example", Owner: "conn-castle", OwnerType: "Organization", Admin: "admin-user", AdminID: 77, BundleID: strings.Repeat("a", 64)}, ConnectClients{SSM: params, CFN: &fakeCloudFormation{stack: connectionStack("0", "0")}})
	wantReason(t, err, "owner_invalid")
	for name := range params.values {
		if strings.HasPrefix(name, Prefix) {
			t.Fatal("attempt created without numeric owner")
		}
	}
}

func TestConnectRequiresApprovedIdentitiesWhenResuming(t *testing.T) {
	for _, missing := range []string{"owner", "admin"} {
		t.Run(missing, func(t *testing.T) {
			e := newConnectEnv(t, strings.Repeat("i", 43), time.Hour)
			e.storeResult(t)
			e.installed = true
			opts := ConnectOptions{LifecycleURL: e.req.LifecycleURL, Owner: e.req.Owner, OwnerID: e.req.OwnerID, OwnerType: e.req.OwnerType, Admin: e.req.Admin, AdminID: e.req.AdminID, BundleID: strings.Repeat("a", 64)}
			if missing == "owner" {
				opts.OwnerID = 0
			} else {
				opts.AdminID = 0
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := Connect(ctx, opts, ConnectClients{SSM: e.params, CFN: e.cfn, HTTP: e.server.Client(), GitHubAPI: e.server.URL})
			wantReason(t, err, missing+"_invalid")
			if len(e.params.puts) != 0 || len(e.params.deletes) != 0 || e.cfn.update != nil {
				t.Fatal("missing approved identity mutated saved onboarding or the installation")
			}
		})
	}
}

func TestConnectInstallationUsesImmutableOwnerID(t *testing.T) {
	for _, matchingID := range []bool{false, true} {
		t.Run(strconv.FormatBool(matchingID), func(t *testing.T) {
			e := newConnectEnv(t, strings.Repeat("q", 43), time.Hour)
			e.storeResult(t)
			account := Owner{Login: e.req.Owner, ID: e.req.OwnerID + 1, Type: e.req.OwnerType}
			if matchingID {
				account.ID, account.Login = e.req.OwnerID, "renamed-owner"
			}
			e.installs = []installation{{ID: 456, Account: account, Permissions: permissions(), RepositorySelection: "selected"}}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			err := e.connect(ctx, e.now, "admin-user")
			if matchingID {
				if err != nil || e.cfn.update == nil {
					t.Fatalf("same-ID recovery rejected: %v", err)
				}
			} else {
				if err != AwaitingRepositoryApproval || e.cfn.update != nil {
					t.Fatalf("matching handle authorized wrong numeric installation: %v", err)
				}
			}
		})
	}
}

func TestConnectRejectsInvalidReleaseParameter(t *testing.T) {
	for _, defect := range []string{"missing", "malformed", "duplicate", "conflicting", "wrong"} {
		t.Run(defect, func(t *testing.T) {
			e := newConnectEnv(t, strings.Repeat("e", 43), time.Hour)

			e.cfn.stack.Outputs = append(e.cfn.stack.Outputs, types.Output{OutputKey: aws.String("InstallPhase"), OutputValue: aws.String("bootstrap")})
			switch defect {
			case "missing":
				e.cfn.stack.Parameters = e.cfn.stack.Parameters[1:]
			case "malformed":
				e.cfn.stack.Parameters[0].ParameterValue = aws.String("release")
			case "duplicate":
				e.cfn.stack.Parameters = append(e.cfn.stack.Parameters, e.cfn.stack.Parameters[0])
			case "conflicting":
				e.cfn.stack.Parameters = append(e.cfn.stack.Parameters, types.Parameter{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("b", 64))})
			case "wrong":
				e.cfn.stack.Parameters[0].ParameterValue = aws.String(strings.Repeat("b", 64))
			}
			err := e.connect(context.Background(), e.now, e.req.Admin)
			wantReason(t, err, "stack_not_owned")
			if len(e.params.puts) != 0 || e.cfn.update != nil {
				t.Fatal("invalid release started GitHub connection mutations")
			}
		})
	}
}

func TestConnectBootstrapAndCompletedRetryUseSameReleaseIdentity(t *testing.T) {
	e := newConnectEnv(t, strings.Repeat("e", 43), time.Hour)
	e.storeResult(t)
	e.installed = true
	e.cfn.stack.Outputs = append(e.cfn.stack.Outputs, types.Output{OutputKey: aws.String("InstallPhase"), OutputValue: aws.String("bootstrap")})
	if err := e.connect(context.Background(), e.now, e.req.Admin); err != nil {
		t.Fatalf("bootstrap connection: %v", err)
	}
	update := e.cfn.update
	e.cfn.stack.Outputs = e.cfn.stack.Outputs[:len(e.cfn.stack.Outputs)-1]
	if err := e.connect(context.Background(), e.now, e.req.Admin); err != nil {
		t.Fatal(err)
	}
	if update == nil || e.cfn.update != update || aws.ToString(e.cfn.stack.Parameters[0].ParameterValue) != strings.Repeat("a", 64) {
		t.Fatal("completed release was not connected using its native identity")
	}
}
