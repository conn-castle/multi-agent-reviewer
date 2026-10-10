package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
)

type privateLicenseParameters struct {
	values                map[string]string
	loseWrite, failDelete bool
}

func (s *privateLicenseParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if !aws.ToBool(in.WithDecryption) {
		return nil, errors.New("private read requires decryption")
	}
	value, ok := s.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Type: ssmtypes.ParameterTypeSecureString, Value: aws.String(value)}}, nil
}
func (s *privateLicenseParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if in.Type != ssmtypes.ParameterTypeSecureString || aws.ToBool(in.Overwrite) {
		return nil, errors.New("credentials require create-only SecureString")
	}
	name := aws.ToString(in.Name)
	if _, ok := s.values[name]; ok {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	s.values[name] = aws.ToString(in.Value)
	if s.loseWrite {
		s.loseWrite = false
		return nil, errors.New("write response was lost after saving")
	}
	return &ssm.PutParameterOutput{}, nil
}
func (s *privateLicenseParameters) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	if s.failDelete {
		return nil, errors.New("cleanup temporarily unavailable")
	}
	delete(s.values, aws.ToString(in.Name))
	return &ssm.DeleteParameterOutput{}, nil
}

type licenseTestTransport func(*http.Request) (*http.Response, error)

func (f licenseTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type licenseFixture struct {
	*fixture
	parameters             *privateLicenseParameters
	approved, outage, deny bool
	starts, claims, reads  int
	installation           string
}

const qaAttempt = "0c1283e7-a4d2-4757-87fa-8936d7a48189"
const qaAccount = "f7240b7e-86f9-4c0e-b0f7-6dfe3edb8c87"
const qaKey = "synthetic-key-for-private-license-tests"
const qaClaim = "synthetic-claim-for-private-license-tests"

func newLicenseFixture(t *testing.T) *licenseFixture {
	t.Helper()
	f := &licenseFixture{fixture: newFixture(t), parameters: &privateLicenseParameters{values: map[string]string{}}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		switch r.URL.Path {
		case "/api/installation-links":
			f.starts++
			var input map[string]string
			if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) < 1 || len(input) > 2 || input["installation_id"] == "" {
				t.Error("unsupported installation metadata")
			}
			f.installation = input["installation_id"]
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(licensing.Attempt{ID: qaAttempt, URL: licensing.Origin + "/connect?code=" + strings.Repeat("a", 32), Secret: qaClaim, Expires: time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339), Poll: 2})
		case "/api/installation-links/" + qaAttempt + "/claim":
			f.claims++
			if r.Header.Get("Authorization") != "Bearer "+qaClaim {
				t.Error("claim did not use private secret")
			}
			if f.approved {
				json.NewEncoder(w).Encode(licensing.Claim{Status: "approved", Key: qaKey})
			} else {
				w.WriteHeader(202)
				json.NewEncoder(w).Encode(licensing.Claim{Status: "pending"})
			}
		case "/api/license":
			f.reads++
			if r.Header.Get("Authorization") != "Bearer "+qaKey || f.parameters.values[licensePrefix+"key/"+qaAttempt] != qaKey {
				t.Error("license was fetched before credential was privately persisted")
			}
			if f.outage {
				w.WriteHeader(503)
				json.NewEncoder(w).Encode(map[string]string{"error": "licensing_unavailable", "message": "Retry shortly", "request_id": "qa-error"})
				return
			}
			if f.deny {
				w.WriteHeader(403)
				json.NewEncoder(w).Encode(map[string]string{"error": "installation_disconnected", "message": "Reconnect"})
				return
			}
			json.NewEncoder(w).Encode(licensing.License{AccountID: qaAccount, Use: "commercial", Status: "trial_not_started"})
		default:
			t.Errorf("unexpected license boundary %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	previous := http.DefaultTransport
	http.DefaultTransport = licenseTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme+"://"+r.URL.Host != licensing.Origin {
			return previous.RoundTrip(r)
		}
		clone := r.Clone(r.Context())
		u := *r.URL
		u.Scheme = target.Scheme
		u.Host = target.Host
		clone.URL = &u
		return server.Client().Transport.RoundTrip(clone)
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	f.h.Licensing = &LicenseConnection{Store: f.store, Parameters: f.parameters, Client: licensing.NewClient()}
	return f
}
func noLicenseSecrets(t *testing.T, f *licenseFixture, w *httptest.ResponseRecorder) {
	t.Helper()
	raw, _ := json.Marshal(f.store.records)
	for _, value := range []string{qaKey, qaClaim} {
		if strings.Contains(w.Body.String(), value) || strings.Contains(string(raw), value) {
			t.Fatal("private credential escaped into HTML or metadata")
		}
	}
}
func TestLicenseConnectionSaveBeforeFetchAndLostResponseRecovery(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	first := f.request("GET", "/license", nil, cookie)
	token := csrf(t, first)
	f.parameters.loseWrite = true
	form := url.Values{"csrf": {token}, "action": {"connect"}, "label": {"Development"}}
	pending := f.request("POST", "/license", form, cookie)
	if pending.Code != 200 || !strings.Contains(pending.Body.String(), "Waiting for your approval") {
		t.Fatal("connection did not wait for explicit approval")
	}
	f.request("POST", "/license", form, cookie)
	if f.starts != 1 {
		t.Fatal("repeated connect created another live attempt")
	}
	f.approved = true
	f.outage = true
	claims := f.claims
	lost := f.request("GET", "/license", nil, cookie)
	if lost.Code != 503 || strings.Contains(lost.Body.String(), "<h2>Connected</h2>") {
		t.Fatal("lost license response was reported as connected")
	}
	if f.claims != claims+1 {
		t.Fatal("approved key was not claimed once")
	}
	noLicenseSecrets(t, f, lost)
	f.outage = false
	recovered := f.request("GET", "/license", nil, cookie)
	if recovered.Code != 200 || !strings.Contains(recovered.Body.String(), "<h2>Connected</h2>") || f.claims != claims+1 {
		t.Fatal("saved credential did not recover without reclaiming")
	}
	if f.parameters.values[licensePrefix+"claim/"+qaAttempt] != "" || f.parameters.values[licensePrefix+"installation"] != f.installation {
		t.Fatal("claim cleanup or stable installation identity failed")
	}
	noLicenseSecrets(t, f, recovered)
	f.outage = true
	unavailable := f.request("GET", "/license", nil, cookie)
	if unavailable.Code != 503 || strings.Contains(unavailable.Body.String(), "<h2>Disconnected</h2>") {
		t.Fatal("service outage became an explicit denial")
	}
	f.outage = false
	f.deny = true
	disconnected := f.request("GET", "/license", nil, cookie)
	if disconnected.Code != 200 || !strings.Contains(disconnected.Body.String(), "<h2>Disconnected</h2>") {
		t.Fatal("explicit central disconnect was not actionable")
	}
}
func TestLicenseConfirmedStateSurvivesCleanupFailure(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, cookie))
	f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, cookie)
	f.approved = true
	f.parameters.failDelete = true
	confirmed := f.request("GET", "/license", nil, cookie)
	if confirmed.Code != 503 || !strings.Contains(confirmed.Body.String(), "<h2>Connected</h2>") || !strings.Contains(confirmed.Body.String(), "cleanup needs another refresh") {
		t.Fatal("confirmed connection facts disappeared after cleanup failure")
	}
	f.parameters.failDelete = false
	if recovered := f.request("GET", "/license", nil, cookie); recovered.Code != 200 {
		t.Fatal("credential cleanup did not recover")
	}
}
func TestLicenseOwnerAndFormProtectionPrecedesExternalCalls(t *testing.T) {
	f := newLicenseFixture(t)
	if w := f.request("GET", "/license", nil); w.Code != 401 {
		t.Fatal("unauthenticated connection access accepted")
	}
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, owner))
	for _, form := range []url.Values{
		{"action": {"connect"}},
		{"csrf": {token}, "action": {"connect"}, "label": {strings.Repeat("a", 81)}},
		{"csrf": {token}, "action": {"connect"}, "repository": {"must not be sent"}},
		{"csrf": {token}, "action": {"connect", "connect"}},
	} {
		if w := f.request("POST", "/license", form, owner); w.Code != 400 && w.Code != 403 {
			t.Fatal("invalid connection form was accepted")
		}
	}
	if f.starts != 0 || f.claims != 0 || f.reads != 0 {
		t.Fatal("rejected request reached licensing service")
	}
	// A granted dashboard administrator is not the installation owner.
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	f.store.Create(context.Background(), grantsKey(f.config), userKey(20), Record{User: f.user, Grant: secret()})
	admin := f.login(t)
	if w := f.request("GET", "/license", nil, admin); w.Code != 403 {
		t.Fatal("administrator could inspect owner licensing connection")
	}
}
