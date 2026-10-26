package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

// memoryArtifacts is an in-memory immutable store with the S3 store's
// create-once and hash-verified read semantics.
type memoryArtifacts struct {
	mu       sync.Mutex
	objects  map[string][]byte
	reads    int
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
		return 0, "", errors.New("object is absent")
	}
	if int64(len(raw)) > bound {
		return 0, "", artifacts.ErrSizeLimit
	}
	_, err := out.Write(raw)
	n, sum := artifacts.HashBytes(raw)
	return n, sum, err
}

type deploymentParameter struct{ value string }

func (p deploymentParameter) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) != deployment.Parameter {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(p.value)}}, nil
}
func (deploymentParameter) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, errors.New("management never writes the deployment snapshot")
}
func (deploymentParameter) DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	return nil, errors.New("management never deletes the deployment snapshot")
}

// liveStartFixture lets a new manual start freeze through the real hosted
// encoder, deployment retention and stored-input hydration.
func liveStartFixture(t *testing.T) (*fixture, *reviewCloud, *pullsFixture, *memoryArtifacts, func(string) url.Values, func(url.Values) (int, reviewSummary, string)) {
	t.Helper()
	f, _, cloud, pulls, cookie, token := reviewsFixture(t)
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
	f.h.Reviews.Clients = hosted.Clients{Store: store, SSM: deploymentParameter{string(body)}}
	f.h.Reviews.Outputs = func(context.Context) (hosted.Outputs, error) {
		return hosted.Outputs{StateMachineArn: f.h.Reviews.Machine, Bucket: f.h.Reviews.Bucket, DeploymentParameter: deployment.Parameter}, nil
	}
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
	cloud.loseStart = true
	if code, _, _ := post(form(request)); code != 503 {
		t.Fatal("lost start response claimed success")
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
	if len(cloud.starts) != 3 {
		t.Fatalf("expected one start attempt per request, got %d", len(cloud.starts))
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
