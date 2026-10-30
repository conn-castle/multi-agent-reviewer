package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestIndependentPageUsesSharedOwnerSessionOriginAndCSRFBoundary(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	page := HTTP{Controller: c, Target: func(context.Context) (Candidate, error) { return target, nil }}
	authStore := management.DynamoStore{API: api, Table: store.Table}
	config := management.Config{ClientID: "client", ClientSecret: "secret", Origin: "https://lifecycle.test", Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	handler := management.Handler{Store: authStore, GitHub: management.NewGitHub(), Config: func(context.Context) (management.Config, error) { return config, nil }, PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, s management.Record) {
		page.Serve(w, r, Actor{ID: s.User.ID, Login: s.User.Login, CSRF: s.CSRF})
	}}
	createSession := func(id int64, token string) {
		t.Helper()
		user := management.User{ID: id, Login: "owner", Type: "User"}
		grant := "owner"
		if id != 1 {
			user.Login = "admin"
			grant = strings.Repeat("x", 43)
			if e := authStore.Create(ctx, "grants:"+config.Generation, strconv.FormatInt(id, 10), management.Record{User: user, Grant: grant}); e != nil {
				t.Fatal(e)
			}
		}
		sum := sha256.Sum256([]byte(token))
		if e := authStore.Create(ctx, "session:"+base64.RawURLEncoding.EncodeToString(sum[:]), "value", management.Record{User: user, Generation: config.Generation, Grant: grant, CSRF: strings.Repeat("s", 43), Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
			t.Fatal(e)
		}
	}
	ownerToken, adminToken := strings.Repeat("o", 43), strings.Repeat("a", 43)
	createSession(1, ownerToken)
	createSession(9, adminToken)
	request := func(method, path, token, origin string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://lifecycle.test"+path, strings.NewReader(form.Encode()))
		if method == "POST" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "__Host-mar-session", Value: token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	if w := request("GET", "/", "", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Sign in with GitHub") || strings.Contains(w.Body.String(), "Start update") {
		t.Fatalf("independent sign-in=%d %s", w.Code, w.Body.String())
	}
	if w := request("GET", "/", ownerToken, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Start update") || !strings.Contains(w.Body.String(), "Prepare update") || strings.Count(w.Body.String(), `class="milestones"`) != 1 {
		t.Fatalf("owner page=%d %s", w.Code, w.Body.String())
	}
	if native.starts != 0 {
		t.Fatal("reading status started an update")
	}
	if w := request("GET", "/", adminToken, "", nil); w.Code != 200 || strings.Contains(w.Body.String(), ">Start update</button>") || !strings.Contains(w.Body.String(), "read-only update status") && !strings.Contains(w.Body.String(), "Administrator access permits viewing status") {
		t.Fatalf("admin page=%d %s", w.Code, w.Body.String())
	}
	st, _ := store.Read(ctx)
	form := url.Values{"csrf": {strings.Repeat("s", 43)}, "revision": {strconv.FormatInt(st.Revision, 10)}, "readiness": {Readiness(st, target)}}
	for _, test := range []struct{ token, origin, csrf string }{{ownerToken, "https://other.test", strings.Repeat("s", 43)}, {ownerToken, config.Origin, "bad"}, {adminToken, config.Origin, strings.Repeat("s", 43)}} {
		form.Set("csrf", test.csrf)
		if w := request("POST", "/actions/start", test.token, test.origin, form); w.Code != 403 {
			t.Fatalf("unauthorized action=%d %s", w.Code, w.Body.String())
		}
	}
	if native.starts != 0 {
		t.Fatal("unauthorized action started AWS work")
	}
	form.Set("csrf", strings.Repeat("s", 43))
	form.Set("readiness", "stale")
	if w := request("POST", "/actions/start", ownerToken, config.Origin, form); w.Code != 409 {
		t.Fatalf("stale start=%d", w.Code)
	}
	form.Set("readiness", Readiness(st, target))
	if w := request("POST", "/actions/start", ownerToken, config.Origin, form); w.Code != 303 {
		t.Fatalf("owner start=%d %s", w.Code, w.Body.String())
	}
	if native.starts != 1 {
		t.Fatal("explicit start did not start exactly one execution")
	}
}

func TestUnresolvedRecoveryPagesNeverFetchCatalogAndCompletedStatusIsConsistent(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "apply_failed", ApplyStarted: true, Hold: true, Target: fixtureCandidate().Pinned()}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	calls := 0
	page := HTTP{Controller: Controller{Store: store}, Target: func(context.Context) (Candidate, error) {
		calls++
		return Candidate{}, errors.New("synthetic catalog outage")
	}}
	for _, path := range []string{"/", "/guide", "/api/status"} {
		w := httptest.NewRecorder()
		page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test"+path, nil), Actor{ID: 1})
		if w.Code != 200 {
			t.Fatalf("recovery path %s failed during vendor outage: %d", path, w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("unresolved recovery depends on vendor availability")
	}
	before, _ = store.Read(ctx)
	after = before
	after.Operation.Phase = "complete"
	after.Operation.Hold = false
	after.AdmissionOpen = true
	after.WritersOpen = true
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Update complete.") || strings.Contains(w.Body.String(), "Update unavailable:") {
		t.Fatal("completed status contradicts its verified operation")
	}
}
