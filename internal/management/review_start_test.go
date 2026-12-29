package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// memoryArtifacts is an in-memory immutable store with the S3 store's
// create-once and hash-verified read semantics.
type memoryArtifacts struct {
	mu       sync.Mutex
	objects  map[string][]byte
	reads    int
	probes   []string
	probeErr error
}

func (m *memoryArtifacts) HeadBucket(context.Context, string) error { return nil }
func (m *memoryArtifacts) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sum, _ string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if n, hash := artifacts.HashBytes(raw); n != size || hash != sum {
		return artifacts.ErrIntegrity
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	if existing, ok := m.objects[key]; ok {
		if bytes.Equal(existing, raw) {
			return artifacts.ErrAlreadyExists
		}
		return artifacts.ErrConditionalConflict
	}
	m.objects[key] = raw
	return nil
}
func (m *memoryArtifacts) GetVerified(_ context.Context, _, key string, out io.Writer, size int64, sum string) error {
	m.mu.Lock()
	raw, ok := m.objects[key]
	m.reads++
	m.mu.Unlock()
	if !ok {
		return errors.New("object is absent")
	}
	if n, hash := artifacts.HashBytes(raw); n != size || hash != sum {
		return artifacts.ErrIntegrity
	}
	_, err := out.Write(raw)
	return err
}

// ExactObjectExists makes the store probeable, as the S3 store is.
func (m *memoryArtifacts) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probes = append(m.probes, key)
	if m.probeErr != nil {
		return false, m.probeErr
	}
	_, ok := m.objects[key]
	return ok, nil
}
func (m *memoryArtifacts) GetExact(_ context.Context, _, key string, out io.Writer, bound int64) (int64, string, error) {
	m.mu.Lock()
	raw, ok := m.objects[key]
	m.reads++
	m.mu.Unlock()
	if !ok {
		return 0, "", &memoryMissing{}
	}
	if int64(len(raw)) > bound {
		return 0, "", artifacts.ErrSizeLimit
	}
	_, err := out.Write(raw)
	n, sum := artifacts.HashBytes(raw)
	return n, sum, err
}

type memoryMissing struct{}

func (*memoryMissing) Error() string       { return "access denied" }
func (*memoryMissing) HTTPStatusCode() int { return 403 }

const startFixtureEpoch = 7

func allowFixtureReviewStarts(h *Handler) {
	state := lifecycle.State{AdmissionOpen: true, AdmissionEpoch: startFixtureEpoch}
	h.Lifecycle = &lifecycle.AWS{Store: lifecycle.Store{API: lifecycleRead{state: state}, Table: "lifecycle"}}
}

// liveStartFixture lets a new manual start freeze through the real hosted
// encoder, deployment retention and stored-input hydration.
func liveStartFixture(t *testing.T) (*fixture, *reviewCloud, *pullsFixture, *memoryArtifacts, func(string) url.Values, func(url.Values) (int, reviewSummary, string)) {
	t.Helper()
	f, _, cloud, pulls, cookie, token := reviewsFixture(t)
	allowFixtureReviewStarts(&f.h)
	store := &memoryArtifacts{}
	snapshot := deployment.Snapshot{
		SchemaVersion: 1, ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
		Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
		Functions: map[string]deployment.Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
		Workflow:  deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	}
	body, _ := json.Marshal(snapshot)
	f.h.Reviews.Artifacts = store
	f.h.Reviews.Parameters = &connectionCloud{values: map[string]string{deployment.Parameter: string(body)}}
	f.h.Reviews.Outputs = func(context.Context) (hosted.Outputs, error) {
		return hosted.Outputs{StateMachineArn: f.h.Reviews.Machine, Bucket: f.h.Reviews.Bucket, DeploymentParameter: deployment.Parameter}, nil
	}
	connectWorkspaceProviders(t, f)
	form := func(request string) url.Values {
		return url.Values{"csrf": {token}, "request": {request}, "repository": {"acme/widget"}, "pull": {"7"}}
	}
	post := func(values url.Values) (int, reviewSummary, string) {
		response := f.request("POST", "/api/workspace/reviews/start", values, cookie)
		var summary reviewSummary
		_ = json.Unmarshal(response.Body.Bytes(), &summary)
		return response.Code, summary, response.Body.String()
	}
	return f, cloud, pulls, store, form, post
}

