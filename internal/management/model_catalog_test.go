package management

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"net/url"
	"strings"
	"testing"
	"time"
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
func (s *catalogMemory) Begin(_ context.Context, j modelcatalog.Job, _ string) (modelcatalog.Catalog, bool, error) {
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

func (s racingCatalogStore) Begin(ctx context.Context, job modelcatalog.Job, raw string) (modelcatalog.Catalog, bool, error) {
	// A competing request claimed the same binding and died before launch.
	job.ID = strings.Repeat("e", 32)
	if _, _, err := s.catalogMemory.Begin(ctx, job, raw); err != nil {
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
func TestCatalogStatusPollingUsesOnlyCacheAndDoesNotStartOrCleanUp(t *testing.T) {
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
	views, err := f.h.Catalog.Views(context.Background(), false, false)
	if err != nil || len(views) != 5 || views[1].Models[0] != "haiku" || len(cloud.starts) != before {
		t.Fatal(views, err)
	}
	f.store.fail = false
	w := f.request("GET", "/settings/models", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "haiku") {
		t.Fatal(w.Code)
	}
}

func TestOldImageClaimDoesNotLeaveFalseRefreshingMessage(t *testing.T) {
	f, cloud := connectionFixture(t)
	store := addCatalog(f, cloud)
	store.rows["codex"] = modelcatalog.Catalog{Pending: &modelcatalog.Job{Image: "sha256:" + strings.Repeat("c", 64), Expires: f.now.Add(time.Minute).Unix()}}
	views, err := f.h.Catalog.Views(context.Background(), false, false)
	if err != nil || views[0].Refreshing || !views[0].Failed || strings.Contains(views[0].Message, "Refreshing") || !strings.Contains(views[0].Message, "Use Refresh models") {
		t.Fatal(views, err)
	}
}
