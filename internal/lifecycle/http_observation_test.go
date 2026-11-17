package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestIndependentHTTPRetainsRecoveryDetailsWhenNativeInspectionFails(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "retained-execution", Phase: "backup", ApplyStarted: false, Hold: true, Target: fixtureCandidate().Pinned(), Native: map[string]string{"sql-arn/verify": "retained-helper"}, Backup: &Backup{ID: strings.Repeat("b", 64), Operation: strings.Repeat("e", 64), Created: time.Now(), Hold: true, Resources: []BackupResource{{Kind: "aurora", Status: "available", Copy: "retained-snapshot-copy"}}}}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	saved, _ := store.Read(ctx)
	page := HTTP{Controller: Controller{Store: store}, Reconcile: func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 3100*time.Millisecond {
			t.Error("native observation has no short independent budget")
		}
		return errors.New("SENSITIVE_SYNTHETIC_NATIVE_DIAGNOSTIC")
	}, Target: func(context.Context) (Candidate, error) {
		t.Error("native outage fetched catalog")
		return Candidate{}, errors.New("unused")
	}}
	config := management.Config{Origin: "https://lifecycle.test", ClientID: "client", ClientSecret: "synthetic", Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	auth := management.DynamoStore{API: api, Table: store.Table}
	token := strings.Repeat("o", 43)
	sum := sha256.Sum256([]byte(token))
	if e := auth.Create(ctx, "session:"+base64.RawURLEncoding.EncodeToString(sum[:]), "value", management.Record{User: config.Owner, Generation: config.Generation, Grant: "owner", CSRF: strings.Repeat("s", 43), Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
		t.Fatal(e)
	}
	h := management.Handler{Store: auth, Config: func(context.Context) (management.Config, error) { return config, nil }, PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, s management.Record) {
		page.Serve(w, r, Actor{ID: s.User.ID, CSRF: s.CSRF})
	}}
	server := httptest.NewServer(h)
	defer server.Close()
	request := func(method, path string, form url.Values) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, server.URL+path, strings.NewReader(form.Encode()))
		req.AddCookie(&http.Cookie{Name: "__Host-mar-session", Value: token})
		if method == "POST" {
			req.Header.Set("Origin", config.Origin)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		res, e := server.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, raw
	}
	for _, path := range []string{"/", "/guide"} {
		code, raw := request("GET", path, nil)
		body := string(raw)
		if code != 200 {
			t.Fatalf("retained recovery %s unavailable: %d", path, code)
		}
		for _, text := range []string{saved.Operation.ID, "retained-execution", "retained-snapshot-copy", "Held while this operation or recovery is unresolved", "Native update status is unconfirmed.", "Last reported status.", "data-confirmed=\"false\"", "data-automatic=\"false\"", "Needs attention"} {
			if !strings.Contains(body, text) {
				t.Errorf("%s lost retained recovery/stale evidence %q", path, text)
			}
		}
		if strings.Contains(body, "action=\"/actions/") || strings.Contains(body, "SENSITIVE_SYNTHETIC") || strings.Contains(body, "retained-helper") || strings.Contains(body, "sql-arn/verify") || strings.Contains(body, "Updates automatically.") {
			t.Error("stale page exposed mutation, sensitive diagnostics or automatic freshness")
		}
	}
	code, raw := request("GET", "/api/status", nil)
	var status struct {
		Confirmed bool   `json:"native_confirmed"`
		Phase     string `json:"phase"`
	}
	if code != 200 || json.Unmarshal(raw, &status) != nil || status.Confirmed || status.Phase != "backup" {
		t.Fatalf("polling falsely confirmed native observation: %d %s", code, raw)
	}
	for _, action := range []string{"cancel", "resume", "start"} {
		code, _ = request("POST", "/actions/"+action, url.Values{"csrf": {strings.Repeat("s", 43)}, "revision": {strconv.FormatInt(saved.Revision, 10)}})
		if code != 503 {
			t.Errorf("unconfirmed %s action not refused: %d", action, code)
		}
	}
	current, _ := store.Read(ctx)
	if current.Revision != saved.Revision || current.Operation.Cancel || current.AdmissionOpen || !current.Operation.Hold {
		t.Fatal("failed native observation changed operation, admission or hold")
	}
}
func TestIndependentHTTPBoundsNativeInspectionBeforeRenderingSavedGuide(t *testing.T) {
	store, _ := localStore(t)
	page := HTTP{Controller: Controller{Store: store}, Reconcile: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	started := time.Now()
	w := httptest.NewRecorder()
	page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/guide", nil), Actor{ID: 1})
	if elapsed := time.Since(started); elapsed > 5*time.Second || w.Code != 200 || !strings.Contains(w.Body.String(), "Native update status is unconfirmed.") {
		t.Fatalf("native delay exhausted independent status: %s status=%d", elapsed, w.Code)
	}
}