func TestWorkspaceStartRequiresLifecycle(t *testing.T) {
	f, cloud, pulls, store, form, post := liveStartFixture(t)
	f.h.Lifecycle = nil
	code, _, body := post(form("22345678-1234-4234-8234-123456789abc"))
	if code != 503 || !strings.Contains(body, "review_start_unconfigured") {
		t.Fatalf("start status=%d body=%s", code, body)
	}
	if len(cloud.starts) != 0 || len(store.objects) != 0 || pulls.current != 0 {
		t.Fatal("start without lifecycle contacted GitHub, wrote artifacts or launched a workflow")
	}
}

func TestWorkspaceNewStartRequiresOpenPullRequestBeforeFreezing(t *testing.T) {
	f, cloud, pulls, store, form, post := liveStartFixture(t)
	pulls.state = "closed"
	request := "22345678-1234-4234-8234-123456789abc"
	if code, _, body := post(form(request)); code != 409 || !strings.Contains(body, "review_pull_closed") {
		t.Fatalf("closed pull request started a review: %d %s", code, body)
	}
	if len(cloud.starts) != 0 || len(store.objects) != 0 {
		t.Fatal("closed pull request froze or started a review")
	}
	if _, err := f.store.Get(context.Background(), "review-start:"+userKey(f.config.Owner.ID), request); !errors.Is(err, ErrMissing) {
		t.Fatalf("closed pull request recorded a start: %v", err)
	}
	// Reopening the same dialog request is now a genuinely new start.
	pulls.state = "open"
	code, summary, body := post(form(request))
	if code != 200 || len(cloud.starts) != 1 || pulls.current != 2 {
		t.Fatalf("open pull request start: %d %s (current checks %d)", code, body, pulls.current)
	}
	var startedInput hosted.ExecutionInput
	if err := json.Unmarshal([]byte(*cloud.starts[0].Input), &startedInput); err != nil || startedInput.LifecycleEpoch != startFixtureEpoch {
		t.Fatalf("start did not freeze lifecycle epoch: %+v %v", startedInput, err)
	}
	if summary.Title != "Fix session expiry" || summary.Author != "contributor" || summary.Branch != "fix/session" {
		t.Fatalf("start discarded verified pull request metadata: %+v", summary)
	}
	if summary.Commit != "" {
		t.Fatalf("start claimed a reviewed commit before the run verified one: %q", summary.Commit)
	}
	if len(summary.Agents) == 0 {
		t.Fatalf("start summary lost its frozen reviewers: %+v", summary)
	}
	// The summary is built from the hash-verified frozen schedule: an
	// unverifiable stored input fails visibly instead of being summarized.
	for key := range store.objects {
		if strings.HasSuffix(key, "/execution-input.json") {
			store.objects[key] = []byte(`{"tampered":true}`)
		}
	}
	if code, _, body := post(form(request)); code != 503 || !strings.Contains(body, "review_start_configuration_unverified") {
		t.Fatalf("unverified frozen configuration was summarized: %d %s", code, body)
	}
}

func TestWorkspaceFrozenStartConfirmsAfterPullClosesOrGitHubFails(t *testing.T) {
	_, cloud, pulls, _, form, post := liveStartFixture(t)
	request := "32345678-1234-4234-8234-123456789abc"
	logs := captureLogs(t)
	cloud.loseStart = true
	if code, _, _ := post(form(request)); code != 503 {
		t.Fatal("lost start response claimed success")
	}
	if !slices.ContainsFunc(logs.all(), func(r map[string]any) bool {
		return r["reason"] == "review_start_unconfirmed" && r["run_id"] == *cloud.starts[0].Name
	}) {
		t.Fatal("failed start was not logged with its run ID")
	}
	cloud.loseStart = false
	frozen := *cloud.starts[0].Input
	// The pull request closes after freezing; then GitHub becomes unavailable.
	pulls.state = "closed"
	code, summary, body := post(form(request))
	if code != 200 || summary.Title != "Fix session expiry" {
		t.Fatalf("frozen retry after close: %d %s", code, body)
	}
	pulls.err = errors.New("GitHub unavailable")
	code, summary, body = post(form(request))
	if code != 200 || !strings.Contains(summary.Title, "title unavailable") {
		t.Fatalf("frozen retry with GitHub unavailable: %d %s", code, body)
	}
	if pulls.current != 1 {
		t.Fatalf("frozen retries rechecked current pull request state %d times", pulls.current)
	}
	for _, start := range cloud.starts {
		if *start.Input != frozen || *start.Name != *cloud.starts[0].Name {
			t.Fatal("retry changed the frozen execution input or name")
		}
	}
	if len(cloud.starts) != 1 {
		t.Fatalf("confirming an existing frozen workflow retried native start: %d", len(cloud.starts))
	}
}

