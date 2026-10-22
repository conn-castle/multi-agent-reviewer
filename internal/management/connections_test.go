package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func (s *memoryStore) Replace(_ context.Context, pk, sk string, before, after Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("store unavailable")
	}
	old, _ := json.Marshal(s.records[pk+"/"+sk])
	want, _ := json.Marshal(before)
	if string(old) != string(want) {
		return ErrExists
	}
	s.records[pk+"/"+sk] = after
	return nil
}

type connectionCloud struct {
	mu                                 sync.Mutex
	starts                             []*sfn.StartExecutionInput
	states                             map[string]sfntypes.ExecutionStatus
	values                             map[string]string
	failStart, failStatus, failCleanup bool
	writes, deletes                    int
	// startExists answers StartExecution as if an earlier submit had
	// already started the execution.
	startExists    bool
	stoppedAt      *time.Time
	executionError string
}

func (c *connectionCloud) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.starts = append(c.starts, in)
	if c.failStart {
		return nil, errors.New("start response lost")
	}
	if c.startExists {
		return nil, &sfntypes.ExecutionAlreadyExists{}
	}
	arn := strings.Replace(*in.StateMachineArn, ":stateMachine:", ":execution:", 1) + ":" + *in.Name
	if _, ok := c.states[arn]; !ok {
		c.states[arn] = sfntypes.ExecutionStatusRunning
	}
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String(arn)}, nil
}
func (c *connectionCloud) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failStatus {
		return nil, errors.New("AWS unavailable")
	}
	status, ok := c.states[*in.ExecutionArn]
	if !ok {
		return nil, &sfntypes.ExecutionDoesNotExist{}
	}
	return &sfn.DescribeExecutionOutput{Status: status, StopDate: c.stoppedAt, Error: aws.String(c.executionError)}, nil
}
func (c *connectionCloud) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.values[*in.Name]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(v)}}, nil
}
func (c *connectionCloud) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.values[*in.Name] = *in.Value
	return &ssm.PutParameterOutput{}, nil
}
func (c *connectionCloud) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletes++
	if c.failCleanup {
		return nil, errors.New("delete denied")
	}
	delete(c.values, *in.Name)
	return &ssm.DeleteParameterOutput{}, nil
}
func connectionFixture(t *testing.T) (*fixture, *connectionCloud) {
	f := newFixture(t)
	c := &connectionCloud{states: map[string]sfntypes.ExecutionStatus{}, values: map[string]string{}}
	f.h.Connections = &Connections{Store: f.store, Executions: c, Parameters: c, Machine: "arn:aws:states:us-east-1:123456789012:stateMachine:CodexConnection"}
	f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	return f, c
}
func currentAttempt(t *testing.T, f *fixture) ConnectionAttempt {
	t.Helper()
	r, err := f.h.Connections.current(context.Background())
	if err != nil || r.Connection == nil {
		t.Fatalf("missing attempt: %v", err)
	}
	return *r.Connection
}
func publishApproval(t *testing.T, f *fixture, c *connectionCloud, checkpoint authhandoff.Checkpoint) {
	t.Helper()
	a := currentAttempt(t, f)
	env := authhandoff.Envelope{Kind: "checkpoint", Provider: "codex", AttemptID: a.ID, HandoffID: a.HandoffID, Checkpoint: &checkpoint}
	raw, _ := json.Marshal(env)
	c.values[a.request().CheckpointParameter] = string(raw)
}

