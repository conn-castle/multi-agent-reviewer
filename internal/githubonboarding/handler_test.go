package githubonboarding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
)

type memoryParameters struct{ values map[string]string }

func (m *memoryParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	v, ok := m.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	return &ssm.GetParameterOutput{Parameter: &types.Parameter{Name: in.Name, Value: aws.String(v)}}, nil
}
func (m *memoryParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	name := aws.ToString(in.Name)
	if _, ok := m.values[name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &types.ParameterAlreadyExists{}
	}
	m.values[name] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

type fakeConverter struct {
	result Result
	calls  int
}

func (f *fakeConverter) Convert(context.Context, string) (Result, error) {
	f.calls++
	return f.result, nil
}

func fixture(t *testing.T) (Handler, *memoryParameters, *fakeConverter, string, Request) {
	t.Helper()
	state := strings.Repeat("a", 43)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	req := Request{State: state, Owner: "conn-castle", OwnerType: "Organization", Admin: "nicholasjconn", AppName: "MAR conn-castle abc123", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	raw, _ := json.Marshal(req)
	params := &memoryParameters{values: map[string]string{path(state, "request"): string(raw)}}
	convert := &fakeConverter{result: Result{ID: 123, Slug: "mar-test", ClientID: "Iv1.test", ClientSecret: "secret", WebhookSecret: "hook", PEM: "-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----", Owner: Owner{Login: "conn-castle", ID: 9, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}}
	return Handler{Parameters: params, GitHub: convert, Now: func() time.Time { return now }}, params, convert, state, req
}

func TestSetupRendersExactNoScriptManifest(t *testing.T) {
	h, _, _, state, req := fixture(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<script") || !strings.Contains(body, "https://github.com/organizations/conn-castle/settings/apps/new") {
		t.Fatalf("unexpected setup: %d %s", w.Code, body)
	}
	for _, want := range []string{"github/manifest/callback", "github/install/callback", "auth/callback", "pull_request", "checks", "webhook.example"} {
		if !strings.Contains(body, want) {
			t.Errorf("manifest missing %q", want)
		}
	}
	if !strings.Contains(body, "settings/apps/new?state="+state) {
		t.Fatal("CSRF state missing from GitHub action URL")
	}
	manifest, _ := json.Marshal(req.manifest())
	if strings.Contains(string(manifest), "client_secret") || strings.Contains(string(manifest), "pem") {
		t.Fatal("credential field in manifest")
	}
}

func TestPersonalManifestUsesDocumentedStateAction(t *testing.T) {
	h, p, _, state, req := fixture(t)
	req.Owner, req.OwnerType = "nicholasjconn", "User"
	raw, _ := json.Marshal(req)
	p.values[path(state, "request")] = string(raw)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if !strings.Contains(w.Body.String(), "https://github.com/settings/apps/new?state="+state) {
		t.Fatal("personal action or CSRF state missing")
	}
}

func TestCallbackStoresSecretsOnceAndNeverRendersThem(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	target := "https://management.example/github/manifest/callback?state=" + state + "&code=one-time"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	if w.Code != http.StatusSeeOther || g.calls != 1 {
		t.Fatalf("callback: %d calls=%d", w.Code, g.calls)
	}
	stored := p.values[path(state, "result")]
	for _, want := range []string{"secret", "hook", "PRIVATE KEY"} {
		if !strings.Contains(stored, want) {
			t.Errorf("stored result missing %q", want)
		}
	}
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "PRIVATE KEY") {
		t.Fatal("secret rendered")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	if w.Code != http.StatusSeeOther || g.calls != 1 {
		t.Fatalf("replay reconverted: %d calls=%d", w.Code, g.calls)
	}
}

func TestSetupWaitsForReadyBeforeInstall(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	p.values[path(state, "complete")] = "mar-test"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if strings.Contains(w.Body.String(), "installations/new") || w.Header().Get("Refresh") != "3" {
		t.Fatal("installation exposed before credentials ready")
	}
	p.values[path(state, "ready")] = "mar-test"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if !strings.Contains(w.Body.String(), "https://github.com/apps/mar-test/installations/new") {
		t.Fatal("missing install link after ready")
	}
}

func TestCallbackRejectsMismatchedOrOversizedResult(t *testing.T) {
	for _, scenario := range []string{"key", "size"} {
		t.Run(scenario, func(t *testing.T) {
			h, p, g, state, _ := fixture(t)
			if scenario == "key" {
				g.result.PEM = "not a key"
			} else {
				g.result.PEM = "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("x", 4096) + "\n-----END PRIVATE KEY-----"
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=x", nil))
			if w.Code < 400 || p.values[path(state, "result")] != "" {
				t.Fatalf("unsafe result stored: %d", w.Code)
			}
		})
	}
}

func TestExactResultAllowsOnlyImplicitMetadata(t *testing.T) {
	_, _, g, _, req := fixture(t)
	g.result.Permissions["metadata"] = "read"
	if err := validateResult(req, g.result); err != nil {
		t.Fatalf("implicit metadata rejected: %v", err)
	}
	g.result.Owner.Login = "other"
	if validateResult(req, g.result) == nil {
		t.Fatal("wrong owner accepted")
	}
	g.result.Owner.Login = req.Owner
	g.result.Permissions["administration"] = "write"
	if validateResult(req, g.result) == nil {
		t.Fatal("excess permission accepted")
	}
}
