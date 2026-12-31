package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type catalogMemory struct {
	rows map[string]modelcatalog.Catalog
}

func (s *catalogMemory) Load(_ context.Context, p string) (modelcatalog.Catalog, error) {
	c, ok := s.rows[p]
	if !ok {
		return c, modelcatalog.ErrMissing
	}
	return c, nil
}
func (s *catalogMemory) Begin(_ context.Context, j modelcatalog.Job, _ string, _ *maintenance.ExecutionFence) (modelcatalog.Catalog, bool, error) {
	c := s.rows[j.Provider]
	if c.Active(time.Unix(j.Started, 0)) && c.Pending.Image == j.Image && c.Pending.Connection == j.Connection {
		return c, false, nil
	}
	c.Pending = &j
	c.Attempted = j.Started
	c.AttemptImage = j.Image
	c.AttemptConnection = j.Connection
	c.Error = ""
	s.rows[j.Provider] = c
	return c, true, nil
}
func (s *catalogMemory) Complete(_ context.Context, j modelcatalog.Job, choices *modelcatalog.Choices, reason string, now time.Time) error {
	c := s.rows[j.Provider]
	if c.Pending == nil || *c.Pending != j {
		return modelcatalog.ErrConflict
	}
	c.Pending = nil
	c.Error = reason
	if choices != nil {
		c.Choices = *choices
		c.Updated = now.Unix()
		c.Image = j.Image
		c.Connection = j.Connection
		c.Error = ""
	}
	s.rows[j.Provider] = c
	return nil
}
func addCatalog(f *fixture, cloud *connectionCloud) *catalogMemory {
	f.h.Connections.Machines = map[string]string{}
	for _, p := range reviewsettings.Providers {
		f.h.Connections.Machines[p] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + p
	}
	f.h.Connections.Machines["codex"] = f.h.Connections.Machine
	store := &catalogMemory{rows: map[string]modelcatalog.Catalog{}}
	f.h.Catalog = &ModelCatalog{Store: store, Connections: f.h.Connections, Executions: cloud, Machine: "arn:aws:states:us-east-1:123456789012:stateMachine:catalog", Now: func() time.Time { return f.now }, Images: func(context.Context) (map[string]string, error) {
		m := map[string]string{}
		for _, p := range reviewsettings.Providers {
			m[p] = "sha256:" + strings.Repeat("b", 64)
		}
		return m, nil
	}}
	return store
}
func TestModelRefreshAuthorizationDeduplicationAndFailureRetry(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	cookie := f.login(t)
	if w := f.request("POST", "/settings/models/refresh", nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := f.request("POST", "/settings/models/refresh", nil, cookie); w.Code != 403 {
		t.Fatal(w.Code)
	}
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	a := currentAttempt(t, f)
	handoff, err := f.h.Connections.handoff(a)
	if err != nil {
		t.Fatal(err)
	}
	if err = handoff.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := len(cloud.starts)
	if w := f.request("GET", "/settings", nil, cookie); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if len(cloud.starts) != start {
		t.Fatal("settings GET started catalog work")
	}
	if _, err := f.h.Catalog.Views(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	job := *store.rows["codex"].Pending
	if len(cloud.starts) != start+1 {
		t.Fatalf("unconnected providers launched %d tasks", len(cloud.starts)-start)
	}
	for range 2 {
		if w := f.request("POST", "/settings/models/refresh", url.Values{"csrf": {token}}, cookie); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	for _, in := range cloud.starts[start:] {
		if aws.ToString(in.Name) != job.ID {
			t.Fatal("duplicate task allocated")
		}
	}
	if err = store.Complete(context.Background(), job, nil, "discovery_failed", f.now); err != nil {
		t.Fatal(err)
	}
	attempts := len(cloud.starts)
	f.request("GET", "/settings", nil, cookie)
	if len(cloud.starts) != attempts {
		t.Fatal("failed refresh retried on page load")
	}
	w := f.request("POST", "/settings/models/refresh", url.Values{"csrf": {token}}, cookie)
	if w.Code != 200 || store.rows["codex"].Pending.ID == job.ID {
		t.Fatal("manual retry failed")
	}
}

type racingCatalogStore struct{ *catalogMemory }

func (s racingCatalogStore) Begin(ctx context.Context, job modelcatalog.Job, raw string, fence *maintenance.ExecutionFence) (modelcatalog.Catalog, bool, error) {
	// A competing request claimed the same binding and died before launch.
	job.ID = strings.Repeat("e", 32)
	if _, _, err := s.catalogMemory.Begin(ctx, job, raw, fence); err != nil {
		return modelcatalog.Catalog{}, false, err
	}
	return modelcatalog.Catalog{}, false, modelcatalog.ErrConflict
}
func TestCatalogBeginLoserLaunchesTheMatchingWinningClaim(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	f.h.Catalog.Store = racingCatalogStore{store}
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	h, _ := f.h.Connections.handoff(currentAttempt(t, f))
	if err := h.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := len(cloud.starts)
	if w := f.request("POST", "/settings/models/refresh", url.Values{"csrf": {token}}, cookie); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(cloud.starts) != before+1 {
		t.Fatal("winning claim stranded")
	}
	started := cloud.starts[before]
	var job modelcatalog.Job
	if err := json.Unmarshal([]byte(aws.ToString(started.Input)), &job); err != nil {
		t.Fatal(err)
	}
	if job != *store.rows["codex"].Pending || aws.ToString(started.Name) != job.ID {
		t.Fatal("did not launch exact winning claim", job)
	}
}
func TestCatalogImageReadFailureRetainsEveryProvidersCachedChoices(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	for _, provider := range reviewsettings.Providers {
		store.rows[provider] = modelcatalog.Catalog{Updated: 1, Choices: modelcatalog.Choices{Models: []string{provider + "-cached-model"}, Efforts: []string{"high"}}}
	}
	failure := errors.New("snapshot unavailable")
	f.h.Catalog.Images = func(context.Context) (map[string]string, error) { return nil, failure }
	views, err := f.h.Catalog.Views(context.Background(), true, true)
	if !errors.Is(err, failure) || len(views) != 5 || len(cloud.starts) != 0 {
		t.Fatal(views, err)
	}
	for _, view := range views {
		if !view.Failed || view.Refreshing || len(view.Models) != 1 || view.Models[0] != view.Provider+"-cached-model" {
			t.Fatal(view)
		}
	}
}

func TestCatalogResponseWriteFailureUsesWorkspaceLog(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		imagesErr     error
	}{
		{"readable catalog", "Connect this provider to refresh its models.", 200, nil},
		{"unavailable images", "The current model list could not be read. Your previous choices are still available; retry shortly.", 503, errors.New("private image dependency failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			store := addCatalog(f, cloud)
			var providers []string
			for _, provider := range reviewsettings.Providers {
				store.rows[provider] = modelcatalog.Catalog{Updated: 1, Choices: modelcatalog.Choices{Models: []string{provider + "-cached"}, Efforts: []string{"high"}}}
				providers = append(providers, fmt.Sprintf(`{"provider":%q,"models":[%q],"efforts":["high"],"updated":1,"refreshing":false,"message":%q,"failed":%t}`, provider, provider+"-cached", tc.message, tc.status == 503))
			}
			f.h.Catalog.Images = func(context.Context) (map[string]string, error) { return nil, tc.imagesErr }
			cookie := f.login(t)
			r := httptest.NewRequest("GET", f.config.Origin+"/settings/models", nil)
			r.AddCookie(cookie)
			r = r.WithContext(logctx.With(r.Context(), logctx.HTTPRequestID, testRequestID))
			w := &failingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
			logs := captureLogs(t)
			f.h.ServeHTTP(w, r)
			wantBody := "{\"providers\":[" + strings.Join(providers, ",") + "]}\n"
			if w.Code != tc.status || w.Result().Header.Get("Content-Type") != "application/json" || w.attempted.String() != wantBody {
				t.Fatalf("catalog response: status=%d headers=%v attempted=%s", w.Code, w.Result().Header, w.attempted.String())
			}
			record := logs.find("workspace_response_failed", "")
			assertFields(t, record, map[string]any{"level": "ERROR", "reason": "response_write_failed", "route": "model_catalog", "http_request_id": testRequestID, "actor_id": 10})
			if got := fmt.Sprint(record["error_types"]); got != "[*errors.errorString]" {
				t.Fatalf("write cause = %s", got)
			}
			logs.none("model_catalog_response_failed")
			if tc.imagesErr != nil {
				record := logs.find("model_catalog_request_failed", "")
				assertFields(t, record, map[string]any{"level": "WARN", "reason": "catalog_unavailable", "http_request_id": testRequestID})
				if got := fmt.Sprint(record["error_types"]); got != "[*errors.errorString]" {
					t.Fatalf("images cause = %s", got)
				}
			} else {
				logs.none("model_catalog_request_failed")
			}
			logs.excludes("private response write failure", "private image dependency failure")
		})
	}
}

func TestCatalogStartResponseLossRetriesExactInputAndCachedChoicesSurvive(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	a := currentAttempt(t, f)
	h, _ := f.h.Connections.handoff(a)
	if err := h.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.rows["codex"] = modelcatalog.Catalog{Updated: 1, Choices: modelcatalog.Choices{Models: []string{"cached-model"}, Efforts: []string{"high"}}}
	cloud.failStart = true
	logs := captureLogs(t)
	if w := f.request("POST", "/settings/models/refresh", url.Values{"csrf": {token}}, cookie); w.Code != 503 || !strings.Contains(w.Body.String(), "cached-model") {
		t.Fatal(w.Code, w.Body.String())
	}
	previous := cloud.starts[len(cloud.starts)-1]
	cloud.failStart = false
	f.request("POST", "/settings/models/refresh", url.Values{"csrf": {token}}, cookie)
	last := cloud.starts[len(cloud.starts)-1]
	if aws.ToString(previous.Name) != aws.ToString(last.Name) || aws.ToString(previous.Input) != aws.ToString(last.Input) {
		t.Fatal("uncertain start duplicated")
	}
	// A claimed or joined refresh has no reason; the record omits the field.
	decisions := 0
	for _, record := range logs.all() {
		if record["msg"] == "catalog_refresh_decision" && record["provider"] == "codex" {
			decisions++
			if _, ok := record["reason"]; ok {
				t.Fatalf("refresh decision carries a reason: %v", record)
			}
		}
	}
	if decisions == 0 {
		t.Fatal("refresh decision was not logged")
	}
}
func TestIdleScheduledCatalogAddsNoLogs(t *testing.T) {
	f, cloud := connectionFixture(t)
	addCatalog(f, cloud)
	logs := captureLogs(t)
	if _, err := Invocation(f.h)(t.Context(), []byte(`{"operation":"catalog_refresh"}`)); err != nil {
		t.Fatal(err)
	}
	if len(cloud.starts) != 0 {
		t.Fatal("refresh started with no provider connected")
	}
	logs.none("work_phase")
	logs.none("catalog_refresh_decision")
}

func TestScheduledCatalogInvocationCannotBeForgedThroughHTTPBody(t *testing.T) {
	f := newFixture(t)
	invoke := Invocation(f.h)
	body, _ := json.Marshal(map[string]any{"rawPath": "/settings/models/refresh", "requestContext": map[string]any{"http": map[string]string{"method": "GET"}}, "headers": map[string]string{"origin": f.config.Origin}, "body": `{"operation":"catalog_refresh"}`})
	result, err := invoke(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	if !strings.Contains(string(data), `"statusCode":401`) {
		t.Fatal(string(data))
	}
	if _, err := invoke(context.Background(), []byte(`{"operation":"catalog_refresh"}`)); err == nil {
		t.Fatal("unconfigured refresh accepted")
	}
}
func TestFailureHandlerCannotOverwriteCompletedWorker(t *testing.T) {
	store := &catalogMemory{rows: map[string]modelcatalog.Catalog{}}
	job := modelcatalog.Job{Provider: "codex", ID: strings.Repeat("a", 32), Image: "sha256:" + strings.Repeat("b", 64), Connection: strings.Repeat("c", 64), Started: 1, Expires: 601}
	store.rows["codex"] = modelcatalog.Catalog{Error: "discovery_failed"}
	status, err := CatalogFailure(store)(context.Background(), job)
	if err != nil || status != "superseded" || store.rows["codex"].Error != "discovery_failed" {
		t.Fatal(status, err)
	}
	if errors.Is(err, modelcatalog.ErrConflict) {
		t.Fatal("conflict surfaced as task failure")
	}
}

func TestDailyRefreshHandlesJitterAndExpiredLoginHistory(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	a := currentAttempt(t, f)
	handoff, _ := f.h.Connections.handoff(a)
	if err := handoff.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.Catalog.Views(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	job := *store.rows["codex"].Pending
	choices := modelcatalog.Choices{Models: []string{"gpt-6.1-sol"}, Efforts: []string{"low"}}
	if err := store.Complete(context.Background(), job, &choices, "", f.now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// The next day's scheduled event arrives earlier within its flexible window.
	f.now = f.now.Add(24*time.Hour - time.Minute)
	previous := len(cloud.starts)
	if _, err := f.h.Catalog.Views(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	if len(cloud.starts) != previous+1 {
		t.Fatal("daily event skipped due to completion time or scheduler jitter")
	}
	job = *store.rows["codex"].Pending
	if err := store.Complete(context.Background(), job, nil, "discovery_failed", f.now); err != nil {
		t.Fatal(err)
	}
	if views, err := f.h.Catalog.Views(t.Context(), false, false); err != nil || !views[0].Failed || !strings.Contains(views[0].Message, "failed or expired") {
		t.Fatal(views, err)
	}
	f.now = f.now.Add(24*time.Hour - time.Minute)
	previous = len(cloud.starts)
	if _, err := f.h.Catalog.Views(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	if len(cloud.starts) != previous+1 {
		t.Fatal("daily failed-provider retry skipped due to jitter")
	}
	// A durable receipt remains authoritative after AWS deletes closed execution history.
	delete(cloud.states, a.arn())
	cloud.failStatus = true
	cloud.failCleanup = true
	f.now = f.now.Add(92 * 24 * time.Hour)
	previous = len(cloud.starts)
	if _, err := f.h.Catalog.Views(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	if len(cloud.starts) != previous+1 {
		t.Fatal("expired login history blocked a connected provider")
	}
}
func TestCatalogPollingServesCachedChoicesWhenConnectionsAreUnavailable(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	cookie := f.login(t)
	store.rows["claude"] = modelcatalog.Catalog{Updated: f.now.Unix(), Choices: modelcatalog.Choices{Models: []string{"haiku"}, Efforts: []string{"high"}}}
	// Connection storage and interactive AWS reads are unavailable; polling must
	// still serve last successful choices without running connection cleanup.
	f.store.fail = true
	cloud.failStatus = true
	cloud.failCleanup = true
	before := len(cloud.starts)
	logs := captureLogs(t)
	views, err := f.h.Catalog.Views(context.Background(), false, false)
	if err != nil || len(views) != 5 || views[1].Models[0] != "haiku" || len(cloud.starts) != before {
		t.Fatal(views, err)
	}
	if got := strings.Count(logs.buf.String(), `"level":"WARN","msg":"model_catalog_connection_unreadable"`); got != len(views) {
		t.Fatalf("want one unreadable connection warning per provider, got %d", got)
	}
	f.store.fail = false
	w := f.request("GET", "/settings/models", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "haiku") {
		t.Fatal(w.Code)
	}
}

func TestCatalogPollingServesCachedChoicesWhenConnectionLookupsHang(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	for _, p := range reviewsettings.Providers {
		if err := f.h.Connections.forProvider(p).Start(t.Context(), "", f.now); err != nil {
			t.Fatal(err)
		}
		store.rows[p] = modelcatalog.Catalog{Updated: 1, Choices: modelcatalog.Choices{Models: []string{p + "-cached"}}}
	}
	cloud.observeGet = func(ctx context.Context) { <-ctx.Done() }
	cloud.getErr = context.DeadlineExceeded
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		views, err := f.h.Catalog.Views(t.Context(), false, false)
		if elapsed := time.Since(started); err != nil || len(views) != len(reviewsettings.Providers) || elapsed > 5*time.Second {
			t.Fatal(views, err, elapsed)
		}
		for _, view := range views {
			if view.Failed || len(view.Models) != 1 || view.Models[0] != view.Provider+"-cached" {
				t.Fatal(view)
			}
		}
	})
}

func TestCatalogStatusBeforeAndAfterDisconnect(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	if err := f.h.Connections.Start(context.Background(), "", f.now); err != nil {
		t.Fatal(err)
	}
	attempt := currentAttempt(t, f)
	cloud.states[attempt.arn()] = types.ExecutionStatusSucceeded
	publishConnectionResult(t, f.h.Connections, attempt)
	store.rows["codex"] = modelcatalog.Catalog{Pending: &modelcatalog.Job{Image: "sha256:" + strings.Repeat("c", 64), Expires: f.now.Add(time.Minute).Unix()}}
	views, err := f.h.Catalog.Views(context.Background(), false, false)
	if err != nil || views[0].Refreshing || !views[0].Failed || strings.Contains(views[0].Message, "Refreshing") || !strings.Contains(views[0].Message, "Use Refresh models") {
		t.Fatal(views, err)
	}

	if err := f.h.Connections.Disconnect(t.Context(), attempt.ID, f.now); err != nil {
		t.Fatal(err)
	}
	cloud.failStatus, cloud.failCleanup = true, true
	starts, deletes := len(cloud.starts), cloud.deletes
	for _, cached := range []modelcatalog.Catalog{{}, {Error: "refresh_expired"}, store.rows["codex"]} {
		cached.Updated, cached.Choices.Models = f.now.Unix(), []string{"cached-model"}
		store.rows["codex"] = cached
		for _, trigger := range []bool{false, true} {
			views, err := f.h.Catalog.Views(t.Context(), trigger, trigger)
			if err != nil || views[0].Message != "Connect this provider to refresh its models." || views[0].Failed || views[0].Refreshing || len(views[0].Models) != 1 {
				t.Fatal(trigger, views, err)
			}
		}
	}
	if len(cloud.starts) != starts || cloud.deletes != deletes {
		t.Fatal("reading a disconnected provider started or cleaned up work")
	}
}

// A request the models endpoint rejects before reading the catalog is logged
// under the endpoint's route: a signed-in POST to the read path, and any
// request when the deployment has no catalog.
func TestModelChoicesRejectionNamesItsRoute(t *testing.T) {
	f, cloud := connectionFixture(t)
	addCatalog(f, cloud)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	logs := captureLogs(t)
	if w := f.request("POST", "/settings/models", url.Values{"csrf": {token}}, cookie); w.Code != 405 {
		t.Fatalf("status %d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "method_not_allowed"), map[string]any{"route": "model_catalog", "response_status": 405})
	f.h.Catalog = nil
	if w := f.request("GET", "/settings/models", nil, cookie); w.Code != 503 {
		t.Fatalf("status %d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "model_catalog_unconfigured"), map[string]any{"route": "model_catalog", "response_status": 503})
}

// Every caller of Views gets one ERROR record per failure: the deployment-wide
// image failure without a provider, and each unreadable provider cache under
// its provider, so a second failure keeps its own cause.
func TestCatalogFailuresAreEachLoggedOnceForEveryCaller(t *testing.T) {
	for _, caller := range []string{"/settings", "/settings/models", "/api/workspace", "catalog_refresh"} {
		t.Run(caller, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
			store := addCatalog(f, cloud)
			f.h.Catalog.Store = catalogWithUnreadableProvider{store, "grok"}
			failure := &smithy.GenericAPIError{Code: "ImagesUnavailable", Message: "private catalog dependency text"}
			f.h.Catalog.Images = func(context.Context) (map[string]string, error) { return nil, failure }
			cookie := f.login(t)
			logs := captureLogs(t)
			switch caller {
			case "catalog_refresh":
				if _, err := logctxtest.Invoke(t, context.Background(), logctx.Lambda(Invocation(f.h)), map[string]string{"operation": "catalog_refresh"}); !errors.Is(err, failure) {
					t.Fatalf("refresh error = %v", err)
				}
				logs.none("invocation_failed")
			case "/settings/models":
				if w := f.request("GET", caller, nil, cookie); w.Code != 503 {
					t.Fatalf("status %d", w.Code)
				}
			default:
				if w := f.request("GET", caller, nil, cookie); w.Code != 200 {
					t.Fatalf("status %d", w.Code)
				}
			}
			var records []map[string]any
			for _, record := range logs.all() {
				if record["msg"] == "model_catalog_request_failed" {
					records = append(records, record)
				}
			}
			if len(records) != 2 {
				t.Fatalf("want two catalog failure records, got %v", records)
			}
			for i, want := range []map[string]any{
				{"msg": "model_catalog_request_failed", "reason": "catalog_unavailable", "error_code": "ImagesUnavailable"},
				{"msg": "model_catalog_request_failed", "reason": "catalog_unavailable", "error_code": "CatalogReadFailed", "provider": "grok"},
			} {
				if caller == "/settings/models" {
					// The endpoint's own route names its catalog failures.
					want["route"] = "model_catalog"
				}
				assertFields(t, records[i], want)
				if got := fmt.Sprint(records[i]["error_types"]); got != "[*smithy.GenericAPIError]" {
					t.Fatalf("cause = %s", got)
				}
			}
			if _, ok := records[0]["provider"]; ok {
				t.Fatalf("deployment-wide failure named a provider: %v", records[0])
			}
			logs.excludes("private catalog dependency text")
		})
	}
}

func TestManagementLogVolume(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	logs := captureLogs(t)
	cookie := f.login(t)
	if cookie.Value == "" {
		t.Fatal("OAuth flow produced no session")
	}
	logbudgettest.Shared(t, "management GitHub sign-in", 1, 2, logs.buf.Bytes())
	logs.buf.Reset()

	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	handler := logctx.Lambda(FunctionURL(f.h))
	getPage := func() events.LambdaFunctionURLResponse {
		t.Helper()
		var response events.LambdaFunctionURLResponse
		event := events.LambdaFunctionURLRequest{
			RawPath: "/connections/codex", Cookies: []string{cookie.Name + "=" + cookie.Value},
			RequestContext: events.LambdaFunctionURLRequestContext{
				RequestID: logbudget.RequestID,
				HTTP:      events.LambdaFunctionURLRequestContextHTTPDescription{Method: http.MethodGet},
			},
		}
		raw, err := logctxtest.Invoke(t, ctx, handler, event)
		if err != nil || json.Unmarshal(raw, &response) != nil {
			t.Fatalf("management response=%s err=%v", raw, err)
		}
		return response
	}
	page := getPage()
	if page.StatusCode != 200 || !strings.Contains(page.Body, "Connect Codex") || len(cloud.starts) != 0 {
		t.Fatalf("connection page: status=%d, starts=%d", page.StatusCode, len(cloud.starts))
	}
	logbudgettest.Shared(t, "management page load", 10, 1, logs.buf.Bytes())

	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	logs.buf.Reset()
	if w := f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); w.Code != 303 || len(cloud.starts) != 1 {
		t.Fatalf("provider sign-in: status=%d, starts=%d", w.Code, len(cloud.starts))
	}
	logbudgettest.Shared(t, "management provider sign-in start", 1, 1, logs.buf.Bytes())
	attempt := currentAttempt(t, f)
	handoff, err := f.h.Connections.handoff(attempt)
	if err != nil {
		t.Fatal(err)
	}
	logs.buf.Reset()
	poll := getPage()
	if poll.StatusCode != 200 || !strings.Contains(poll.Body, `data-poll="true"`) || len(cloud.starts) != 1 {
		t.Fatalf("provider poll: status=%d, starts=%d", poll.StatusCode, len(cloud.starts))
	}
	// One two-minute sign-in tab per day, polling at the UI's 2s interval.
	logbudgettest.Shared(t, "management connection poll", 60, 1, logs.buf.Bytes())

	if err := handoff.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	logs.buf.Reset()
	if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(Invocation(f.h)), map[string]string{"operation": "catalog_refresh"}); err != nil ||
		store.rows["codex"].Pending == nil || len(cloud.starts) != 2 {
		t.Fatalf("catalog refresh: pending=%v starts=%d err=%v", store.rows["codex"].Pending, len(cloud.starts), err)
	}
	logbudgettest.Shared(t, "scheduled catalog refresh with one connected provider", 1, 1, logs.buf.Bytes())
}
