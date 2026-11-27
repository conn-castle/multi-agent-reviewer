package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type historyFixture struct {
	// finalized lists runs with history that is not on the returned page.
	finalized map[string]bool
	records   []postgres.Record
	queries   []postgres.HistoryQuery
	err       error
	afterList func()
}

func (s *historyFixture) List(_ context.Context, q postgres.HistoryQuery) ([]postgres.Record, error) {
	s.queries = append(s.queries, q)
	if s.afterList != nil {
		s.afterList()
	}
	return s.records, s.err
}

// Recorded reports the fixture's records and any extra finalized run IDs.
func (s *historyFixture) Recorded(_ context.Context, runIDs []string) (map[string]bool, error) {
	if s.err != nil {
		return nil, s.err
	}
	recorded := map[string]bool{}
	for _, id := range runIDs {
		for _, rec := range s.records {
			if rec.Run.RunID == id {
				recorded[id] = true
			}
		}
		if s.finalized[id] {
			recorded[id] = true
		}
	}
	return recorded, nil
}

type pullsFixture struct {
	calls, current int
	// state is the pull request's GitHub state; empty means open.
	state string
	err   error
	mu    sync.Mutex
}

func (p *pullsFixture) Get(_ context.Context, repo string, number int) (PullRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return PullRequest{}, p.err
	}
	state := p.state
	if state == "" {
		state = "open"
	}
	return PullRequest{Number: number, Repo: repo, Title: "Fix session expiry", Author: "contributor", Head: "fix/session", State: state}, nil
}
func (p *pullsFixture) Current(ctx context.Context, repo string, number int) (PullRequest, error) {
	p.mu.Lock()
	p.current++
	p.mu.Unlock()
	return p.Get(ctx, repo, number)
}
func (p *pullsFixture) List(_ context.Context, repo string) ([]PullRequest, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return []PullRequest{{Number: 7, Repo: repo, Title: "Fix session expiry", Author: "contributor", Head: "fix/session", State: "open"}}, nil
}

type reviewCloud struct {
	starts     []sfn.StartExecutionInput
	executions map[string]*sfn.DescribeExecutionOutput
	loseStart  bool
}

func (c *reviewCloud) ListExecutions(_ context.Context, _ *sfn.ListExecutionsInput, _ ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	return &sfn.ListExecutionsOutput{}, nil
}
func (c *reviewCloud) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if e := c.executions[*in.ExecutionArn]; e != nil {
		return e, nil
	}
	return nil, &types.ExecutionDoesNotExist{}
}
func (c *reviewCloud) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	c.starts = append(c.starts, *in)
	arn := strings.Replace(*in.StateMachineArn, ":stateMachine:", ":execution:", 1) + ":" + *in.Name
	if c.executions == nil {
		c.executions = map[string]*sfn.DescribeExecutionOutput{}
	}
	_, exists := c.executions[arn]
	c.executions[arn] = &sfn.DescribeExecutionOutput{ExecutionArn: &arn, Input: in.Input, Status: types.ExecutionStatusRunning, StartDate: aws.Time(time.Now())}
	if c.loseStart {
		return nil, errors.New("response lost after successful start")
	}
	if exists {
		return nil, &types.ExecutionAlreadyExists{}
	}
	return &sfn.StartExecutionOutput{ExecutionArn: &arn}, nil
}

func reviewsFixture(t *testing.T) (*fixture, *historyFixture, *reviewCloud, *pullsFixture, *http.Cookie, string) {
	f, _, cookie, token := workspaceFixture(t)
	history := &historyFixture{}
	cloud := &reviewCloud{}
	pulls := &pullsFixture{}
	f.h.Reviews = &ReviewService{History: history, Executions: cloud, Pulls: pulls, Machine: "arn:aws:states:us-east-1:123456789012:stateMachine:Reviews", Bucket: "mar-artifacts", Outputs: func(context.Context) (hosted.Outputs, error) { return hosted.Outputs{}, nil }}
	return f, history, cloud, pulls, cookie, token
}

