//go:build browserfixture

package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sf "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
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
	target.Compatibility.Notes = "Synthetic fixture release notes."
	slowStart, unconfirmed, unavailable := false, false, false
	statusStall := ""
	page := HTTP{Controller: controller, Reconcile: func(context.Context) error {
		if unconfirmed {
			return errors.New("synthetic observation unavailable")
		}
		return nil
	}, Target: func(context.Context) (Candidate, error) {
		if unavailable {
			return Candidate{}, errors.New("no qualified release available")
		}
		return target, nil
	}}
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
		if r.URL.Path == "/api/status" && statusStall != "" {
			mode := statusStall
			statusStall = ""
			mu.Unlock() // A stalled response must not block stop or later polls.
			if mode == "body" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"native_confirmed":`))
				w.(http.Flusher).Flush()
			}
			// Never finish headers/body on its own; the client deadline or
			// owned fixture shutdown must release this real HTTP request.
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		}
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
			case "stall-status-headers", "stall-status-body":
				statusStall = strings.TrimPrefix(r.URL.Path, "/__fixture__/stall-status-")
				w.WriteHeader(204)
			case "slow-start":
				slowStart = true
				w.WriteHeader(204)
			case "unconfirmed":
				unconfirmed = true
				w.WriteHeader(204)
			case "unavailable":
				unavailable = true
				w.WriteHeader(204)
			case "progress", "download-retry":
				st := mustRead(t, store)
				if st.Operation == nil || st.Operation.Phase != "prepare" {
					http.Error(w, "not preparing", 409)
					return
				}
				st.Operation.Native["prepare-index"] = "1"
				if strings.HasSuffix(r.URL.Path, "download-retry") {
					st.Operation.Subphase = "Download interrupted. Retrying automatically."
				}
				if e := store.Save(ctx, mustRead(t, store), st); e != nil {
					t.Fatal(e)
				}
				w.WriteHeader(204)

			case "backup-history", "backup-credentials", "backup-inventory", "backup-settings", "backup-copies", "backup-copy-ready", "verify-progress", "verify-health":
				st := mustRead(t, store)
				stage := strings.TrimPrefix(r.URL.Path, "/__fixture__/")
				phase := "backup"
				if strings.HasPrefix(stage, "verify-") {
					phase = "verify"
				}
				if st.Operation == nil || st.Operation.Phase != phase {
					http.Error(w, "wrong progress phase", 409)
					return
				}
				o := st.Operation
				switch stage {
				case "backup-history":
					m := NewBackup(*o, []BackupResource{
						{Kind: "aurora", Source: "cluster", Copy: "snapshot", Status: "COPYING"},
						{Kind: "dynamodb", Source: "table", Copy: "table-copy", Status: "COPYING"},
						{Kind: "efs", Source: "filesystem", Copy: "filesystem-copy", Status: "COPYING"},
						{Kind: "s3", Source: "bucket", Copy: "bucket-copy", Status: "COPYING"},
						{Kind: "s3", Source: "old-bucket", Copy: "old-copy", Status: "COMPLETED", Superseded: true},
					}, time.Now().UTC())
					m.SourceKey, m.QueueWatermark = "fixture-source", "fixture-queue"
					o.Backup = &m
				case "backup-credentials":
					o.BaselineKey, o.Backup.BaselineKey = "fixture-history", "fixture-history"
				case "backup-inventory":
					o.Native["efs-baseline"], o.Backup.CredentialKey = "fixture-efs", "fixture-efs"
				case "backup-settings":
					o.Backup.InventoryKey = "fixture-inventory"
				case "backup-copies":
					o.Backup.ConfigurationKey = "fixture-settings"
					o.Backup.Resources[0].Status = "available"
				case "backup-copy-ready":
					o.Backup.Resources[1].Status = "AVAILABLE"
				case "verify-progress":
					o.Native["verified-sql"], o.Native["verified-efs"] = "fixture-history-check", "fixture-efs-check"
					o.Native["verified-configuration"], o.Native["verified-unrelated"] = "false", "true"
				case "verify-health":
					o.Native["verified-storage"], o.Native["verified-fixture"] = "fixture-storage-check", "fixture-review-check"
					o.Native["verified-configuration"] = "true"
				}
				raw, err := json.Marshal(st)
				if err != nil {
					t.Fatal(err)
				}
				// Deliberately leave phase, revision and admission attributes
				// unchanged: the browser must react to actual projected facts.
				_, err = api.UpdateItem(ctx, &dynamodb.UpdateItemInput{
					TableName: aws.String(store.Table), Key: maintenance.Key(maintenance.Control),
					UpdateExpression: aws.String("SET #data = :data"), ConditionExpression: aws.String("revision = :revision"),
					ExpressionAttributeNames:  map[string]string{"#data": "data"},
					ExpressionAttributeValues: map[string]dtypes.AttributeValue{":data": maintenance.S(string(raw)), ":revision": maintenance.N(st.Revision)},
				})
				if err != nil {
					t.Fatal(err)
				}
				w.WriteHeader(204)
			case "reset":
				slowStart, unconfirmed, unavailable = false, false, false
				statusStall = ""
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
		if slowStart && r.Method == "POST" && r.URL.Path == "/actions/start" {
			slowStart = false
			time.Sleep(3 * time.Second)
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