func TestWorkspaceNewStartReportsUnverifiedPullWithoutFreezing(t *testing.T) {
	_, cloud, pulls, store, form, post := liveStartFixture(t)
	pulls.err = errors.New("GitHub unavailable")
	if code, _, body := post(form("42345678-1234-4234-8234-123456789abc")); code != 502 || !strings.Contains(body, "review_pull_unverified") {
		t.Fatalf("unverified pull request: %d %s", code, body)
	}
	if len(cloud.starts) != 0 || len(store.objects) != 0 {
		t.Fatal("unverified pull request froze or started a review")
	}
}

type absentParameters struct {
	Parameters
	gets int
}

func (p *absentParameters) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	p.gets++
	return nil, &ssmtypes.ParameterNotFound{}
}

func TestWorkspaceRefusedPreparationLeavesNoWorkOrWriter(t *testing.T) {
	for name, tc := range map[string]struct {
		reviewers, reads int
		detail           string
	}{
		"missing deployment": {1, 1, "deployment snapshot could not be read: "},
		"over-limit roster":  {reviewsettings.MaxEnabledReviewers + 1, 0, "11 reviewers are enabled, but at most 10"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _, store, form, post := liveStartFixture(t)
			client, native, starts := nativeReentryClient(t, false, false)
			parameter := &absentParameters{}
			f.h.Lifecycle, f.h.Reviews.Executions, f.h.Reviews.Parameters = native, client, parameter
			doc := reviewsettings.Empty()
			reviewer, _ := doc.Defaults.FindInstance("claude")
			doc.Defaults.Instances = make([]reviewsettings.Instance, tc.reviewers)
			for i := range doc.Defaults.Instances {
				reviewer.ID = fmt.Sprintf("claude-%d", i)
				doc.Defaults.Instances[i] = reviewer
			}
			f.h.Settings = &settingsMemory{doc: doc}
			logs := captureLogs(t)
			code, _, body := post(form("62345678-1234-4234-8234-123456789abc"))
			if code != 503 || !strings.Contains(logs.buf.String(), `"detail":"`+tc.detail) {
				t.Fatalf("refusal: %d %s logs=%s", code, body, logs.buf)
			}
			saved := f.recordCount("review-start:")
			writers, err := native.Store.Barrier().Writers(t.Context())
			if parameter.gets != tc.reads || len(store.objects) != 0 || starts.Load() != 0 || saved != 0 || err != nil || len(writers) != 0 {
				t.Fatalf("refused preparation left work: reads=%d objects=%d starts=%d saved=%v writers=%+v %v", parameter.gets, len(store.objects), starts.Load(), saved, writers, err)
			}
		})
	}
}

func connectWorkspaceProviders(t *testing.T, f *fixture) {
	t.Helper()
	cloud := &connectionCloud{states: map[string]sfntypes.ExecutionStatus{}, values: map[string]string{}}
	f.h.Connections = &Connections{
		Store: f.store, Executions: cloud, Parameters: cloud,
		Machine:  "arn:aws:states:us-east-1:123456789012:stateMachine:CodexConnection",
		Machines: map[string]string{},
	}
	for _, provider := range reviewsettings.Providers {
		f.h.Connections.Machines[provider] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + provider
	}
	for _, provider := range reviewsettings.Providers {
		connection := f.h.Connections.forProvider(provider)
		if err := connection.Start(context.Background(), "", f.now); err != nil {
			t.Fatal(err)
		}
		record, err := connection.current(context.Background())
		if err != nil || record.Connection == nil {
			t.Fatal(err)
		}
		cloud.states[record.Connection.arn()] = sfntypes.ExecutionStatusSucceeded
		publishConnectionResult(t, connection, *record.Connection)
	}
	f.h.Licensing = &LicenseConnection{Store: f.store}
	if err := f.store.Create(context.Background(), "licensing", "state", Record{License: &licenseState{Connection: "connected"}}); err != nil {
		t.Fatal(err)
	}
}