func TestConnectionHTTPAuthorizationAndLifecycle(t *testing.T) {
	f, c := connectionFixture(t)
	if w := f.request("GET", "/connections/codex", nil); w.Code != 401 {
		t.Fatalf("anonymous GET: %d", w.Code)
	}
	if w := f.request("POST", "/connections/codex", nil); w.Code != 401 {
		t.Fatalf("anonymous POST: %d", w.Code)
	}
	cookie := f.login(t)
	w := f.request("GET", "/connections/codex", nil, cookie)
	token := csrf(t, w)
	if !strings.Contains(w.Body.String(), "Connect Codex") || len(c.starts) != 0 {
		t.Fatal("GET starts task or lacks connect action")
	}
	if w := f.request("POST", "/connections/codex", nil, cookie); w.Code != 403 {
		t.Fatalf("missing CSRF: %d", w.Code)
	}
	r := httptest.NewRequest("POST", f.config.Origin+"/connections/codex", strings.NewReader(url.Values{"csrf": {token}}.Encode()))
	r.AddCookie(cookie)
	r.Header.Set("Origin", "https://attacker.example")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bad := httptest.NewRecorder()
	f.h.ServeHTTP(bad, r)
	if bad.Code != 403 || len(c.starts) != 0 {
		t.Fatal("cross-origin start accepted")
	}
	w = f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	if w.Code != 303 || w.Header().Get("Location") != "/connections/codex" || w.Header().Get("Refresh") != "" {
		t.Fatal("missing post-redirect-get")
	}
	if len(c.starts) != 1 {
		t.Fatal("task not started once")
	}
	req, err := cloudstage.DecodeAuth([]byte(*c.starts[0].Input))
	if err != nil || req.Provider != "codex" || !strings.HasPrefix(req.CheckpointParameter, "/multi-agent-reviewer/auth-handoff/ui-codex/") {
		t.Fatalf("native request invalid: %v", err)
	}
	a := currentAttempt(t, f)
	publishApproval(t, f, c, authhandoff.Checkpoint{Type: "device_code", URL: codexApprovalURL, Code: "ABCD-1234", ResponseShape: "browser-device-approval"})
	for range 2 {
		w = f.request("GET", "/connections/codex", nil, cookie)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "ABCD-1234") || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `data-poll="true"`) || !strings.Contains(w.Body.String(), `http-equiv="refresh" content="2"`) {
			t.Fatal("approval lost or cached")
		}
	}
	w = f.request("POST", "/connections/codex", url.Values{"csrf": {token}, "attempt": {a.ID}}, cookie)
	if w.Code != 303 || len(c.starts) != 1 {
		t.Fatal("active attempt started again")
	}
	c.states[a.arn()] = sfntypes.ExecutionStatusSucceeded
	publishConnectionResult(t, f.h.Connections, a)
	w = f.request("GET", "/connections/codex", nil, cookie)
	if !strings.Contains(w.Body.String(), "<h2>Connected</h2>") || strings.Contains(w.Body.String(), "ABCD-1234") || w.Header().Get("Refresh") != "" {
		t.Fatal("terminal status incorrect")
	}
	// A stale pre-start form must not reconnect after someone completed login.
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	if len(c.starts) != 1 {
		t.Fatal("stale form started a new connection")
	}
	// Config replacement revokes access to provider controls too.
	f.config.Generation = secret()
	if w = f.request("GET", "/connections/codex", nil, cookie); w.Code != 401 {
		t.Fatal("old session retained provider access")
	}
}

func TestConnectionConcurrentStartAndTerminalRetry(t *testing.T) {
	f, c := connectionFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	start := func(expected string) {
		defer wg.Done()
		if err := f.h.Connections.Start(ctx, expected, f.now); err != nil {
			t.Error(err)
		}
	}
	for range 20 {
		wg.Add(1)
		go start("")
	}
	wg.Wait()
	if len(c.starts) != 1 {
		t.Fatalf("concurrent starts: %d", len(c.starts))
	}
	a := currentAttempt(t, f)
	c.states[a.arn()] = sfntypes.ExecutionStatusFailed
	for range 20 {
		wg.Add(1)
		go start(a.ID)
	}
	wg.Wait()
	if len(c.starts) != 2 || *c.starts[0].Name == *c.starts[1].Name {
		t.Fatal("terminal retry duplicated or reused completed name")
	}
}

func TestConnectionUncertainStartResumesSameInput(t *testing.T) {
	f, c := connectionFixture(t)
	ctx := context.Background()
	c.failStart = true
	if err := f.h.Connections.Start(ctx, "", f.now); err == nil {
		t.Fatal("failed start reported success")
	}
	a := currentAttempt(t, f)
	r, _ := f.h.Connections.current(ctx)
	v, err := f.h.Connections.status(ctx, r, f.now)
	if err != nil || !v.Resume || !v.Start {
		t.Fatal("orphaned start cannot resume")
	}
	c.failStart = false
	if err := f.h.Connections.Start(ctx, a.ID, f.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if *c.starts[0].Name != *c.starts[1].Name || *c.starts[0].Input != *c.starts[1].Input {
		t.Fatal("retry changed execution identity/input")
	}
	c.failStatus = true
	if err := f.h.Connections.Start(ctx, a.ID, f.now); err == nil {
		t.Fatal("unknown live state allowed start")
	}
	if len(c.starts) != 2 {
		t.Fatal("status failure started task")
	}
}

func TestConnectionFailedStartHasDirectRecoveryLink(t *testing.T) {
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	cloud.failStart = true
	w := f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	if w.Code != 503 || !strings.Contains(w.Body.String(), `href="/connections/codex"`) {
		t.Fatal("start failure lacks recovery action")
	}
}

func TestRemovedAdministratorCannotReadApprovalOrStart(t *testing.T) {
	f, cloud := connectionFixture(t)
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	if err := f.store.Create(context.Background(), grantsKey(f.config), "20", Record{User: f.user, Grant: secret()}); err != nil {
		t.Fatal(err)
	}
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	_, _ = f.store.Take(context.Background(), grantsKey(f.config), "20")
	if w := f.request("GET", "/connections/codex", nil, cookie); w.Code != 401 {
		t.Fatal("revoked admin can read provider page")
	}
	if w := f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); w.Code != 401 || len(cloud.starts) != 0 {
		t.Fatal("revoked admin can start native login")
	}
}

