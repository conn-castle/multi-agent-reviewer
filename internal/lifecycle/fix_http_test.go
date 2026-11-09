package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

// The auth boundary uses the real session store and shared HTTP wrapper. Native
// catalog/preparation behavior is exercised separately by the internal tests.
func forwardAuthFixture(t *testing.T) (Store, Controller, State, Candidate) {
	t.Helper()
	store, _ := localStore(t)
	ctx := context.Background()
	st, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old := fixtureCandidate()
	fix := fixtureCandidate()
	fix.Bundle.Version = "v1.2.4"
	fix.ReleaseBytes, err = json.Marshal(fix.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(fix.ReleaseBytes)
	fix.Compatibility.ReleaseSHA = hex.EncodeToString(sum[:])
	fix.Compatibility.BundleID = fix.Bundle.ID()
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	next := st
	next.AdmissionOpen, next.WritersOpen = false, false
	id := strings.Repeat("e", 64)
	next.Operation = &Operation{ID: id, Phase: "plan_failed", Hold: true, Source: st.Binding, Target: old.Pinned(), Attempt: 1, Execution: "old", PreviousAdmission: true, PreviousWriters: true, BaselineKey: "sql", Native: map[string]string{}, Backup: &Backup{Operation: id, Account: st.Binding.Account, Region: st.Binding.Region, Created: now, Expires: now.AddDate(0, 0, 60), Hold: true, Complete: true, SourceKey: "source", BaselineKey: "sql", CredentialKey: "efs", ConfigurationKey: "config", InventoryKey: "inventory", QueueWatermark: "queue", Qualification: strings.Repeat("d", 64), Resources: []BackupResource{{Kind: "aurora", Source: "cluster", Copy: "snapshot", Status: "available"}, {Kind: "dynamodb", Source: "table", Copy: "backup", Status: "AVAILABLE"}, {Kind: "efs", Source: "filesystem", Copy: "efs-copy", Status: "COMPLETED"}, {Kind: "s3", Source: "bucket", Copy: "s3-copy", Status: "COMPLETED"}}}}
	if err = store.Save(ctx, st, next); err != nil {
		t.Fatal(err)
	}
	st, err = store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{"old": {ExecutionArn: aws.String("old"), Status: "FAILED", Input: aws.String(`{"operation":"` + id + `"}`)}}}
	c := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:lifecycle", CheckSource: func(context.Context, Binding) error { return nil }, CheckFixNative: func(context.Context, *Operation) (bool, error) { return true, nil }, FixTarget: func(context.Context, State) (Candidate, error) { return fix, nil }}
	return store, c, st, fix
}

func TestForwardFixOwnerHTTPUsesSharedOriginAndCSRFGates(t *testing.T) {
	for _, origin := range []string{"https://lifecycle.test", "https://recovery.test"} {
		t.Run(origin, func(t *testing.T) {
			store, c, st, fix := forwardAuthFixture(t)
			ctx := context.Background()
			authStore := management.DynamoStore{API: store.API.(management.DynamoAPI), Table: store.Table}
			cfg := management.Config{ClientID: "client", ClientSecret: "synthetic", Origin: origin, Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
			token, csrf := strings.Repeat("o", 43), strings.Repeat("s", 43)
			sum := sha256.Sum256([]byte(token))
			if err := authStore.Create(ctx, "session:"+base64.RawURLEncoding.EncodeToString(sum[:]), "value", management.Record{User: cfg.Owner, Generation: cfg.Generation, Grant: "owner", CSRF: csrf, Expires: time.Now().Add(time.Hour).Unix()}); err != nil {
				t.Fatal(err)
			}
			h := management.Handler{Store: authStore, GitHub: management.NewGitHub(), Config: func(context.Context) (management.Config, error) { return cfg, nil }, PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, s management.Record) {
				HTTP{Controller: c}.Serve(w, r, Actor{ID: s.User.ID, CSRF: s.CSRF})
			}}
			form := url.Values{"csrf": {csrf}, "revision": {strconv.FormatInt(st.Revision, 10)}, "readiness": {Readiness(st, fix)}}
			request := func(method, path, requestOrigin string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, origin+path, strings.NewReader(form.Encode()))
				r.AddCookie(&http.Cookie{Name: "__Host-mar-session", Value: token})
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.Header.Set("Origin", requestOrigin)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			if w := request("GET", "/", origin); w.Code != 200 || !strings.Contains(w.Body.String(), "Choose this qualified fix") {
				t.Fatalf("review: %d", w.Code)
			}
			for _, bad := range []string{"origin", "csrf", "stale"} {
				requestOrigin := origin
				want := 403
				switch bad {
				case "origin":
					requestOrigin = "https://foreign.test"
				case "csrf":
					form.Set("csrf", "bad")
				case "stale":
					form.Set("readiness", "stale")
					want = 409
				}
				if w := request("POST", "/actions/accept-fix", requestOrigin); w.Code != want {
					t.Fatalf("%s: %d %s", bad, w.Code, w.Body.String())
				}
				form.Set("csrf", csrf)
				form.Set("readiness", Readiness(st, fix))
			}
			if w := request("POST", "/actions/accept-fix", origin); w.Code != 303 {
				t.Fatalf("owner accept: %d %s", w.Code, w.Body.String())
			}
			if w := request("POST", "/actions/accept-fix", origin); w.Code != 409 {
				t.Fatalf("duplicate: %d", w.Code)
			}
		})
	}
}