func TestWorkspaceReviewPagesUseCurrentRepositoryScopeAndBoundCursorsToFilters(t *testing.T) {
	f, history, _, _, cookie, _ := reviewsFixture(t)
	for i := 0; i < 26; i++ {
		history.records = append(history.records, postgres.Record{Run: postgres.RunRow{RunID: fmt.Sprintf("%016x", i+1), RepositoryOwner: "acme", RepositoryName: "widget", RepositoryID: 42, PullRequest: 7, PreparedAt: f.now.Add(-time.Duration(i) * time.Minute)}})
	}
	if response := f.request("GET", "/api/workspace/reviews?period=all", nil); response.Code != 401 {
		t.Fatal("unsigned history accepted")
	}
	response := f.request("GET", "/api/workspace/reviews?period=all", nil, cookie)
	if response.Code != 200 {
		t.Fatalf("history: %d %s", response.Code, response.Body)
	}
	var page struct {
		Reviews []reviewSummary `json:"reviews"`
		Next    string          `json:"nextCursor"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Reviews) != 25 || page.Next == "" || len(history.queries) != 1 || len(history.queries[0].Repositories) != 1 || history.queries[0].Repositories[0] != 42 {
		t.Fatalf("history pagination/scope: %+v %+v", page, history.queries)
	}
	query := url.Values{"period": {"all"}, "cursor": {page.Next}}
	history.records = nil
	if response = f.request("GET", "/api/workspace/reviews?"+query.Encode(), nil, cookie); response.Code != 200 {
		t.Fatal("valid history cursor refused")
	}
	if history.queries[1].BeforeID != fmt.Sprintf("%016x", 25) || !history.queries[1].Before.Equal(f.now.Add(-24*time.Minute)) {
		t.Fatal("history cursor lost its stable sort position")
	}
	query.Set("search", "changed")
	if response = f.request("GET", "/api/workspace/reviews?"+query.Encode(), nil, cookie); response.Code != 400 {
		t.Fatal("cursor reused under another filter")
	}
	history.err = errors.New("database unavailable")
	if response = f.request("GET", "/api/workspace/reviews?period=all", nil, cookie); response.Code != 503 || !strings.Contains(response.Body.String(), "Retry shortly") {
		t.Fatalf("history outage presented as empty success: %d %s", response.Code, response.Body)
	}
}

func TestWorkspaceFindingsCountTimeoutLogsAnError(t *testing.T) {
	f, history, _, _, cookie, _ := reviewsFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	history.records = []postgres.Record{{Run: postgres.RunRow{
		RunID: "0000000000000001", RepositoryOwner: "acme", RepositoryName: "widget", RepositoryID: 42, PullRequest: 7, PreparedAt: f.now,
	}}}
	history.afterList = cancel
	req := httptest.NewRequestWithContext(ctx, "GET", f.config.Origin+"/api/workspace/reviews?period=all", nil)
	req.AddCookie(cookie)
	response := httptest.NewRecorder()
	logs := captureLogs(t)
	f.h.ServeHTTP(response, req)
	const reason = "review_findings_count_timed_out"
	if response.Code != 503 || !strings.Contains(response.Body.String(), reason) {
		t.Fatalf("response = %d %s", response.Code, response.Body)
	}
	assertFields(t, logs.find("management_operation_failed", reason), map[string]any{"level": "ERROR", "response_status": 503, "transport": "cancelled"})
}

func TestWorkspaceHistoryDistinguishesResumeFromOtherReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		stopped    bool
	}{
		{name: "history page", path: "/api/workspace/reviews?period=all"},
		{name: "review detail", path: "/api/workspace/reviews/0000000000000001"},
		{name: "stopped workflow", stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			f, history, cloud, _, cookie, _ := reviewsFixture(t)
			if tc.stopped {
				// A finished workflow reads its completed history before showing
				// execution state, so a resume there must also stay loading.
				settings, err := reviewsettings.Empty().Resolve(42)
				if err != nil {
					t.Fatal(err)
				}
				input, err := hosted.NewExecutionInput(hosted.StartOptions{Settings: &settings, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-artifacts"})
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(input)
				arn := strings.Replace(f.h.Reviews.Machine, ":stateMachine:", ":execution:", 1) + ":" + input.RunID
				cloud.executions = map[string]*sfn.DescribeExecutionOutput{arn: {Input: aws.String(string(raw)), ExecutionArn: &arn, Status: types.ExecutionStatusSucceeded, StartDate: &f.now}}
				path = "/api/workspace/reviews/" + input.RunID + "?execution=" + url.QueryEscape(arn)
			}
			logs := captureLogs(t)
			history.err = fmt.Errorf("history read: %w", &rdsdatatypes.DatabaseResumingException{})
			response := f.request("GET", path, nil, cookie)
			if response.Code != 503 || response.Header().Get("Retry-After") != "5" || !strings.Contains(response.Body.String(), `"error":"review_history_loading"`) || strings.Contains(response.Body.String(), "Aurora") {
				t.Fatalf("resume was not a retryable loading response: %d %s", response.Code, response.Body)
			}
			// Each failed read is logged once, with its reason; resumes keep the
			// existing ERROR policy (ISSUES.md history-resume-log-severity).
			assertFields(t, logs.find("management_operation_failed", ""), map[string]any{
				"level": "ERROR", "response_status": 503, "reason": "review_history_loading",
			})
			logs.buf.Reset()
			history.err = errors.New("permission denied")
			response = f.request("GET", path, nil, cookie)
			if response.Code != 503 || response.Header().Get("Retry-After") != "" || !strings.Contains(response.Body.String(), `"error":"review_history_unavailable"`) {
				t.Fatalf("persistent failure was presented as resuming: %d %s", response.Code, response.Body)
			}
			assertFields(t, logs.find("management_operation_failed", ""), map[string]any{
				"level": "ERROR", "response_status": 503, "reason": "review_history_unavailable",
			})
		})
	}
}

func TestWorkspacePullsAndReviewDetailsRejectRepositoriesOutsideCurrentInstallation(t *testing.T) {
	f, _, cloud, pulls, cookie, _ := reviewsFixture(t)
	if response := f.request("GET", "/api/workspace/pulls?repository=acme/private", nil, cookie); response.Code != 403 || pulls.calls != 0 {
		t.Fatal("pull picker escaped repository authorization")
	}
	settings, err := reviewsettings.Empty().Resolve(43)
	if err != nil {
		t.Fatal(err)
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Settings: &settings, Repository: "acme/private", PullNumber: 7, Bucket: "mar-artifacts"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(input)
	arn := strings.Replace(f.h.Reviews.Machine, ":stateMachine:", ":execution:", 1) + ":" + input.RunID
	cloud.executions = map[string]*sfn.DescribeExecutionOutput{arn: {Input: aws.String(string(raw)), ExecutionArn: &arn, Status: types.ExecutionStatusRunning, StartDate: &f.now}}
	if response := f.request("GET", "/api/workspace/reviews/"+input.RunID, nil, cookie); response.Code != 404 {
		t.Fatalf("review detail escaped repository authorization: %d %s", response.Code, response.Body)
	}
	other := "arn:aws:states:us-east-1:123456789012:execution:Unrelated:execution"
	if response := f.request("GET", "/api/workspace/reviews/"+input.RunID+"?execution="+url.QueryEscape(other), nil, cookie); response.Code != 404 {
		t.Fatal("detail escaped configured workflow")
	}
}

func TestWorkspaceManualStartRetriesExactFrozenRequestAfterLostResponse(t *testing.T) {
	f, _, cloud, _, cookie, token := reviewsFixture(t)
	allowFixtureReviewStarts(&f.h)
	settings, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Settings: &settings, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-artifacts"})
	if err != nil {
		t.Fatal(err)
	}
	input.LifecycleEpoch = startFixtureEpoch
	raw, _ := json.Marshal(input)
	requestID := "12345678-1234-4234-8234-123456789abc"
	pk := "review-start:" + strconv.FormatInt(f.config.Owner.ID, 10)
	if err := f.store.Create(context.Background(), pk, requestID, Record{ReviewStart: &ReviewStart{RepositoryID: 42, Repository: "acme/widget", Pull: 7, Input: string(raw), Machine: f.h.Reviews.Machine, Created: f.now}}); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"csrf": {token}, "request": {requestID}, "repository": {"acme/widget"}, "pull": {"7"}}
	cloud.loseStart = true
	if response := f.request("POST", "/api/workspace/reviews/start", form, cookie); response.Code != 503 {
		t.Fatal("lost start response claimed success")
	}
	cloud.loseStart = false
	if response := f.request("POST", "/api/workspace/reviews/start", form, cookie); response.Code != 200 {
		t.Fatalf("retry: %d %s", response.Code, response.Body)
	}
	if len(cloud.starts) != 1 || len(cloud.executions) != 1 {
		t.Fatal("retry created a different execution")
	}
	form.Set("pull", "8")
	if response := f.request("POST", "/api/workspace/reviews/start", form, cookie); response.Code != 409 || len(cloud.starts) != 1 {
		t.Fatal("idempotency token was rebound to another pull request")
	}
	form.Set("pull", "7")
	form.Set("csrf", "invalid")
	if response := f.request("POST", "/api/workspace/reviews/start", form, cookie); response.Code != 403 || len(cloud.starts) != 1 {
		t.Fatal("manual start bypassed CSRF")
	}
}

func TestProviderDisconnectAndReconnectCannotBothReplaceSameConnection(t *testing.T) {
	f, cloud := connectionFixture(t)
	c := f.h.Connections
	ctx := context.Background()
	if err := c.Start(ctx, "", f.now); err != nil {
		t.Fatal(err)
	}
	old := currentAttempt(t, f)
	cloud.states[old.arn()] = types.ExecutionStatusSucceeded
	publishConnectionResult(t, c, old)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				err = c.Disconnect(ctx, old.ID, f.now)
			} else {
				err = c.Start(ctx, old.ID, f.now)
			}
			if err != nil && !errors.Is(err, errAttemptStale) {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if len(cloud.starts) != 2 {
		t.Fatalf("disconnect/reconnect race launched %d tasks", len(cloud.starts))
	}
	current := currentAttempt(t, f)
	if current.ID == old.ID {
		t.Fatal("connection operation was not recorded")
	}
	if current.Operation == "disconnect" {
		view, err := c.status(ctx, Record{Connection: &current}, f.now)
		if err != nil || view.Start || view.Connected {
			t.Fatal("pending disconnect offered a new login")
		}
	}
}

func TestProviderDisconnectRequiresDurableRemovalReceipt(t *testing.T) {
	f, cloud := connectionFixture(t)
	c, ctx := f.h.Connections, context.Background()
	if err := c.Start(ctx, "", f.now); err != nil {
		t.Fatal(err)
	}
	connected := currentAttempt(t, f)
	cloud.states[connected.arn()] = types.ExecutionStatusSucceeded
	publishConnectionResult(t, c, connected)
	if err := c.Disconnect(ctx, connected.ID, f.now); err != nil {
		t.Fatal(err)
	}
	removal := currentAttempt(t, f)
	cloud.states[removal.arn()] = types.ExecutionStatusSucceeded
	view, err := c.status(ctx, Record{Connection: &removal}, f.now)
	if err != nil || view.State != "Disconnect not confirmed" || view.Start || view.Connected || !view.Disconnect {
		t.Fatalf("task success without removal receipt: %+v %v", view, err)
	}
}

func TestProviderDisconnectRetryRepeatsFailedCleanupBeforeStartingRemoval(t *testing.T) {
	f, cloud := connectionFixture(t)
	c, ctx := f.h.Connections, context.Background()
	if err := c.Start(ctx, "", f.now); err != nil {
		t.Fatal(err)
	}
	connected := currentAttempt(t, f)
	cloud.states[connected.arn()] = types.ExecutionStatusSucceeded
	publishConnectionResult(t, c, connected)
	checkpoint := connected.request().CheckpointParameter
	cloud.values[checkpoint] = "approval material"
	starts := len(cloud.starts)
	// The disconnect record wins, then deleting the old approval material fails.
	cloud.failCleanup = true
	if err := c.Disconnect(ctx, connected.ID, f.now); err == nil {
		t.Fatal("failed cleanup was reported as success")
	}
	removal := currentAttempt(t, f)
	if removal.Operation != "disconnect" || len(cloud.starts) != starts {
		t.Fatalf("removal started before cleanup succeeded: %+v starts=%d", removal, len(cloud.starts)-starts)
	}
	view, err := c.status(ctx, Record{Connection: &removal}, f.now)
	if err != nil || !view.Resume || !view.Disconnect {
		t.Fatalf("retry was not offered: %+v %v", view, err)
	}
	// The retry repeats the cleanup, then starts the same removal task.
	cloud.failCleanup = false
	if err := c.Disconnect(ctx, removal.ID, f.now); err != nil {
		t.Fatal(err)
	}
	if _, ok := cloud.values[checkpoint]; ok {
		t.Fatal("retried disconnect left the old approval material")
	}
	if _, ok := cloud.values[connected.ResultParameter]; ok {
		t.Fatal("retried disconnect left the old connection receipt")
	}
	if len(cloud.starts) != starts+1 || *cloud.starts[len(cloud.starts)-1].Name != removal.ID {
		t.Fatal("retry did not start the original removal task")
	}
}