func TestConnectionRejectsUntrustedApprovalAndStatusNeverDeletesSignInData(t *testing.T) {
	for _, bad := range []authhandoff.Checkpoint{
		{URL: "https://evil.example/", Code: "ABCD", ResponseShape: "browser-device-approval"},
		{URL: codexApprovalURL, Code: "<script>secret</script>", ResponseShape: "browser-device-approval"},
		{URL: codexApprovalURL, Code: "ABCD", ResponseShape: "authorization-code"},
	} {
		f, c := connectionFixture(t)
		ctx := context.Background()
		if err := f.h.Connections.Start(ctx, "", f.now); err != nil {
			t.Fatal(err)
		}
		publishApproval(t, f, c, bad)
		r, _ := f.h.Connections.current(ctx)
		v, err := f.h.Connections.status(ctx, r, f.now)
		if err == nil || v.Code != "" || v.URL != "" {
			t.Fatal("untrusted approval displayed")
		}
	}
	f, c := connectionFixture(t)
	ctx := context.Background()
	_ = f.h.Connections.Start(ctx, "", f.now)
	a := currentAttempt(t, f)
	c.states[a.arn()] = sfntypes.ExecutionStatusSucceeded
	publishConnectionResult(t, f.h.Connections, a)
	c.failCleanup = true
	r, _ := f.h.Connections.current(ctx)
	v, err := f.h.Connections.status(ctx, r, f.now)
	if err != nil || !v.Connected || v.State != "Connected" || v.Refresh || c.deletes != 0 {
		t.Fatalf("read attempted cleanup or lost the saved connection: %+v, %v", v, err)
	}
}

func TestConnectionExpiryAndMissingHistoryAreNotSuccess(t *testing.T) {
	f, c := connectionFixture(t)
	ctx := context.Background()
	_ = f.h.Connections.Start(ctx, "", f.now)
	a := currentAttempt(t, f)
	c.states[a.arn()] = sfntypes.ExecutionStatusTimedOut
	c.stoppedAt = aws.Time(f.now.Add(20 * time.Minute))
	r, _ := f.h.Connections.current(ctx)
	v, err := f.h.Connections.status(ctx, r, f.now.Add(21*time.Minute))
	if err != nil || v.Start {
		t.Fatal("timeout immediately allowed overlapping auth")
	}
	v, err = f.h.Connections.status(ctx, r, f.now.Add(38*time.Minute))
	if err != nil || !v.Start {
		t.Fatal("expired auth cannot retry")
	}
	// A lost start response can be resumed late. Never use pointer creation
	// as evidence that the later native task has had time to terminate.
	c.stoppedAt = aws.Time(f.now.Add(39 * time.Minute))
	v, err = f.h.Connections.status(ctx, r, f.now.Add(40*time.Minute))
	if err != nil || v.Start || !v.Refresh {
		t.Fatal("late execution bypasses cooldown")
	}
	c.stoppedAt = nil
	v, err = f.h.Connections.status(ctx, r, f.now.Add(60*time.Minute))
	if err != nil || v.Start {
		t.Fatal("missing stop timestamp permits retry")
	}
	delete(c.states, a.arn())
	v, err = f.h.Connections.status(ctx, r, f.now.Add(100*24*time.Hour))
	if err != nil || !v.Start || v.State != "Status unavailable" {
		t.Fatal("missing execution not explicit")
	}
}

func TestReleaseInterruptedConnectionPreservesWriterSafetyAndSavedReceipt(t *testing.T) {
	for _, saved := range []bool{false, true} {
		for _, stopped := range []string{"missing", "recent", "safe"} {
			t.Run(fmt.Sprintf("saved=%v/%s", saved, stopped), func(t *testing.T) {
				f, cloud := connectionFixture(t)
				cookie := f.login(t)
				token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
				f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
				a := currentAttempt(t, f)
				cloud.states[a.arn()] = sfntypes.ExecutionStatusAborted
				cloud.executionError = "ReleaseInterrupted"
				now := time.Now()
				f.h.Now = func() time.Time { return now }
				switch stopped {
				case "recent":
					cloud.stoppedAt = aws.Time(now.Add(-16 * time.Minute))
				case "safe":
					cloud.stoppedAt = aws.Time(now.Add(-17 * time.Minute))
				}
				if saved {
					handoff, err := f.h.Connections.handoff(a)
					if err != nil {
						t.Fatal(err)
					}
					if err := handoff.PublishConnected(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				response := f.request("GET", "/connections/codex", nil, cookie)
				body := response.Body.String()
				if response.Code != 200 || !strings.Contains(body, "release interrupted") && !strings.Contains(body, "Release interrupted") {
					t.Fatalf("missing interruption message: %s", body)
				}
				if saved && (!strings.Contains(body, "<h2>Connected</h2>") || !strings.Contains(body, "saved connection is intact")) {
					t.Fatal("saved connection was lost")
				}
				if !saved && !strings.Contains(body, "Release interrupted connection") {
					t.Fatal("aborted connection mislabeled")
				}
				f.request("POST", "/connections/codex", url.Values{"csrf": {token}, "attempt": {a.ID}}, cookie)
				want := 1
				if stopped == "safe" {
					want = 2
				}
				if len(cloud.starts) != want {
					t.Fatalf("retry safety changed: starts=%d want=%d", len(cloud.starts), want)
				}
			})
		}
	}
}