func setAccountConnection(t *testing.T, f *fixture, connection string) {
	t.Helper()
	before, err := f.store.Get(context.Background(), "licensing", "state")
	if err != nil || before.License == nil {
		t.Fatal(err)
	}
	state := *before.License
	state.Connection = connection
	after := before
	after.License = &state
	if err := f.store.Replace(context.Background(), "licensing", "state", before, after); err != nil {
		t.Fatal(err)
	}
}

// Simulate a settings edit after provider requirements have been checked.
func trackReviewChecks(h *Handler) (*settingsMemory, *int) {
	store := h.Settings.(*settingsMemory)
	store.loads = 0
	ready, checks := h.Readiness, 0
	h.Readiness = func(ctx context.Context) (InstallationStatus, error) {
		checks++
		return ready(ctx)
	}
	h.Installation = &fakeInstallation{complete: func(context.Context) (bool, string, error) {
		store.doc.Revision++
		return true, "", nil
	}}
	return store, &checks
}

func TestWorkspaceFreezesCheckedRevisionPerAttempt(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		f, cloud, _, artifacts, form, post := liveStartFixture(t)
		if attempts == 2 {
			f.h.Store = &pausedReviewWrites{Store: f.store, reopen: true}
		}
		store, checks := trackReviewChecks(&f.h)
		store.doc.Revision = 10
		code, _, body := post(form("52345678-1234-4234-8234-123456789abc"))
		if code != 200 || len(cloud.starts) != 1 || *checks != attempts || store.loads != attempts {
			t.Fatalf("%d attempts: %d %s checks=%d loads=%d", attempts, code, body, *checks, store.loads)
		}
		input, err := cloudstage.DecodeExecutionInput([]byte(*cloud.starts[0].Input))
		if err == nil {
			err = cloudstage.HydrateExecution(t.Context(), artifacts, &input)
		}
		if err != nil || input.Settings == nil || input.Settings.Revision != 10+int64(attempts-1) {
			t.Fatalf("%d attempts: frozen settings %+v, err=%v", attempts, input.Settings, err)
		}
	}
}

func TestWorkspaceNewStartUsesSnapshotReadinessAndFrozenReplayDoesNot(t *testing.T) {
	f, cloud, _, store, form, post := liveStartFixture(t)
	request := "52345678-1234-4234-8234-123456789abc"
	setAccountConnection(t, f, "unlinked")
	code, _, body := post(form(request))
	if code != 409 || !strings.Contains(body, "review_not_ready") || !strings.Contains(body, "Not connected to a MAR account") || strings.Contains(strings.ToLower(body), "billing") || strings.Contains(strings.ToLower(body), "purchase") {
		t.Fatalf("unlinked account started a review: %d %s", code, body)
	}
	if len(cloud.starts) != 0 || len(store.objects) != 0 {
		t.Fatal("unready request froze or started a review")
	}
	if _, err := f.store.Get(context.Background(), "review-start:"+userKey(f.config.Owner.ID), request); !errors.Is(err, ErrMissing) {
		t.Fatalf("unready request recorded a start: %v", err)
	}
	setAccountConnection(t, f, "connected")
	code, _, body = post(form(request))
	if code != 200 || len(cloud.starts) != 1 {
		t.Fatalf("ready start: %d %s", code, body)
	}
	frozen := *cloud.starts[0].Input
	setAccountConnection(t, f, "unlinked")
	code, _, body = post(form(request))
	if code != 200 || len(cloud.starts) != 1 || *cloud.starts[0].Input != frozen {
		t.Fatalf("frozen replay after unlink: %d %s", code, body)
	}
	setAccountConnection(t, f, "connected")
	if _, err := f.store.Take(context.Background(), "connection:codex", "current"); err != nil {
		t.Fatal(err)
	}
	other := "62345678-1234-4234-8234-123456789abc"
	code, _, body = post(form(other))
	if code != 409 || !strings.Contains(body, "review_not_ready") || !strings.Contains(body, "Codex is required") || len(cloud.starts) != 1 {
		t.Fatalf("disconnected provider started a review: %d %s", code, body)
	}
	if _, err := f.store.Get(context.Background(), "review-start:"+userKey(f.config.Owner.ID), other); !errors.Is(err, ErrMissing) {
		t.Fatalf("unready provider request recorded a start: %v", err)
	}
	code, _, body = post(form(request))
	if code != 200 || len(cloud.starts) != 1 || *cloud.starts[0].Input != frozen {
		t.Fatalf("frozen replay after provider disconnect: %d %s", code, body)
	}
}

