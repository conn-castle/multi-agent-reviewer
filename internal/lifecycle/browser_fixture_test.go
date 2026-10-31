//go:build browserfixture

package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sf "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

type browserTasks struct{}

func (browserTasks) Prepare(context.Context, *Operation) (bool, error) { return true, nil }

func (browserTasks) Drain(context.Context, State) (bool, error) { return true, nil }
func (browserTasks) Backup(_ context.Context, o *Operation) (bool, error) {
	resources := []BackupResource{}
	for kind, status := range map[string]string{"aurora": "available", "dynamodb": "AVAILABLE", "efs": "COMPLETED", "s3": "COMPLETED"} {
		resources = append(resources, BackupResource{Kind: kind, Status: status, Source: kind, Copy: "synthetic-fixture-copy"})
	}
	m := NewBackup(*o, resources, time.Now().UTC())
	m.ID = o.ID
	m.ConfigurationKey = "fixture-config"
	m.InventoryKey = "fixture-inventory"
	m.QueueWatermark = "fixture-watermark"
	m.Complete = true
	m.SourceKey = "fixture-source"
	m.BaselineKey = "fixture-sql"
	m.CredentialKey = "fixture-credentials"
	o.Backup = &m
	return true, nil
}
func (browserTasks) Plan(_ context.Context, o *Operation) (bool, error) {
	o.PlanHash = "fixture-inspected-plan"
	return true, nil
}
func (browserTasks) Apply(_ context.Context, o *Operation) (bool, error) {
	if !o.ApplyStarted {
		o.ApplyStarted = true
		return false, nil
	}
	return true, nil
}
func (browserTasks) Verify(_ context.Context, o *Operation) (bool, error) {
	o.VerificationKey = "fixture-preservation-receipt"
	return true, nil
}
func (browserTasks) Reconcile(context.Context, *Operation) (bool, error) { return true, nil }

// This owned loopback server is stopped and joined by the browser harness.
// It uses real auth, CSRF, store transactions, controller, worker and templates;
// native phase effects alone are synthetic and grant no live release evidence.
func TestLifecycleBrowserServer(t *testing.T) {
	if os.Getenv("MAR_LIFECYCLE_BROWSER_SERVER") != "1" {
		t.Skip("bounded browser fixture is opt-in")
	}
	store, api := localStore(t)
	ctx := context.Background()
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	fixtureSource := mustRead(t, store).Binding
	controller := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle", CheckSource: func(_ context.Context, source Binding) error {
		if fingerprint(source) != fingerprint(fixtureSource) {
			return ErrStale
		}
		return nil
	}}
	target := fixtureCandidate()
	page := HTTP{Controller: controller, Target: func(context.Context) (Candidate, error) { return target, nil }}
	auth := management.DynamoStore{API: api, Table: store.Table}
	config := management.Config{ClientID: "fixture-client", ClientSecret: "synthetic-client-secret", Origin: "https://lifecycle.test", Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	for _, id := range []int64{1, 9} {
		token := strings.Repeat(strconv.FormatInt(id, 10), 43)
		sum := sha256.Sum256([]byte(token))
		grant := "owner"
		user := config.Owner
		if id != 1 {
			user = management.User{ID: id, Login: "admin", Type: "User"}
			grant = strings.Repeat("a", 43)
			if e := auth.Create(ctx, "grants:"+config.Generation, strconv.FormatInt(id, 10), management.Record{User: user, Grant: grant}); e != nil {
				t.Fatal(e)
			}
		}
		if e := auth.Create(ctx, "session:"+base64.RawURLEncoding.EncodeToString(sum[:]), "value", management.Record{User: user, Generation: config.Generation, Grant: grant, CSRF: strings.Repeat("s", 43), Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
			t.Fatal(e)
		}
	}
	handler := management.Handler{Store: auth, GitHub: management.NewGitHub(), Config: func(context.Context) (management.Config, error) { return config, nil }, Onboarding: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !githubonboarding.ServeSetupStyle(w, r) {
			http.NotFound(w, r)
		}
	}), PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, s management.Record) {
		page.Serve(w, r, Actor{ID: s.User.ID, Login: s.User.Login, CSRF: s.CSRF})
	}}
	var mu sync.Mutex
	stop := make(chan struct{})
	var once sync.Once
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/__fixture__/") {
			switch strings.TrimPrefix(r.URL.Path, "/__fixture__/") {
			case "stop":
				once.Do(func() { close(stop) })
				w.WriteHeader(204)
			case "owner", "admin":
				id := "1"
				if strings.HasSuffix(r.URL.Path, "admin") {
					id = "9"
				}
				http.SetCookie(w, &http.Cookie{Name: "__Host-mar-session", Value: strings.Repeat(id, 43), Path: "/", Secure: true, HttpOnly: true})
				http.Redirect(w, r, "/", 303)
			case "reset":
				st, e := store.Read(ctx)
				if e != nil {
					t.Fatal(e)
				}
				st.Operation = nil
				st.Binding.Installed = strings.Repeat("c", 64)
				st.Binding.Version = "v1.0.0"
				st.AdmissionOpen = true
				st.WritersOpen = true
				if e = store.Save(ctx, mustRead(t, store), st); e != nil {
					t.Fatal(e)
				}
				w.WriteHeader(204)
			case "tick":
				st := mustRead(t, store)
				if st.Operation == nil {
					http.Error(w, "no operation", 409)
					return
				}
				result, e := (Worker{Controller: controller, Tasks: browserTasks{}}).Tick(ctx, Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution})
				if e != nil {
					http.Error(w, e.Error(), 500)
					return
				}
				if result.Done || result.Failed {
					native.executions[st.Operation.Execution].Status = sf.ExecutionStatusSucceeded
				}
				w.WriteHeader(204)
			case "fail":
				st := mustRead(t, store)
				if e := (&AWS{Store: store}).Failure(ctx, Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); e != nil {
					t.Fatal(e)
				}
				native.executions[st.Operation.Execution].Status = sf.ExecutionStatusFailed
				w.WriteHeader(204)
			case "intent":
				st := mustRead(t, store)
				if e := store.Accept(ctx, Intent{RepositoryID: 10, Repository: "owner/repo", Pull: 4, InstallationID: st.Binding.InstallationID, Delivery: fmt.Sprint(time.Now().UnixNano()), Kind: "automatic"}); e != nil {
					t.Fatal(e)
				}
				w.WriteHeader(204)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Header.Get("Origin") == server.URL {
			r.Header.Set("Origin", config.Origin)
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	fmt.Println("LIFECYCLE_BROWSER_URL=" + server.URL)
	select {
	case <-stop:
	case <-time.After(3 * time.Minute):
		t.Error("browser fixture did not stop within bound")
	}
}
func mustRead(t *testing.T, s Store) State {
	t.Helper()
	st, e := s.Read(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return st
}
