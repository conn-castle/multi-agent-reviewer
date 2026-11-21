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
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type privateLicenseParameters struct {
	values                map[string]string
	loseWrite, failDelete bool
}

func (s *privateLicenseParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) == OutputsParameter {
		return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(`{"url":"https://workspace123.lambda-url.us-east-1.on.aws/"}`)}}, nil
	}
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

type deadlineLicenseParameters struct {
	licenseParameters
	observe func(context.Context)
}

func (p deadlineLicenseParameters) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	p.observe(ctx)
	return p.licenseParameters.GetParameter(ctx, in, opts...)
}

type licenseTestTransport func(*http.Request) (*http.Response, error)

func (f licenseTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type licenseFixture struct {
	*fixture
	parameters             *privateLicenseParameters
	approved, outage, deny bool
	htmlFailure            bool
	claimRateOnce          bool
	starts, claims, reads  int
	details                []licensing.InstallationDetails
	detailsFailure         bool
	detailsMessage         string
	detailsCode, detailsID string
	detailsScope           bool
	detailsWait            <-chan struct{}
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
		case "/api/installation-downloads/connect":
			var input struct {
				Installation string            `json:"installation_id"`
				Release      string            `json:"release_id"`
				Link         string            `json:"link_id"`
				Identity     map[string]string `json:"aws_identity"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Installation != f.installation || input.Link != qaAttempt || input.Release != strings.Repeat("a", 64) || input.Identity["binding"] == "" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("p", 43) {
				t.Error("automatic connection lost its private binding")
			}
			if f.parameters.values[licensePrefix+"claim/"+qaAttempt] != qaClaim {
				t.Error("approved before persisting private delivery")
			}
			f.approved = true
			json.NewEncoder(w).Encode(map[string]string{"status": "approved"})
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
			if f.claimRateOnce && f.claims == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(429)
				json.NewEncoder(w).Encode(map[string]string{"error": "claim_limit", "message": "Wait"})
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+qaClaim {
				t.Error("claim did not use private secret")
			}
			if f.approved {
				json.NewEncoder(w).Encode(licensing.Claim{Status: "approved", Key: qaKey})
			} else {
				w.WriteHeader(202)
				json.NewEncoder(w).Encode(licensing.Claim{Status: "pending"})
			}
		case "/api/license/installation":
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+qaKey {
				t.Error("metadata used incorrect authorization")
			}
			var details licensing.InstallationDetails
			if json.NewDecoder(r.Body).Decode(&details) != nil {
				t.Error("invalid metadata")
			}
			f.details = append(f.details, details)
			if f.detailsScope {
				w.WriteHeader(403)
				json.NewEncoder(w).Encode(map[string]string{"error": "installation_scope_required", "message": "Reconnect to enable metadata"})
				return
			}
			if f.detailsWait != nil {
				select {
				case <-r.Context().Done():
					return
				case <-f.detailsWait:
				}
			}
			if f.detailsFailure {
				w.WriteHeader(503)
				message := "Retry metadata"
				if f.detailsMessage != "" {
					message = f.detailsMessage
				}
				code, id := "licensing_unavailable", "meta-request"
				if f.detailsCode != "" {
					code, id = f.detailsCode, f.detailsID
				}
				json.NewEncoder(w).Encode(map[string]string{"error": code, "message": message, "request_id": id})
			} else {
				json.NewEncoder(w).Encode(map[string]bool{"accepted": true})
			}
		case "/api/license":
			f.reads++
			if r.Header.Get("Authorization") != "Bearer "+qaKey || f.parameters.values[licensePrefix+"key/"+qaAttempt] != qaKey {
				t.Error("license was fetched before credential was privately persisted")
			}
			if f.htmlFailure {
				w.WriteHeader(502)
				w.Write([]byte("<html>synthetic-private-gateway-body</html>"))
				return
			}
			if f.outage {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(503)
				code, id := "licensing_unavailable", "qa-error"
				if f.detailsCode != "" {
					code, id = f.detailsCode, f.detailsID
				}
				json.NewEncoder(w).Encode(map[string]string{"error": code, "message": "Retry shortly", "request_id": id})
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
	if pending.Code != 303 || pending.Header().Get("Location") != "/license" {
		t.Fatal("connection action did not redirect to a read-only result")
	}
	if f.claims != 0 {
		t.Fatal("creation polled before redirecting")
	}
	if !strings.Contains(f.request("GET", "/license", nil, cookie).Body.String(), "Waiting for your approval") {
		t.Fatal("connection did not wait for explicit approval")
	}
	if f.claims != 1 {
		t.Fatal("redirected page did not make the first status check")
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
	if lost.Header().Get("Retry-After") != "5" {
		t.Fatal("licensing retry delay was not preserved for the browser")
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
func TestLicenseResultRefreshDoesNotStartAnotherAttempt(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, cookie))
	f.approved = true
	w := f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, cookie)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/license" {
		t.Fatalf("successful connection must redirect: %d", w.Code)
	}
	if f.claims != 0 {
		t.Fatal("Connect POST consumed the hosted poll gate before its redirect")
	}
	for i := 0; i < 2; i++ {
		w = f.request("GET", "/license", nil, cookie)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<h2>Connected</h2>") {
			t.Fatal("result navigation did not preserve the connection")
		}
	}
	if f.starts != 1 {
		t.Fatal("refresh created another connection attempt")
	}
}

type pendingLicenseWriteFailure struct {
	ConnectionStore
	failed bool
}

func (s *pendingLicenseWriteFailure) Replace(ctx context.Context, pk, sk string, before, after Record) error {
	if pk == "licensing" && sk == "state" && after.License != nil && after.License.Pending != nil && !s.failed {
		s.failed = true
		return errors.New("pending metadata write failed")
	}
	return s.ConnectionStore.Replace(ctx, pk, sk, before, after)
}

func TestLicenseInterruptedMetadataWriteRetainsDurableSecretCleanup(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, cookie))
	f.h.Licensing.Store = &pendingLicenseWriteFailure{ConnectionStore: f.store}
	w := f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, cookie)
	if w.Code != 503 || f.parameters.values[licensePrefix+"claim/"+qaAttempt] != qaClaim {
		t.Fatal("fixture did not fail after the private secret was saved")
	}
	f.parameters.failDelete = true
	if f.request("GET", "/license", nil, cookie).Code != 503 {
		t.Fatal("cleanup failure was silently discarded")
	}
	f.parameters.failDelete = false
	if f.request("GET", "/license", nil, cookie).Code != 200 || f.parameters.values[licensePrefix+"claim/"+qaAttempt] != "" {
		t.Fatal("refresh did not remove the unreferenced claim secret")
	}
	if f.starts != 1 {
		t.Fatal("cleanup implicitly started a new attempt")
	}
}

func TestLicenseGatewayFailureHasSafeActionableDiagnostics(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, cookie))
	f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, cookie)
	f.approved, f.htmlFailure = true, true
	logs := captureLogs(t)
	if w := f.invoke(t, "GET", "/license", nil, cookie); w.StatusCode != 503 {
		t.Fatal("gateway failure was not reported")
	}
	record := logs.find("management_operation_failed", "license_client_invalid_error_response")
	assertFields(t, record, map[string]any{"license_operation": "license", "license_category": "invalid_error_response", "service_http_status": 502})
	logs.excludes("synthetic-private-gateway-body", qaKey, qaClaim)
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

func TestLicenseAccountMismatchClearsOnlyCandidateAndAllowsReconnect(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	initial := f.request("GET", "/license", nil, cookie)
	token := csrf(t, initial)
	state, err := f.store.Get(context.Background(), "licensing", "state")
	if err != nil {
		t.Fatal(err)
	}
	previous := *state.License
	previous.AccountID = "482438be-98c0-4a7a-91f5-8a890a64e053"
	previous.KeyAttempt = "previous-attempt"
	previous.Connection = "connected"
	previous.Use, previous.Status = "commercial", "trial_active"
	state.License = &previous
	f.store.records["licensing/state"] = state
	f.parameters.values[licensePrefix+"key/previous-attempt"] = "previous-private-key"
	form := url.Values{"csrf": {token}, "action": {"connect"}}
	if result := f.request("POST", "/license", form, cookie); result.Code != 303 {
		t.Fatal(result.Code)
	}
	f.approved = true
	result := f.request("GET", "/license", nil, cookie)
	if result.Code != 503 || !strings.Contains(result.Body.String(), "Connection account mismatch") {
		t.Fatal(result.Code, result.Body.String())
	}
	saved, _ := f.store.Get(context.Background(), "licensing", "state")
	if saved.License.Pending != nil || saved.License.AccountID != previous.AccountID || saved.License.KeyAttempt != previous.KeyAttempt || saved.License.Status != previous.Status {
		t.Fatal("candidate rejection replaced the previous connection")
	}
	if result := f.request("POST", "/license", form, cookie); result.Code != 303 || f.starts != 2 {
		t.Fatal("Reconnect remained stuck", result.Code, f.starts)
	}
	if f.parameters.values[licensePrefix+"key/"+qaAttempt] != "" || f.parameters.values[licensePrefix+"key/previous-attempt"] != "previous-private-key" {
		t.Fatal("cleanup failed to isolate the rejected candidate")
	}
	noLicenseSecrets(t, f, result)
}

type licenseReleaseStore struct {
	ConnectionStore
	cancel                 context.CancelFunc
	releaseErr             error
	releaseContextCanceled bool
}

func (s *licenseReleaseStore) Get(ctx context.Context, pk, sk string) (Record, error) {
	if pk == "licensing" && sk == "state" && s.cancel != nil {
		s.cancel()
		return Record{}, ctx.Err()
	}
	return s.ConnectionStore.Get(ctx, pk, sk)
}
func (s *licenseReleaseStore) Replace(ctx context.Context, pk, sk string, before, after Record) error {
	if pk == "licensing" && sk == "lock" && after.Expires == 0 {
		s.releaseContextCanceled = ctx.Err() != nil
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.releaseErr != nil {
			return s.releaseErr
		}
	}
	return s.ConnectionStore.Replace(ctx, pk, sk, before, after)
}
func TestLicenseLockReleaseOutlivesCanceledClientRequest(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &licenseReleaseStore{ConnectionStore: f.store, cancel: cancel}
	f.h.Licensing.Store = store
	r := httptest.NewRequest("GET", f.config.Origin+"/license", nil).WithContext(ctx)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("primary cancellation should remain failed", w.Code)
	}
	lock, err := f.store.Get(context.Background(), "licensing", "lock")
	if err != nil || lock.Expires != 0 || store.releaseContextCanceled {
		t.Fatal("disconnected request left a busy lease", lock, err)
	}
}
func TestLicenseLockReleaseFailurePreservesSuccessfulHTTPOutcomeAndLogsExpiry(t *testing.T) {
	f := newLicenseFixture(t)
	cookie := f.login(t)
	logs := captureLogs(t)
	f.h.Licensing.Store = &licenseReleaseStore{ConnectionStore: f.store, releaseErr: errors.New("PRIVATE_CLEANUP_CAUSE")}
	w := f.request("GET", "/license", nil, cookie)
	if w.Code != 200 {
		t.Fatal("cleanup replaced primary success", w.Code)
	}
	lock, _ := f.store.Get(context.Background(), "licensing", "lock")
	if lock.Expires <= time.Now().Unix() {
		t.Fatal("failed release must retain the original bounded lease")
	}
	found := false
	for _, record := range logs.all() {
		if record["level"] == "ERROR" && record["reason"] == "license_lock_release_failed" && record["lease_expires_at"] != nil {
			found = true
		}
	}
	if !found || strings.Contains(logs.buf.String(), "PRIVATE_CLEANUP_CAUSE") {
		t.Fatal("cleanup lacks safe actionable ERROR diagnostics")
	}
}

func TestBrowserInstallationLicenseIdentityIsDurableAndCannotBeReplaced(t *testing.T) {
	ctx := context.Background()
	parameters := &privateLicenseParameters{values: map[string]string{}, loseWrite: true}
	if err := SeedLicenseIdentity(ctx, parameters, qaAccount); err != nil {
		t.Fatal(err)
	}
	connection := &LicenseConnection{Parameters: parameters}
	id, err := connection.read(ctx, licensePrefix+"installation")
	if err != nil || id != qaAccount {
		t.Fatalf("saved identity = %q, %v", id, err)
	}
	if err := SeedLicenseIdentity(ctx, parameters, qaAccount); err != nil {
		t.Fatal(err)
	}
	if err := SeedLicenseIdentity(ctx, parameters, qaAttempt); err == nil || !strings.Contains(err.Error(), "/install?installation="+qaAccount) {
		t.Fatalf("mismatched identity did not direct recovery to the original installation: %v", err)
	}
	if err := SeedLicenseIdentity(ctx, parameters, "invalid"); err == nil {
		t.Fatal("accepted an invalid installation identity")
	}
	if parameters.values[licensePrefix+"installation"] != qaAccount {
		t.Fatal("identity changed")
	}
}

func TestAutomaticSetupConnectionRecoversSavedKeyAndDoesNotReconnect(t *testing.T) {
	f := newLicenseFixture(t)
	f.h.Licensing.SignSetup = func(_ context.Context, binding string) (map[string]string, error) {
		return map[string]string{"binding": binding}, nil
	}
	id := "77948869-2fd2-427c-86c6-23b6b1676dbe"
	if err := SeedLicenseIdentity(context.Background(), f.parameters, id); err != nil {
		t.Fatal(err)
	}
	f.outage = true
	f.claimRateOnce = true
	err := f.h.Licensing.ConnectSetup(context.Background(), id, strings.Repeat("a", 64), strings.Repeat("p", 43), "AWS account 123456789012")
	if err == nil {
		t.Fatal("unconfirmed account link was reported as complete")
	}
	if f.parameters.values[licensePrefix+"key/"+qaAttempt] != qaKey {
		t.Fatal("interrupted promotion lost the saved key")
	}
	f.outage = false
	pending, _ := f.store.Get(context.Background(), "licensing", "state")
	pending.License.Pending.Expires = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	f.store.records["licensing/state"] = pending
	if err := f.h.Licensing.ConnectSetup(context.Background(), id, strings.Repeat("a", 64), strings.Repeat("p", 43), "AWS account 123456789012"); err != nil {
		t.Fatal(err)
	}
	if f.starts != 1 || f.claims != 2 {
		t.Fatal("retry created or claimed a second private delivery")
	}
	r, err := f.store.Get(context.Background(), "licensing", "state")
	if err != nil || r.License.Connection != "connected" || r.License.AccountID != qaAccount || r.License.Status != "trial_not_started" {
		t.Fatal("automatic setup did not preserve account/trial state")
	}
	if err := f.h.Licensing.ConnectSetup(context.Background(), id, strings.Repeat("a", 64), strings.Repeat("p", 43), "AWS account 123456789012"); err != nil {
		t.Fatal(err)
	}
	before := f.starts
	r.License.Connection = "disconnected"
	f.store.records["licensing/state"] = r
	if err := f.h.Licensing.ConnectSetup(context.Background(), id, strings.Repeat("a", 64), strings.Repeat("p", 43), "AWS account 123456789012"); err == nil {
		t.Fatal("automatic setup silently reconnected a disconnected installation")
	}
	if f.starts != before {
		t.Fatal("disconnected setup started another attempt")
	}
	noLicenseSecrets(t, f, httptest.NewRecorder())
}

func TestWorkspaceAccountConnectionUsesExistingApprovalAndProtection(t *testing.T) {
	f := newLicenseFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, owner))
	initial := f.request("GET", "/api/workspace/account", nil, owner)
	var view licenseView
	if initial.Code != 200 || json.Unmarshal(initial.Body.Bytes(), &view) != nil || view.State != "Connect your MAR account" {
		t.Fatalf("account connection state unavailable: %d %s", initial.Code, initial.Body.String())
	}
	if f.starts != 0 || f.claims != 0 {
		t.Fatal("opening account connection started approval")
	}
	form := url.Values{"csrf": {token}, "action": {"connect"}, "label": {"Development"}}
	for i := 0; i < 2; i++ {
		start := f.request("POST", "/api/workspace/account", form, owner)
		if start.Code != 202 || json.Unmarshal(start.Body.Bytes(), &view) != nil || !view.Poll {
			t.Fatalf("account approval start unavailable: %d %s", start.Code, start.Body.String())
		}
		noLicenseSecrets(t, f, start)
	}
	if f.starts != 1 || f.claims != 0 {
		t.Fatal("repeated start duplicated approval or claimed before a separate GET")
	}
	pending := f.request("GET", "/api/workspace/account", nil, owner)
	if pending.Code != 200 || json.Unmarshal(pending.Body.Bytes(), &view) != nil || !view.Poll || view.URL == "" {
		t.Fatal("pending approval URL was not returned")
	}
	noLicenseSecrets(t, f, pending)
	f.approved = true
	connected := f.request("GET", "/api/workspace/account", nil, owner)
	if connected.Code != 200 || json.Unmarshal(connected.Body.Bytes(), &view) != nil || view.State != "Connected" || view.Poll {
		t.Fatalf("approved account did not connect: %d %s", connected.Code, connected.Body.String())
	}
	noLicenseSecrets(t, f, connected)
	starts, claims, reads := f.starts, f.claims, f.reads
	if w := f.request("GET", "/api/workspace/account", nil); w.Code != 401 {
		t.Fatal("anonymous account connection access accepted")
	}
	if w := f.request("POST", "/api/workspace/account", url.Values{"action": {"connect"}}, owner); w.Code != 403 {
		t.Fatal("account connection accepted missing CSRF")
	}
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	f.store.Create(context.Background(), grantsKey(f.config), userKey(20), Record{User: f.user, Grant: secret()})
	admin := f.login(t)
	if w := f.request("GET", "/api/workspace/account", nil, admin); w.Code != 403 || !strings.Contains(w.Body.String(), "license_owner_required") {
		t.Fatal("non-owner could inspect account connection")
	}
	if f.starts != starts || f.claims != claims || f.reads != reads {
		t.Fatal("unauthorized account request reached licensing service")
	}
}

func TestWorkspaceReportsInstalledAccountAndRetriesWithoutChangingConnection(t *testing.T) {
	f := newLicenseFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, owner))
	f.approved = true
	f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, owner)
	if response := f.request("GET", "/license", nil, owner); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	f.h.Connections = &Connections{}
	f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	account := licensing.InstalledAccount{ID: 555, Login: "installed-org", Type: "Organization"}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{Account: account}, nil }
	read := func(cookies ...*http.Cookie) workspaceView {
		if len(cookies) == 0 {
			cookies = []*http.Cookie{owner}
		}
		response := f.request("GET", "/api/workspace", nil, cookies...)
		var view workspaceView
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &view) != nil {
			t.Fatalf("workspace unavailable: %d %s", response.Code, response.Body.String())
		}
		noLicenseSecrets(t, f, response)
		return view
	}
	logs := captureLogs(t)
	f.detailsFailure = true
	if view := read(); !view.AccountLinked || !strings.Contains(view.AccountMessage, "could not be updated") {
		t.Fatal("report failure was hidden or broke licensing", view.AccountMessage)
	}
	record := logs.find("installation_details_report_failed", "")
	assertFields(t, record, map[string]any{"level": "ERROR", "service_http_status": 503, "service_code": "licensing_unavailable",
		"service_request_id": "meta-request"})
	if record["error_types"] == nil {
		t.Fatalf("installation report lost the error type: %v", record)
	}
	logs.excludes(qaKey, qaClaim)
	f.detailsFailure = false
	if view := read(); !view.AccountLinked || strings.Contains(view.AccountMessage, "could not be updated") {
		t.Fatal("report did not recover", view.AccountMessage)
	}
	if len(f.details) != 2 || f.details[1].Account != account || f.details[1].DashboardURL != "https://workspace123.lambda-url.us-east-1.on.aws/" {
		t.Fatalf("incorrect display details: %+v", f.details)
	}
	read()
	if len(f.details) != 2 {
		t.Fatal("unchanged acknowledged details were sent again")
	}
	account.Login = "renamed-org"
	f.detailsFailure = true
	read()
	f.detailsFailure = false
	read()
	read()
	if len(f.details) != 4 || f.details[3].Account != account {
		t.Fatal("changed details were not retried until acknowledged", f.details)
	}
	// A new connection must authenticate and report even with unchanged metadata.
	before, err := f.store.Get(context.Background(), "licensing", "state")
	if err != nil {
		t.Fatal(err)
	}
	state := *before.License
	state.KeyAttempt = uuid()
	f.parameters.values[licensePrefix+"key/"+state.KeyAttempt] = qaKey
	after := before
	after.License = &state
	if err := f.store.Replace(context.Background(), "licensing", "state", before, after); err != nil {
		t.Fatal(err)
	}
	read()
	if len(f.details) != 5 || f.starts != 1 {
		t.Fatal("a changed connection reused the previous connection's delivery receipt")
	}
	account.Login = "another-org"
	f.detailsScope = true
	if view := read(); !strings.Contains(view.AccountMessage, "Open Manage MAR account connection and reconnect") {
		t.Fatal("owner did not receive reconnection guidance", view.AccountMessage)
	}
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	if err := f.store.Create(context.Background(), grantsKey(f.config), userKey(20), Record{User: f.user, Grant: secret()}); err != nil {
		t.Fatal(err)
	}
	admin := f.login(t)
	if view := read(admin); !strings.Contains(view.AccountMessage, "Ask @"+f.config.Owner.Login+" to reconnect") || strings.Contains(view.AccountMessage, "Open Manage") {
		t.Fatal("administrator received owner-only instructions", view.AccountMessage)
	}
	// A lifecycle read failure remains visible but must not silently skip the
	// installation's independent account/dashboard report.
	f.detailsScope = false
	f.h.LifecycleURL = "https://syntheticupdate.lambda-url.us-east-1.on.aws/"
	var summaryDeadline time.Time
	f.h.Licensing.Parameters = deadlineLicenseParameters{f.parameters, func(ctx context.Context) {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.After(summaryDeadline) {
			t.Fatal("reporting reused the summary's spent budget")
		}
	}}
	f.h.UpdateSummary = func(ctx context.Context) (lifecycle.Summary, error) {
		summaryDeadline, _ = ctx.Deadline()
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Second {
			t.Fatal("unbounded lifecycle summary")
		}
		return lifecycle.Summary{}, errors.New("synthetic lifecycle read failure")
	}
	count := len(f.details)
	if view := read(); view.Update == nil || view.Update.Blocker == "" || len(f.details) != count+1 {
		t.Fatal("lifecycle failure hid reporting or recovery message")
	}
	if last := f.details[len(f.details)-1]; last.InstalledVersion != "" || last.AvailableVersion != "" || last.VersionChecked != "" {
		t.Fatal("failed summary reported empty/unverified versions")
	}
	f.h.Licensing.Parameters = f.parameters
	account.Login = "paused-org"
	f.h.UpdateSummary = func(context.Context) (lifecycle.Summary, error) {
		return lifecycle.Summary{AdmissionOpen: false, Installed: "v1.0.0 (last verified)", Available: "v2.0.0", Phase: "backup"}, nil
	}
	read()
	if last := f.details[len(f.details)-1]; last.Account != account || last.InstalledVersion != "" || last.AvailableVersion != "" {
		t.Fatal("maintenance report published interim versions or skipped account details")
	}
	f.h.UpdateSummary = func(context.Context) (lifecycle.Summary, error) {
		return lifecycle.Summary{AdmissionOpen: true, Installed: "v1.0.0", Available: "v2.0.0", Phase: "prepare", Checked: "2026-10-30T00:00:00Z"}, nil
	}
	read()
	if last := f.details[len(f.details)-1]; last.InstalledVersion != "v1.0.0" || strings.Contains(last.InstalledVersion, "last verified") {
		t.Fatal("preparation misreported the running version", last)
	}
	f.h.UpdateSummary = nil
	account.Login = "stalled-org"
	// A stalled vendor request is bounded without cancelling the display request.
	f.detailsScope = false
	release := make(chan struct{})
	defer close(release)
	f.detailsWait = release
	started := time.Now()
	if view := read(); !view.AccountLinked || !strings.Contains(view.AccountMessage, "could not be updated") {
		t.Fatal("slow reporting prevented workspace display", view.AccountMessage)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("display reporting exceeded its short deadline")
	}
}

type pauseAfterLifecycleRead struct {
	maintenance.API
	after func()
	reads int
}

func (s *pauseAfterLifecycleRead) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := s.API.GetItem(ctx, in, opts...)
	if key, ok := in.Key["sk"].(*dt.AttributeValueMemberS); ok && key.Value == maintenance.Control && err == nil {
		s.reads++
		if s.reads == 1 {
			s.after()
		}
	}
	return out, err
}
func TestReportLifecycleUsesItsSummaryAdmissionObservation(t *testing.T) {
	f := newLicenseFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, owner))
	f.approved = true
	f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, owner)
	if response := f.request("GET", "/license", nil, owner); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	account := licensing.InstalledAccount{ID: 555, Login: "installed-org", Type: "Organization"}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{Account: account}, nil }
	_, native, _ := nativeReentryClient(t, false, false)
	original := native.Store
	before, err := original.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	paused := before
	paused.AdmissionOpen = false
	paused.AdmissionEpoch++
	paused.Operation = &lifecycle.Operation{Phase: "running", Step: "backup", Target: lifecycle.Candidate{Version: "v2.0.0"}}
	api := &pauseAfterLifecycleRead{API: original.API, after: func() {
		if err := original.Save(context.Background(), before, paused); err != nil {
			t.Fatal(err)
		}
	}}
	native.Store.API = api
	f.h.Lifecycle = native
	count := len(f.details)
	if err := f.h.ReportLifecycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if api.reads != 2 || len(f.details) != count+1 {
		t.Fatalf("did not cross raced state/report boundaries: reads=%d reports=%d", api.reads, len(f.details)-count)
	}
	report := f.details[len(f.details)-1]
	if report.Account != account || report.LifecycleURL != "" || report.InstalledVersion != "" || report.AvailableVersion != "" || report.VersionChecked != "" {
		t.Fatalf("raced report published interim versions: %+v", report)
	}
}

// PR #180 review: the MAR account service's message is never logged. A code
// MAR recognizes gets MAR's explanation; any other failure keeps its screened
// code, status and request ID, which find the service's own record.
func TestInstallationReportFailureScreensTheServiceExplanation(t *testing.T) {
	f := newLicenseFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/license", nil, owner))
	f.approved = true
	f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, owner)
	if response := f.request("GET", "/license", nil, owner); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	f.h.Connections = &Connections{}
	f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Account: licensing.InstalledAccount{ID: 555, Login: "installed-org", Type: "Organization"}}, nil
	}
	logs := captureLogs(t)
	f.detailsFailure, f.detailsMessage = true, "PRIVATE customer note"
	if response := f.request("GET", "/api/workspace", nil, owner); response.Code != 200 {
		t.Fatalf("workspace unavailable: %d", response.Code)
	}
	record := logs.find("installation_details_report_failed", "")
	if record["error"] != nil || record["detail"] != "the MAR account service is temporarily unavailable" || record["service_code"] != "licensing_unavailable" ||
		record["service_http_status"] != float64(503) || record["service_request_id"] != "meta-request" {
		t.Fatalf("service message logged or the failure lost its service fields: %v", record)
	}
	logs.excludes("PRIVATE")

	f.detailsCode, f.detailsID = "installation_disconnected", "meta-request-2"
	if response := f.request("GET", "/api/workspace", nil, owner); response.Code != 200 {
		t.Fatalf("workspace unavailable: %d", response.Code)
	}
	var recognized map[string]any
	for _, line := range logs.all() {
		if line["msg"] == "installation_details_report_failed" && line["service_code"] == "installation_disconnected" {
			recognized = line
		}
	}
	if recognized == nil || recognized["detail"] != "the MAR account service reports that this installation is disconnected" || recognized["service_request_id"] != "meta-request-2" {
		t.Fatalf("recognized code lost MAR's explanation: %v", recognized)
	}
	logs.excludes("PRIVATE")

	// PR #180 review: the account service's code and request ID are remote
	// values too, so free text in either is left out.
	f.detailsMessage, f.detailsCode, f.detailsID = "", "PRIVATE service code", "PRIVATE request id"
	if response := f.request("GET", "/api/workspace", nil, owner); response.Code != 200 {
		t.Fatalf("workspace unavailable: %d", response.Code)
	}
	reported := 0
	for _, line := range logs.all() {
		if line["msg"] == "installation_details_report_failed" {
			reported++
		}
	}
	if reported != 3 {
		t.Fatalf("third report failure was not logged: %d records", reported)
	}
	logs.excludes("PRIVATE")

	// PR #180 review: a region mismatch keeps MAR's explanation, and a
	// credential-shaped code is neither a field nor part of the detail.
	pat := "ghp_" + strings.Repeat("a", 36)
	for _, tc := range []struct{ code, id, detail string }{
		{"installation_region_mismatch", "meta-request-4", "the dashboard address does not match this installation's AWS region"},
		{pat, "meta-request-5", "the MAR account service returned an error MAR does not recognize"},
	} {
		f.detailsMessage, f.detailsCode, f.detailsID = "PRIVATE customer note", tc.code, tc.id
		if response := f.request("GET", "/api/workspace", nil, owner); response.Code != 200 {
			t.Fatalf("workspace unavailable: %d", response.Code)
		}
		var line map[string]any
		for _, candidate := range logs.all() {
			if candidate["msg"] == "installation_details_report_failed" && candidate["service_request_id"] == tc.id {
				line = candidate
			}
		}
		wantCode := any(tc.code)
		if tc.code == pat {
			wantCode = nil
		}
		if line == nil || line["detail"] != tc.detail || line["service_code"] != wantCode {
			t.Fatalf("%s: %v", tc.code, line)
		}
	}
	logs.excludes("PRIVATE")
	logs.excludes("ghp_")
}

// PR #180 review: a licensing failure's code and request ID come from the MAR
// account service, so they are written only when they pass the identifier
// screen.
func TestLicenseServiceFailureScreensServiceIdentifiers(t *testing.T) {
	for _, tc := range []struct{ code, id string }{
		{"", ""},
		{"PRIVATE service code", "PRIVATE request id"},
	} {
		f := newLicenseFixture(t)
		cookie := f.login(t)
		token := csrf(t, f.request("GET", "/license", nil, cookie))
		f.request("POST", "/license", url.Values{"csrf": {token}, "action": {"connect"}}, cookie)
		f.approved, f.outage, f.detailsCode, f.detailsID = true, true, tc.code, tc.id
		logs := captureLogs(t)
		if response := f.request("GET", "/license", nil, cookie); response.Code != 503 {
			t.Fatalf("outage response = %d", response.Code)
		}
		record := logs.find("management_operation_failed", "license_service_failed")
		if tc.code == "" {
			assertFields(t, record, map[string]any{"service_http_status": 503, "service_code": "licensing_unavailable", "service_request_id": "qa-error"})
			continue
		}
		if record["service_http_status"] != float64(503) || record["service_code"] != nil || record["service_request_id"] != nil {
			t.Fatalf("unscreened service identifiers: %v", record)
		}
		logs.excludes("PRIVATE")
	}
}