func TestWorkspaceNewStartRejectsInstallationFailuresBeforeFreezing(t *testing.T) {
	cases := []struct {
		name    string
		request string
		install func(context.Context) (bool, string, error)
		message string
		absent  string
	}{
		{
			name:    "incomplete",
			request: "72345678-1234-4234-8234-123456789abc",
			install: func(context.Context) (bool, string, error) {
				return false, "Installation is not confirmed complete. Open installation progress to check it.", nil
			},
			message: "Installation is not confirmed complete. Open installation progress to check it.",
		},
		{
			name:    "status retrieval failed",
			request: "82345678-1234-4234-8234-123456789abc",
			install: func(context.Context) (bool, string, error) {
				return true, "The application infrastructure is deployed in your AWS account.", errors.New("ssm throttled")
			},
			message: "Installation status could not be confirmed. Open installation progress to retry.",
			absent:  "ssm throttled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, cloud, _, store, form, post := liveStartFixture(t)
			f.h.Installation = &fakeInstallation{complete: tc.install}
			code, _, body := post(form(tc.request))
			if code != 409 || !strings.Contains(body, "review_not_ready") || !strings.Contains(body, tc.message) || (tc.absent != "" && strings.Contains(body, tc.absent)) {
				t.Fatalf("%s: %d %s", tc.name, code, body)
			}
			if len(cloud.starts) != 0 || len(store.objects) != 0 {
				t.Fatalf("%s froze or started a review", tc.name)
			}
			if _, err := f.store.Get(context.Background(), "review-start:"+userKey(f.config.Owner.ID), tc.request); !errors.Is(err, ErrMissing) {
				t.Fatalf("%s recorded a start: %v", tc.name, err)
			}
		})
	}
}

func TestReviewStartNeverContactsInstallationDisplayReporter(t *testing.T) {
	f, cloud, _, _, form, post := liveStartFixture(t)
	vendor := newLicenseFixture(t)
	vendor.detailsFailure = true
	vendor.parameters.values[licensePrefix+"key/"+qaAttempt] = qaKey
	vendor.h.Licensing.Store = f.store
	f.h.Licensing = vendor.h.Licensing
	before, err := f.store.Get(context.Background(), "licensing", "state")
	if err != nil {
		t.Fatal(err)
	}
	state := *before.License
	state.KeyAttempt = qaAttempt
	after := before
	after.License = &state
	if err := f.store.Replace(context.Background(), "licensing", "state", before, after); err != nil {
		t.Fatal(err)
	}
	ready := f.h.Readiness
	f.h.Readiness = func(ctx context.Context) (InstallationStatus, error) {
		result, err := ready(ctx)
		result.Account = licensing.InstalledAccount{ID: 555, Login: "installed-org", Type: "Organization"}
		return result, err
	}
	if code, _, body := post(form("42345678-1234-4234-8234-123456789abc")); code != 200 {
		t.Fatalf("review did not start independently of display reporting: %d %s", code, body)
	}
	if len(vendor.details) != 0 || len(cloud.starts) != 1 {
		t.Fatal("review admission contacted the display reporter")
	}
}
