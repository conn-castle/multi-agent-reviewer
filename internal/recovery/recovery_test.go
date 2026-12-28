package recovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const bucket = "resume-test-bucket"
const runID = "resumetest000001"
const originalARN = "arn:aws:states:us-east-1:123456789012:execution:review:" + runID

type missing struct{}

func (missing) Error() string       { return "missing" }
func (missing) HTTPStatusCode() int { return 404 }

type memory struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (s *memory) HeadBucket(context.Context, string) error { return nil }
func (s *memory) PutImmutable(_ context.Context, _, k string, r io.Reader, n int64, h, _ string) error {
	b, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	nn, hh := artifacts.HashBytes(b)
	if n != nn || h != hh {
		return artifacts.ErrIntegrity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[k]; ok {
		return artifacts.ErrAlreadyExists
	}
	s.objects[k] = b
	return nil
}
func (s *memory) GetExact(_ context.Context, _, k string, w io.Writer, max int64) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[k]
	if !ok {
		return 0, "", missing{}
	}
	if int64(len(b)) > max {
		return 0, "", errors.New("too large")
	}
	n, h := artifacts.HashBytes(b)
	_, e := w.Write(b)
	return n, h, e
}
func (s *memory) GetVerified(ctx context.Context, b, k string, w io.Writer, n int64, h string) error {
	var buf bytes.Buffer
	nn, hh, e := s.GetExact(ctx, b, k, &buf, n)
	if e != nil {
		return e
	}
	if nn != n || hh != h {
		return artifacts.ErrIntegrity
	}
	_, e = w.Write(buf.Bytes())
	return e
}
func (s *memory) ExactObjectExists(_ context.Context, _, k string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[k]
	return ok, nil
}
func put(t *testing.T, s *memory, p string, b []byte) {
	t.Helper()
	n, h := artifacts.HashBytes(b)
	if e := s.PutImmutable(context.Background(), bucket, "runs/"+runID+"/"+p, bytes.NewReader(b), n, h, "application/json"); e != nil {
		t.Fatal(e)
	}
}
func encoded(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}

type progress struct {
	mu       sync.Mutex
	r        reviewprogress.Recovery
	receipts map[string]bool
}

func (p *progress) Recovery(context.Context, string) (reviewprogress.Recovery, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.r, nil
}
func (p *progress) RegisterRecovery(_ context.Context, r reviewprogress.Recovery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.r.RunID == "" {
		p.r = r
	}
	return nil
}
func (p *progress) ClaimRecovery(_ context.Context, r reviewprogress.Recovery, d string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.receipts[d] || r.Generation != p.r.Generation+1 {
		return false, nil
	}
	p.r = r
	p.receipts[d] = true
	return true, nil
}
func (p *progress) RecoveryDelivery(_ context.Context, _, d string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.receipts[d], nil
}
func (p *progress) RememberRecoveryDelivery(_ context.Context, _ reviewprogress.Recovery, d string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.receipts[d] = true
	return nil
}

type executions struct {
	mu     sync.Mutex
	input  map[string]string
	status map[string]st.ExecutionStatus
	starts int
	lost   bool
}

func (s *executions) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := aws.ToString(in.ExecutionArn)
	v, ok := s.input[a]
	if !ok {
		return nil, &st.ExecutionDoesNotExist{}
	}
	return &sfn.DescribeExecutionOutput{Input: aws.String(v), Status: s.status[a]}, nil
}
func (s *executions) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := executionARN(aws.ToString(in.StateMachineArn), aws.ToString(in.Name))
	if old, ok := s.input[a]; ok {
		if old != aws.ToString(in.Input) {
			return nil, &st.ExecutionAlreadyExists{}
		}
		return &sfn.StartExecutionOutput{ExecutionArn: &a}, nil
	}
	s.starts++
	s.input[a] = aws.ToString(in.Input)
	s.status[a] = st.ExecutionStatusRunning
	if s.lost {
		return nil, errors.New("lost launch response")
	}
	return &sfn.StartExecutionOutput{ExecutionArn: &a}, nil
}
func (s *executions) GetExecutionHistory(context.Context, *sfn.GetExecutionHistoryInput, ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	return &sfn.GetExecutionHistoryOutput{Events: []st.HistoryEvent{
		{TaskSubmittedEventDetails: &st.TaskSubmittedEventDetails{ResourceType: aws.String("ecs"), Output: aws.String(`{"TaskArn":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`)}},
		{TaskSucceededEventDetails: &st.TaskSucceededEventDetails{ResourceType: aws.String("ecs"), Output: aws.String(`{"TaskArn":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task","LastStatus":"STOPPED","DesiredStatus":"STOPPED","StoppedAt":123}`)}},
	}}, nil
}

type tasks struct {
	stopping    bool
	active      bool
	noOverrides bool
	describes   int
}

func (t *tasks) ListTasks(_ context.Context, in *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	if t.active || (t.stopping && in.DesiredStatus == et.DesiredStatusStopped) {
		return &ecs.ListTasksOutput{TaskArns: []string{"active"}}, nil
	}
	return &ecs.ListTasksOutput{}, nil
}
func (t *tasks) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	t.describes++
	task := et.Task{LastStatus: aws.String("RUNNING")}
	if !t.noOverrides {
		task.Overrides = &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Environment: []et.KeyValuePair{{Name: aws.String("MAR_CLOUD_REQUEST"), Value: aws.String(`{"run_id":"` + runID + `"}`)}}}}}
	}
	return &ecs.DescribeTasksOutput{Tasks: []et.Task{task}}, nil
}

type fixture struct {
	s          *memory
	request    cloudstage.PrepareRequest
	controller Controller
	ex         *executions
	pr         *progress
	tasks      *tasks
	action     reviewstatus.CheckActionRequest
	native     map[string]int
	published  bool
	conclusion string
	title      string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{s: &memory{objects: map[string][]byte{}}, native: map[string]int{}, tasks: &tasks{}}
	settings := reviewsettings.Defaults()
	settings.Instances = []reviewsettings.Instance{}
	var work []cloudstage.ProviderWork
	for i, provider := range []string{"antigravity", "antigravity", "claude", "claude", "grok", "codex"} {
		id := fmt.Sprintf("reviewer%d", i)
		settings.Instances = append(settings.Instances, reviewsettings.Instance{ID: id, Label: id, Provider: provider, Reviewer: reviewsettings.DefaultReviewer(provider)})
		work = append(work, cloudstage.ProviderWork{ReviewerID: id, Provider: provider, ProviderAttemptID: fmt.Sprintf("nativeattempt%03d", i)})
	}

	snapshot := &reviewsettings.Snapshot{Revision: 1, RepositoryID: 42, Settings: settings}
	manifest := prepare.Manifest{SchemaVersion: manifests.RunManifestSchema, RunID: runID, Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "repo", ID: 42}, PullRequest: 31, BaseCommit: strings.Repeat("b", 40), HeadCommit: strings.Repeat("a", 40), MergeBaseCommit: strings.Repeat("b", 40), PreparedAt: "2026-09-26T12:00:00Z", Settings: snapshot, SelectedReviewers: cloudstage.SelectedReviewers(work)}
	workDir := t.TempDir()
	for path, body := range map[string][]byte{
		"checkout.tar.gz": []byte("pinned checkout"),
		"diff.patch":      []byte("diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-old\n+new\n"),
	} {
		if err := os.WriteFile(filepath.Join(workDir, path), body, 0600); err != nil {
			t.Fatal(err)
		}
		size, hash := artifacts.HashBytes(body)
		manifest.Artifacts = append(manifest.Artifacts, prepare.Artifact{Path: path, SizeBytes: size, SHA256: hash})
	}
	manifestBytes := encoded(manifest)
	size, hash := artifacts.HashBytes(manifestBytes)
	prepared := prepare.Result{Manifest: manifest, ManifestBytes: manifestBytes, ManifestSize: size, ManifestSHA256: hash}
	if err := stage.UploadRun(ctx, f.s, bucket, prepared, workDir); err != nil {
		t.Fatal(err)
	}
	input := hosted.ExecutionInput{RunID: runID, Repository: "acme/repo", PullNumber: 31, Bucket: bucket, Settings: snapshot, Providers: work, ConsolidationAttemptID: "normaloriginal01"}
	raw, err := hosted.EncodeExecution(ctx, input, f.s)
	if err != nil {
		t.Fatal(err)
	}
	f.request, err = cloudstage.DecodeExecutionInput(raw)
	if err != nil {
		t.Fatal(err)
	}
	f.ex = &executions{input: map[string]string{originalARN: string(raw)}, status: map[string]st.ExecutionStatus{originalARN: st.ExecutionStatusSucceeded}}
	f.pr = &progress{receipts: map[string]bool{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/commits/") {
			fmt.Fprintf(w, `{"check_runs":[{"id":7,"name":"Multi-Agent Review","external_id":%q,"head_sha":%q,"app":{"id":9,"slug":"mar"}}]}`, runID, manifest.HeadCommit)
			return
		}
		if strings.Contains(r.URL.Path, "check-runs") {
			var id int64
			fmt.Sscanf(r.URL.Path, "/repos/acme/repo/check-runs/%d", &id)
			// An update returns the summary it was sent; a read has none.
			var sent reviewstatus.CheckIdentity
			_ = json.NewDecoder(r.Body).Decode(&sent)
			fmt.Fprintf(w, `{"id":%d,"name":"Multi-Agent Review","status":"completed","conclusion":%q,"output":{"title":%q,"summary":%q},"external_id":%q,"head_sha":%q,"app":{"id":9,"slug":"mar"}}`, id, f.conclusion, f.title, sent.Output.Summary, reviewstatus.CheckExternalID(runID, id-7), manifest.HeadCommit)
			return
		}
		if f.published {
			fmt.Fprintf(w, `[{"id":21,"body":%q,"state":"COMMENTED","submitted_at":"2026-09-26T12:00:00Z","commit_id":%q,"user":{"login":"mar[bot]"}}]`, publish.MarkerLine(runID), manifest.HeadCommit)
			return
		}
		io.WriteString(w, "[]")
	}))
	t.Cleanup(server.Close)
	f.controller = Controller{Store: f.s, Progress: f.pr, SFN: f.ex, Tasks: f.tasks, Cluster: "cluster", Machine: "arn:aws:states:us-east-1:123456789012:stateMachine:review", Bucket: bucket, AppID: 9, InstallationID: 8, Authorize: func(context.Context, int64) (bool, error) { return true, nil }, GitHub: func(context.Context, string) (reviewstatus.GitHub, error) {
		return reviewstatus.GitHub{URL: server.URL, AppID: 9}, nil
	}, Deployment: func(context.Context) (deployment.Snapshot, error) {
		return deployment.Snapshot{SchemaVersion: 1, ImageRepository: "repo", Images: map[string]string{"trusted": "sha256:" + strings.Repeat("c", 64)}, Tasks: map[string]deployment.Task{"review": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/task:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 10}}, Functions: map[string]deployment.Function{"report": {MemoryMiB: 256, TimeoutSeconds: 90}}, Workflow: deployment.Workflow{TimeoutSeconds: 600, ProviderConcurrency: 10, PlatformVersion: "LATEST"}}, nil
	}}
	f.action = reviewstatus.CheckActionRequest{Action: "requested_action", Identifier: reviewstatus.ResumeAction, Delivery: strings.Repeat("d", 64), SenderID: 1, InstallationID: 8, RepositoryID: 42, AppID: 9, CheckID: 7, RunID: runID, Repository: "acme/repo", Head: manifest.HeadCommit}
	for _, p := range work {
		outcome := "success"
		if p.Provider == "codex" {
			outcome = "usage_limit"
		}
		f.nativeReview(t, p, outcome)
		if outcome == "success" {
			f.normalizeFixture(t, p, input.ConsolidationAttemptID, true)
		}
	}
	f.group(t, work, input.ConsolidationAttemptID)
	if ok, err := f.controller.Offer(ctx, f.request, originalARN); err != nil || !ok {
		t.Fatalf("offer=%v error=%v", ok, err)
	}
	return f
}
func (f *fixture) nativeReview(t *testing.T, p cloudstage.ProviderWork, outcome string) {
	t.Helper()
	f.native[p.ReviewerKey()]++
	r := cloudstage.ReviewRequest{RunID: runID, Bucket: bucket, Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, Fixture: true, ProductOutcome: outcome}
	if _, e := cloudstage.Review(context.Background(), encoded(r), cloudstage.Host{Store: f.s}); e != nil {
		t.Fatal(e)
	}
}

type model struct {
	capture *reviewer.StepCapture
	calls   *int
}

func (m model) Run(ctx context.Context, r findings.Request) error {
	if m.calls != nil {
		*m.calls++
	}
	var out []byte
	if r.Operation == findings.OpNormalize {
		body, e := os.ReadFile(r.InputPath)
		if e != nil {
			return e
		}
		_, h := artifacts.HashBytes(body)
		doc := findings.FindingDocument{Version: findings.NormalizationSchemaVersion, SourceSHA256: h, Complete: true, NextID: 2, Selections: []findings.FindingSelection{{ID: "entry-1", Start: 0, End: len(strings.TrimSpace(string(body))), Kind: "finding", Comment: "### Fixture finding\n\n" + strings.TrimSpace(string(body))}}}
		out = encoded(doc)
	} else {
		body, e := os.ReadFile(r.InputPath)
		if e != nil {
			return e
		}
		var input struct {
			Findings []struct {
				ID string `json:"id"`
			} `json:"findings"`
		}
		if e = json.Unmarshal(body, &input); e != nil {
			return e
		}
		consolidation := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
		for _, f := range input.Findings {
			consolidation.Groups = append(consolidation.Groups, findings.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "distinct concern"})
		}
		out = encoded(consolidation)
	}
	if m.capture != nil {
		cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{Sealed: &reviewer.SealedCaptureConfig{Step: m.capture, Call: r.Sequence},
			Provider: r.Agent, Operation: string(r.Operation), Model: r.Model, Reasoning: r.Reasoning, Result: r.Evidence}}
		seq := cfg.NewProcessSequence(ctx)
		seq.Snapshot("fixture-output", out)
		_ = seq.Finish(nil)
	}
	return os.WriteFile(r.OutputPath, out, 0600)
}
func (f *fixture) normalizeFixture(t *testing.T, p cloudstage.ProviderWork, norm string, limit bool) {
	t.Helper()
	ctx := context.Background()
	id := stage.NormalizationIdentity{RunID: runID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: norm}
	work, e := stage.PrepareNormalization(ctx, f.s, bucket, id)
	if e != nil {
		t.Fatal(e)
	}
	var result findings.PipelineResult
	capture := &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: manifests.NormalizeResultPath(p.ReviewerKey(), norm)}
	if limit {
		e = &reviewer.Error{Classification: reviewer.UsageLimit, Message: "fixture quota exhausted"}
	} else {
		result, e = findings.RunNormalize(ctx, model{capture: capture}, findings.PipelineWork{Agent: "codex", Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
	}
	r := stage.CommitNormalization(ctx, stage.NormalizationCommit{Store: f.s, Work: work, Started: time.Now(), Capture: capture.Finish(e), Result: result, RunErr: e})
	if !stage.NormalizationCommitted(r) {
		t.Fatal(r.Err)
	}
	if !limit && r.Manifest.Outcome != "success" {
		t.Fatal(r.Err)
	}
}
func (f *fixture) group(t *testing.T, ps []cloudstage.ProviderWork, norm string) stage.ConsolidateResult {
	t.Helper()
	var ids []stage.ProviderAttemptIdentity
	for _, p := range ps {
		ids = append(ids, stage.ProviderAttemptIdentity{ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID})
	}
	schemas, e := findings.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
	if e != nil {
		t.Fatal(e)
	}
	capture := &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: manifests.ConsolidateResultPath(norm)}
	r := stage.ExecuteConsolidate(context.Background(), stage.ConsolidateRequest{Store: f.s, Bucket: bucket, RunID: runID, ConsolidationAttemptID: norm, Providers: ids, Schemas: schemas, FindingsAgent: model{capture: capture}, Capture: capture, WorkDir: t.TempDir()})
	if !stage.ManifestCommittedConsolidation(r) {
		t.Fatal(r.Err)
	}
	return r
}

type database struct {
	mu          sync.Mutex
	publication *postgres.Publication
}

func (d *database) LockPublication(context.Context, string) (func(), error) {
	d.mu.Lock()
	return d.mu.Unlock, nil
}
func (d *database) ExistingPublication(context.Context, string) (*postgres.Publication, error) {
	return d.publication, nil
}
func (d *database) Record(ctx context.Context, r postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	if beforeCommit != nil {
		if err := beforeCommit(ctx); err != nil {
			return postgres.RecordedPublication{}, err
		}
	}
	if r.Run.GitHubReviewID != nil {
		d.publication = &postgres.Publication{ReviewID: *r.Run.GitHubReviewID, URL: r.Run.GitHubReviewURL, Commit: r.Run.GitHubReviewCommit, Login: r.Run.PublisherLogin}
	}
	return postgres.RecordedPublication{Publication: d.publication, FinalizedAt: r.Run.PublishCompletedAt}, nil
}

type publisher struct {
	calls  int
	review publish.ReviewRequest
	p      *postgres.Publication
}

func (p *publisher) Identity(context.Context) (string, error) { return "mar[bot]", nil }
func (p *publisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return p.p, nil
}
func (p *publisher) Create(ctx context.Context, _, _ string, _ int, r publish.ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
	p.calls++
	p.review = r
	p.p = &postgres.Publication{ReviewID: 22, URL: "https://github.com/acme/repo/pull/31#pullrequestreview-22", Commit: r.CommitID, Login: "mar[bot]"}
	return p.p, nil
}

func TestOfferIneligibleWhileRunningOrTerminalNonSuccess(t *testing.T) {
	// Eligible evidence stays in place. Stopped rejects every non-success
	// status, so skipping the gate makes Offer return that error.
	for _, status := range []st.ExecutionStatus{st.ExecutionStatusRunning, st.ExecutionStatusFailed, st.ExecutionStatusTimedOut, st.ExecutionStatusAborted} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.ex.mu.Lock()
			f.ex.status[originalARN] = status
			f.ex.mu.Unlock()
			ok, err := f.controller.Offer(context.Background(), f.request, originalARN)
			if err != nil || ok {
				t.Fatalf("offer=%v err=%v", ok, err)
			}
		})
	}
}

func TestOfferTreatsMissingEvidenceAsIneligible(t *testing.T) {
	f := newFixture(t)
	for k := range f.s.objects {
		if strings.Contains(k, "/review/") && strings.HasSuffix(k, "/"+manifests.ReviewResultFile) {
			delete(f.s.objects, k)
			break
		}
	}
	ok, err := f.controller.Offer(context.Background(), f.request, originalARN)
	if err != nil || ok {
		t.Fatalf("missing reviewer record offer=%v err=%v", ok, err)
	}
}

func TestOfferTreatsMissingConsolidationRecordAsIneligible(t *testing.T) {
	f := newFixture(t)
	key := "runs/" + runID + "/" + manifests.ConsolidateResultPath(f.request.ConsolidationAttemptID)
	if _, ok := f.s.objects[key]; !ok {
		t.Fatalf("Consolidate record absent: %s", key)
	}
	delete(f.s.objects, key)
	_, inspectErr := Inspect(context.Background(), f.s, f.request)
	if !errors.Is(inspectErr, stage.ErrMissing) {
		t.Fatalf("inspect err=%v", inspectErr)
	}
	ok, err := f.controller.Offer(context.Background(), f.request, originalARN)
	if err != nil || ok {
		t.Fatalf("missing Consolidate offer=%v err=%v", ok, err)
	}
}

func TestOfferRetriesUntilOriginalCheckExists(t *testing.T) {
	f := newFixture(t)
	f.pr.r = reviewprogress.Recovery{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"check_runs":[]}`)
	}))
	t.Cleanup(server.Close)
	f.controller.GitHub = func(context.Context, string) (reviewstatus.GitHub, error) {
		return reviewstatus.GitHub{URL: server.URL, AppID: 9}, nil
	}
	ok, err := f.controller.Offer(context.Background(), f.request, originalARN)
	if err == nil || ok || !strings.Contains(err.Error(), "original Check identity has not been recorded yet") {
		t.Fatalf("offer=%v err=%v", ok, err)
	}
}

func TestResumePR31Corpus(t *testing.T) {
	testResumePR31Corpus(t)
}

func (f *fixture) snapshotKey(t *testing.T) string {
	t.Helper()
	run, err := stage.LoadRunManifest(t.Context(), f.s, bucket, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range run.Manifest.Artifacts {
		if pin.Path == "checkout.tar.gz" {
			key, err := artifacts.SnapshotKey(runID, pin.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			return key
		}
	}
	t.Fatal("snapshot pin missing")
	return ""
}

func testResumePR31Corpus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	original := append([]byte(nil), f.s.objects["runs/"+runID+"/execution-input.json"]...)
	arn, e := f.controller.Handle(ctx, f.action)
	if e != nil {
		t.Fatal(e)
	}
	if arn == originalARN || f.ex.starts != 1 {
		t.Fatalf("execution=%s starts=%d", arn, f.ex.starts)
	}
	req, _, e := f.controller.input(ctx, f.pr.r)
	if e != nil {
		t.Fatal(e)
	}
	reruns := 0
	for _, p := range req.Providers {
		if !p.ReuseNative {
			reruns++
			f.nativeReview(t, p, "success")
		}
		f.normalizeFixture(t, p, req.ConsolidationAttemptID, false)
	}
	if reruns != 1 {
		t.Fatalf("native reruns=%d", reruns)
	}
	for id, count := range f.native {
		want := 1
		if id == "reviewer5" {
			want = 2
		}
		if count != want {
			t.Fatalf("%s calls=%d", id, count)
		}
	}
	grouped := f.group(t, req.Providers, req.ConsolidationAttemptID)
	if grouped.Manifest.Outcome != "success" {
		t.Fatal(grouped.Err)
	}
	finalReq, e := cloudstage.RequestFromExactKeys(ctx, f.s, cloudstage.PublishRequest{RunID: runID, Bucket: bucket, Providers: req.Providers, ConsolidationAttemptID: req.ConsolidationAttemptID})
	if e != nil {
		t.Fatal(e)
	}
	pub := &publisher{}
	db := &database{}
	deps := publish.Deps{Store: f.s, DB: db, Publisher: pub}
	result, e := publish.Run(ctx, finalReq, deps)
	if e != nil {
		t.Fatal(e)
	}
	if result.Publication == nil || pub.calls != 1 || pub.review.CommitID != f.action.Head {
		t.Fatalf("publication=%+v calls=%d", result.Publication, pub.calls)
	}
	if _, e = publish.Run(ctx, finalReq, deps); e != nil || pub.calls != 1 {
		t.Fatalf("repeat publication: %v calls=%d", e, pub.calls)
	}
	if !bytes.Equal(original, f.s.objects["runs/"+runID+"/execution-input.json"]) {
		t.Fatal("original input overwritten")
	}
	normalizes := 0
	for k := range f.s.objects {
		if strings.Contains(k, "/normalize/") && strings.Contains(k, req.ConsolidationAttemptID) && strings.HasSuffix(k, "/result.json.gz") {
			normalizes++
		}
	}
	if normalizes != 6 {
		t.Fatalf("fresh Normalize results=%d", normalizes)
	}
}
func TestRecoveryDuplicateAndLaterGeneration(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	arn, e := f.controller.Handle(ctx, f.action)
	if e != nil {
		t.Fatal(e)
	}
	joined := f.action
	joined.Delivery = strings.Repeat("e", 64)
	if _, e = f.controller.Handle(ctx, joined); e != nil {
		t.Fatal(e)
	}
	req, _, _ := f.controller.input(ctx, f.pr.r)
	// Native Codex now succeeds, but normalization still has no capacity.
	for _, p := range req.Providers {
		if !p.ReuseNative {
			f.nativeReview(t, p, "success")
		}
		f.normalizeFixture(t, p, req.ConsolidationAttemptID, true)
	}
	f.group(t, req.Providers, req.ConsolidationAttemptID)
	f.ex.status[arn] = st.ExecutionStatusSucceeded
	for _, a := range []reviewstatus.CheckActionRequest{f.action, joined} {
		if _, e = f.controller.Handle(ctx, a); e != nil {
			t.Fatal(e)
		}
	}
	if f.ex.starts != 1 {
		t.Fatal("redelivered click spent again")
	}
	// The reporter has recorded the successor; the old Check is now stale.
	f.pr.r.LatestCheckID = 8
	stale := joined
	stale.Delivery = strings.Repeat("a", 64)
	for i := 0; i < 2; i++ {
		if arn, err := f.controller.Handle(ctx, stale); err != nil || arn != "" {
			t.Fatalf("stale action: %s %v", arn, err)
		}
	}
	if f.ex.starts != 1 {
		t.Fatal("old Check started paid work")
	}
	// The reporter records the distinct Check for the latest attempt.
	f.pr.r.LatestCheckID = 8
	later := joined
	later.Generation = 1
	later.CheckID = 8
	later.Delivery = strings.Repeat("f", 64)
	if _, e = f.controller.Handle(ctx, later); e != nil {
		t.Fatal(e)
	}
	next, _, _ := f.controller.input(ctx, f.pr.r)
	if next.ConsolidationAttemptID == req.ConsolidationAttemptID || f.pr.r.Generation != 2 {
		t.Fatal("normalization generation not advanced")
	}
	for _, p := range next.Providers {
		if !p.ReuseNative {
			t.Fatal("newly successful native review not reused")
		}
	}
}
func TestRecoveryAuthorizationAndInvalidEvidence(t *testing.T) {
	for _, scenario := range []string{"unauthorized", "corrupt", "active-task", "wrong-check", "published"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			a := f.action
			switch scenario {
			case "unauthorized":
				f.controller.Authorize = func(context.Context, int64) (bool, error) { return false, nil }
			case "corrupt":
				k := "runs/" + runID + "/" + manifests.ReviewResultPath(f.request.Providers[0].Provider, f.request.Providers[0].ReviewerKey(), f.request.Providers[0].ProviderAttemptID)
				f.s.objects[k] = []byte("corrupt")
			case "active-task":
				f.tasks.active = true
			case "wrong-check":
				a.CheckID = 99
			case "published":
				f.published = true
			}
			_, e := f.controller.Handle(ctx, a)
			if scenario != "unauthorized" && scenario != "published" && e == nil {
				t.Fatal("unsafe recovery accepted")
			}
			if f.ex.starts != 0 {
				t.Fatal("invalid request started paid work")
			}
		})
	}
}
func TestRerunBeforeRootRegistrationStaysRetryable(t *testing.T) {
	f := newFixture(t)
	root := f.pr.r
	if root.RunID == "" {
		t.Fatal("fixture did not register a root")
	}
	f.pr.r = reviewprogress.Recovery{}
	rerun := f.action
	rerun.Action = "rerequested"
	rerun.Delivery = strings.Repeat("e", 64)
	requested := f.action
	requested.Delivery = strings.Repeat("c", 64)
	f.conclusion = "failure"
	for _, a := range []reviewstatus.CheckActionRequest{rerun, rerun, requested} {
		arn, err := f.controller.Handle(context.Background(), a)
		if err == nil || !strings.Contains(err.Error(), "recovery root is not registered yet") || arn != "" || f.ex.starts != 0 || f.pr.receipts[a.Delivery] {
			t.Fatalf("arn=%q err=%v starts=%d receipt=%v", arn, err, f.ex.starts, f.pr.receipts[a.Delivery])
		}
	}
	f.pr.r = root
	arn, err := f.controller.Handle(context.Background(), rerun)
	if err != nil || arn == "" || arn == originalARN || f.ex.starts != 1 {
		t.Fatalf("retry after registration: arn=%q err=%v starts=%d", arn, err, f.ex.starts)
	}
}

// A capped head's skipped Check never gets a recovery root. An administrator's
// Re-run or Run review on it saves a manual review request for the PR named by
// the run's stored input. Every delivery for one Check carries the same request
// identity, so the lifecycle store accepts it once.
func cappedFixture(t *testing.T) (*fixture, *[]lifecycle.Intent) {
	f := newFixture(t)
	f.pr.r = reviewprogress.Recovery{}
	f.conclusion, f.title = "skipped", "Not reviewed — automatic review limit reached"
	put(t, f.s, cloudstage.AdmissionPath, encoded(cloudstage.AdmissionHandoff{Schema: cloudstage.AdmissionSchema, InputSHA256: strings.Repeat("f", 64), RepositoryID: 42, Admission: reviewprogress.Admission{RunID: runID, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Rejection: "review_limit_reached"}}))
	f.action.Identifier = reviewstatus.RunReviewAction
	return f, f.manualReviews()
}

func (f *fixture) manualReviews() *[]lifecycle.Intent {
	saved := &[]lifecycle.Intent{}
	f.controller.StartManualReview = func(_ context.Context, i lifecycle.Intent) error {
		*saved = append(*saved, i)
		return nil
	}
	return saved
}

func TestRerunOfFailedCheck(t *testing.T) {
	const consolidated = "runs/" + runID + "/consolidate/normaloriginal01/result.json.gz"
	failed := func(f *fixture) { f.ex.status[originalARN] = st.ExecutionStatusFailed }
	expired := func(f *fixture) { delete(f.s.objects, f.snapshotKey(t)) }
	agedOut := func(f *fixture) { delete(f.ex.input, originalARN) }
	canary := func(f *fixture) { f.controller.CanaryMachine, f.controller.Machine = f.controller.Machine, "live" }
	attempt := func(f *fixture) {
		arn, err := f.controller.Handle(t.Context(), f.action)
		if err != nil {
			t.Fatal(err)
		}
		f.ex.status[arn] = st.ExecutionStatusFailed
		f.pr.r.LatestCheckID, f.action.Generation, f.action.CheckID, f.action.Delivery = 8, 1, 8, strings.Repeat("f", 64)
	}
	unreadable := func(f *fixture) {
		f.controller.Store = storeScript{Store: f.s, get: func(ctx context.Context, b, k string, w io.Writer, max int64) (int64, string, error) {
			if strings.Contains(k, "/normalize/") {
				return 0, "", snapshotReadFailure(http.StatusServiceUnavailable)
			}
			return f.s.GetExact(ctx, b, k, w, max)
		}}
	}
	for _, tc := range []struct {
		name, conclusion string
		rooted           bool
		setup            func(*fixture)
		manual           bool
		wantErr          string
	}{
		{"execution failed", "failure", false, failed, true, ""},
		{"ineligible", "timed_out", false, func(f *fixture) { delete(f.s.objects, consolidated) }, true, ""},
		{"snapshot expired", "action_required", false, expired, true, ""},
		{"snapshot expired with root", "action_required", true, expired, true, ""},
		{"recovery failed", "failure", true, attempt, true, ""},
		{"aged out and expired with root", "action_required", true, func(f *fixture) { expired(f); agedOut(f) }, true, ""},
		{"canary recovery", "failure", true, func(f *fixture) { attempt(f); canary(f) }, false, ""},
		{"canary expired", "action_required", true, func(f *fixture) { expired(f); canary(f) }, false, ""},
		{"canary aged out and expired", "action_required", true, func(f *fixture) { expired(f); agedOut(f); canary(f) }, false, ""},
		{"canary without root", "failure", false, func(f *fixture) { failed(f); canary(f) }, false, "not registered yet"},
		{"already published", "failure", false, func(f *fixture) { failed(f); f.published = true }, false, ""},
		{"running", "failure", false, func(f *fixture) { f.ex.status[originalARN] = st.ExecutionStatusRunning }, false, "not registered yet"},
		{"unreadable", "failure", false, unreadable, false, "could not be read from S3"},
		{"unreadable with root", "failure", true, unreadable, false, "could not be read from S3"},
		{"corrupt", "failure", false, func(f *fixture) { f.s.objects[consolidated] = []byte("corrupt") }, false, "could not be verified"},
		{"unauthorized", "failure", false, func(f *fixture) {
			failed(f)
			f.controller.Authorize = func(context.Context, int64) (bool, error) { return false, nil }
		}, false, ""},
		{"success", "success", false, func(f *fixture) { delete(f.s.objects, consolidated) }, false, ""},
		{"wrong head", "failure", false, func(f *fixture) { failed(f); f.action.Head = strings.Repeat("c", 40) }, false, "differs"},
		{"wrong repository", "failure", false, func(f *fixture) { failed(f); f.action.RepositoryID++ }, false, "differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			if !tc.rooted {
				f.pr.r = reviewprogress.Recovery{}
			}
			saved, starts, a := f.manualReviews(), f.ex.starts, f.action
			a.Action, a.Identifier, f.conclusion = "rerequested", "", tc.conclusion
			for _, delivery := range []string{a.Delivery, a.Delivery, strings.Repeat("e", 64)} {
				a.Delivery = delivery
				arn, err := f.controller.Handle(t.Context(), a)
				// Redelivering a spent click only reports the existing execution.
				if arn != "" && arn != f.pr.r.Execution || f.ex.starts != starts || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
				}
			}
			// Redelivery and another click must share one permanent receipt.
			var want []lifecycle.Intent
			if tc.manual {
				if len(*saved) == 0 || !artifacts.ValidSHA256((*saved)[0].Delivery) {
					t.Fatal("missing manual review receipt")
				}
				i := lifecycle.Intent{RepositoryID: 42, Repository: "acme/repo", Pull: 31, SenderID: 1, InstallationID: 8, Kind: "manual", Delivery: (*saved)[0].Delivery}
				want = []lifecycle.Intent{i, i, i}
			}
			if !slices.Equal(*saved, want) {
				t.Fatalf("saved=%+v want=%+v", *saved, want)
			}
		})
	}
}

func TestSkippedLimitCheckRequestsManualReview(t *testing.T) {
	f, saved := cappedFixture(t)
	rerun := f.action
	rerun.Action, rerun.Identifier, rerun.Delivery, rerun.SenderID = "rerequested", "", strings.Repeat("e", 64), 2
	for _, a := range []reviewstatus.CheckActionRequest{f.action, rerun} {
		if arn, err := f.controller.Handle(context.Background(), a); err != nil || arn != "" {
			t.Fatalf("action=%s arn=%q err=%v", a.Action, arn, err)
		}
	}
	want := lifecycle.Intent{RepositoryID: 42, Repository: "acme/repo", Pull: 31, SenderID: 1, InstallationID: 8, Delivery: reviewstatus.SkippedCheckDelivery(runID), Kind: "manual"}
	again := want
	again.SenderID = 2
	if len(*saved) != 2 || (*saved)[0] != want || (*saved)[1] != again || len(want.Delivery) != 64 || want.Delivery == f.action.Delivery || f.ex.starts != 0 {
		t.Fatalf("saved=%+v starts=%d", *saved, f.ex.starts)
	}
	// The store refusing another administrator's repeat is success, not a
	// retry; any other failure keeps the delivery retryable.
	injected := errors.New("lifecycle table throttled")
	for _, c := range []struct{ store, want error }{{lifecycle.ErrDeliveryConflict, nil}, {injected, injected}} {
		f.controller.StartManualReview = func(context.Context, lifecycle.Intent) error { return c.store }
		if _, err := f.controller.Handle(context.Background(), f.action); !errors.Is(err, c.want) || (c.want == nil && err != nil) {
			t.Fatalf("store=%v err=%v", c.store, err)
		}
	}
}

func TestSkippedLimitCheckRefusals(t *testing.T) {
	type action = reviewstatus.CheckActionRequest
	for name, mutate := range map[string]func(*fixture, *action){
		"ignored: sender is not an administrator": func(f *fixture, _ *action) {
			f.controller.Authorize = func(context.Context, int64) (bool, error) { return false, nil }
		},
		"ignored: Resume action":          func(_ *fixture, a *action) { a.Identifier = reviewstatus.ResumeAction },
		"event head differs":              func(_ *fixture, a *action) { a.Head = strings.Repeat("c", 40) },
		"event repository ID differs":     func(_ *fixture, a *action) { a.RepositoryID = 43 },
		"event repository name differs":   func(_ *fixture, a *action) { a.Repository = "acme/other" },
		"GitHub Check is not skipped":     func(f *fixture, _ *action) { f.conclusion = "failure" },
		"GitHub Check is another skip":    func(f *fixture, _ *action) { f.title = "Not reviewed — no changes" },
		"GitHub Check is another attempt": func(_ *fixture, a *action) { a.Generation, a.CheckID = 1, 8 },
		"run was not capped":              func(f *fixture, _ *action) { delete(f.s.objects, "runs/"+runID+"/"+cloudstage.AdmissionPath) },
		"manual submission unconfigured":  func(f *fixture, _ *action) { f.controller.StartManualReview = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, saved := cappedFixture(t)
			a := f.action
			mutate(f, &a)
			arn, err := f.controller.Handle(context.Background(), a)
			if arn != "" || (err == nil) != strings.HasPrefix(name, "ignored") || len(*saved) != 0 || f.ex.starts != 0 {
				t.Fatalf("arn=%q err=%v saved=%+v starts=%d", arn, err, *saved, f.ex.starts)
			}
		})
	}
	// Run review never resumes a run that has a recovery root.
	f := newFixture(t)
	f.action.Identifier = reviewstatus.RunReviewAction
	if arn, err := f.controller.Handle(context.Background(), f.action); arn != "" || err == nil || f.ex.starts != 0 || f.pr.r.Generation != 0 {
		t.Fatalf("arn=%q err=%v starts=%d root=%+v", arn, err, f.ex.starts, f.pr.r)
	}
}

func TestIneligibleRerunDoesNotFailReporter(t *testing.T) {
	t.Run("authentication required", func(t *testing.T) {
		f := newFixture(t)
		p := f.request.Providers[5]
		k := "runs/" + runID + "/" + manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
		result, err := manifests.DecodeReviewResult(f.s.objects[k])
		if err != nil {
			t.Fatal(err)
		}
		result.Manifest.Classification = string(reviewer.AuthenticationRequired)
		f.s.objects[k], err = manifests.EncodeReviewResult(result)
		if err != nil {
			t.Fatal(err)
		}
		a := f.action
		a.Action = "rerequested"
		arn, err := f.controller.Handle(context.Background(), a)
		if err != nil || arn != "" || f.ex.starts != 0 || !f.pr.receipts[a.Delivery] {
			t.Fatalf("arn=%q err=%v starts=%d receipt=%v", arn, err, f.ex.starts, f.pr.receipts[a.Delivery])
		}
	})
}

func TestStoppedIgnoresTasksWithoutOverrides(t *testing.T) {
	f := newFixture(t)
	f.tasks.active = true
	f.tasks.noOverrides = true
	if err := Stopped(context.Background(), f.ex, f.tasks, "cluster", originalARN, runID); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryAmbiguousLaunchReusesClaim(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprint(started), func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			f.ex.lost = true
			_, err := f.controller.Handle(ctx, f.action)
			if err == nil {
				t.Fatal("expected ambiguous response")
			}
			claimed := f.pr.r
			if !started {
				delete(f.ex.input, claimed.Execution)
				delete(f.ex.status, claimed.Execution)
				f.ex.starts = 0
			}
			f.ex.lost = false
			if !started {
				retry := f.action
				retry.Delivery = strings.Repeat("a", 64)
				if arn, e := f.controller.Handle(ctx, retry); e != nil || arn != claimed.Execution {
					t.Fatalf("fresh click failed to repair claim: %q %v", arn, e)
				}
				if f.ex.starts != 1 || f.pr.r.Generation != claimed.Generation {
					t.Fatal("fresh click forked instead of repairing claim")
				}
				f.pr.r.LatestCheckID = 8
				claimed = f.pr.r
				retry.Delivery = strings.Repeat("b", 64)
				for i := 0; i < 2; i++ {
					if arn, e := f.controller.Handle(ctx, retry); e != nil || arn != "" {
						t.Fatalf("recorded successor did not obsolete predecessor: %q %v", arn, e)
					}
				}
			}
			if _, err = f.controller.Handle(ctx, f.action); err != nil {
				t.Fatal(err)
			}
			if f.ex.starts != 1 || f.pr.r != claimed {
				t.Fatal("ambiguous launch forked recovery")
			}
		})
	}
}
func TestStoppedUsesDurableCompletionAfterECSTaskExpiry(t *testing.T) {
	f := newFixture(t)
	if err := Stopped(context.Background(), f.ex, f.tasks, "cluster", originalARN, runID); err != nil {
		t.Fatal(err)
	}
	if f.tasks.describes != 0 {
		t.Fatal("required expired stopped task API record despite retained STOPPED proof")
	}
}

type simultaneousClaims struct {
	*progress
	arrived atomic.Int32
	ready   chan struct{}
}

func (p *simultaneousClaims) ClaimRecovery(ctx context.Context, r reviewprogress.Recovery, d string) (bool, error) {
	if p.arrived.Add(1) == 2 {
		close(p.ready)
	}
	<-p.ready
	return p.progress.ClaimRecovery(ctx, r, d)
}
func TestConcurrentClicksJoinAndConsumeBothDeliveries(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.controller.Progress = &simultaneousClaims{progress: f.pr, ready: make(chan struct{})}
	second := f.action
	second.Delivery = strings.Repeat("e", 64)
	done := make(chan error, 2)
	for _, a := range []reviewstatus.CheckActionRequest{f.action, second} {
		go func(a reviewstatus.CheckActionRequest) { _, err := f.controller.Handle(ctx, a); done <- err }(a)
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if f.ex.starts != 1 {
		t.Fatalf("concurrent clicks started %d workflows", f.ex.starts)
	}
	f.ex.status[f.pr.r.Execution] = st.ExecutionStatusSucceeded
	for _, a := range []reviewstatus.CheckActionRequest{f.action, second} {
		if _, err := f.controller.Handle(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if f.ex.starts != 1 {
		t.Fatal("concurrent losing delivery spent again after termination")
	}
}
func TestPendingRecoveryRefusesChangedDeployment(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.ex.lost = true
	_, _ = f.controller.Handle(ctx, f.action)
	delete(f.ex.input, f.pr.r.Execution)
	delete(f.ex.status, f.pr.r.Execution)
	f.ex.starts = 0
	prior := f.controller.Deployment
	f.controller.Deployment = func(ctx context.Context) (deployment.Snapshot, error) {
		s, e := prior(ctx)
		s.Images["trusted"] = "sha256:" + strings.Repeat("b", 64)
		return s, e
	}
	if _, err := f.controller.Handle(ctx, f.action); err == nil || !strings.Contains(err.Error(), "release changed") {
		t.Fatalf("changed release accepted: %v", err)
	}
	if f.ex.starts != 0 {
		t.Fatal("old claim started under new release")
	}
}
func TestGrantRevocationBeforeLaunchStartsNoPaidWork(t *testing.T) {
	f := newFixture(t)
	calls := 0
	f.controller.Authorize = func(context.Context, int64) (bool, error) { calls++; return calls == 1, nil }
	if _, err := f.controller.Handle(context.Background(), f.action); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || f.ex.starts != 0 {
		t.Fatalf("authorization calls=%d starts=%d", calls, f.ex.starts)
	}
}

func TestDesiredStoppedTaskStillRunningBlocksRecovery(t *testing.T) {
	f := newFixture(t)
	f.tasks.stopping = true
	if _, err := f.controller.Handle(context.Background(), f.action); err == nil {
		t.Fatal("desired STOPPED inventory omitted a live task")
	}
	if f.ex.starts != 0 {
		t.Fatal("started while predecessor still stopping")
	}
}

// Recovery starts on the workflow that ran the original review, so a resume
// canary's recovery stays on the canary workflow and a live review's stays
// live; a configured workflow that differs from the original refuses to start.
func TestRecoveryStaysOnOriginalWorkflow(t *testing.T) {
	const canaryARN = "arn:aws:states:us-east-1:123456789012:execution:canary:original"
	for _, tc := range []struct {
		name, machine, want string
	}{
		{"canary original", "arn:aws:states:us-east-1:123456789012:stateMachine:canary", "arn:aws:states:us-east-1:123456789012:execution:canary:resume-" + runID + "-1"},
		{"live workflow only", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.ex.mu.Lock()
			f.ex.input[canaryARN], f.ex.status[canaryARN] = f.ex.input[originalARN], st.ExecutionStatusSucceeded
			f.ex.mu.Unlock()
			f.pr.r.OriginalExecution, f.pr.r.Execution = canaryARN, canaryARN
			f.controller.CanaryMachine = tc.machine
			arn, err := f.controller.Handle(context.Background(), f.action)
			if f.controller.CanaryMachine != tc.machine {
				t.Fatalf("Handle changed canary machine from %q to %q", tc.machine, f.controller.CanaryMachine)
			}
			if tc.want == "" {
				if err == nil || f.ex.starts != 0 {
					t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
				}
				return
			}
			if err != nil || arn != tc.want || f.ex.starts != 1 || f.pr.r.Execution != tc.want {
				t.Fatalf("arn=%q err=%v starts=%d root=%+v", arn, err, f.ex.starts, f.pr.r)
			}
		})
	}
}

// These wrappers inject failures at public service boundaries.
type claimScript struct {
	*progress
	claim func(context.Context, reviewprogress.Recovery, string) (bool, error)
}

func (p *claimScript) ClaimRecovery(ctx context.Context, r reviewprogress.Recovery, d string) (bool, error) {
	return p.claim(ctx, r, d)
}

type executionScript struct {
	Executions
	describe func(context.Context, *sfn.DescribeExecutionInput) (*sfn.DescribeExecutionOutput, error)
	history  func(context.Context, *sfn.GetExecutionHistoryInput) (*sfn.GetExecutionHistoryOutput, error)
}

func (s executionScript) DescribeExecution(ctx context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if s.describe != nil {
		return s.describe(ctx, in)
	}
	return s.Executions.DescribeExecution(ctx, in)
}
func (s executionScript) GetExecutionHistory(ctx context.Context, in *sfn.GetExecutionHistoryInput, _ ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	if s.history != nil {
		return s.history(ctx, in)
	}
	return s.Executions.GetExecutionHistory(ctx, in)
}

type storeScript struct {
	artifacts.Store
	put func(context.Context, string, string, io.Reader, int64, string, string) error
	get func(context.Context, string, string, io.Writer, int64) (int64, string, error)
}

func (s storeScript) PutImmutable(ctx context.Context, b, k string, body io.Reader, n int64, h, content string) error {
	if s.put != nil {
		return s.put(ctx, b, k, body, n, h, content)
	}
	return s.Store.PutImmutable(ctx, b, k, body, n, h, content)
}
func (s storeScript) GetExact(ctx context.Context, b, k string, w io.Writer, max int64) (int64, string, error) {
	if s.get != nil {
		return s.get(ctx, b, k, w, max)
	}
	return s.Store.GetExact(ctx, b, k, w, max)
}

type tasksScript struct {
	Tasks
	list func(context.Context, *ecs.ListTasksInput) (*ecs.ListTasksOutput, error)
}

func (s tasksScript) ListTasks(ctx context.Context, in *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	return s.list(ctx, in)
}

var identityMutations = []struct {
	name   string
	change func(*reviewstatus.CheckActionRequest)
}{
	{"installation", func(a *reviewstatus.CheckActionRequest) { a.InstallationID++ }},
	{"app", func(a *reviewstatus.CheckActionRequest) { a.AppID++ }},
	{"sender", func(a *reviewstatus.CheckActionRequest) { a.SenderID = 0 }},
	{"check", func(a *reviewstatus.CheckActionRequest) { a.CheckID = 0 }},
	{"generation", func(a *reviewstatus.CheckActionRequest) { a.Generation = -1 }},
	{"run", func(a *reviewstatus.CheckActionRequest) { a.RunID = "!" }},
	{"delivery", func(a *reviewstatus.CheckActionRequest) { a.Delivery = "!" }},
	{"action", func(a *reviewstatus.CheckActionRequest) { a.Action = "unknown" }},
	{"identifier", func(a *reviewstatus.CheckActionRequest) { a.Identifier = "wrong" }},
}

func TestHandleRejectsInvalidActionIdentity(t *testing.T) {
	for _, tc := range identityMutations {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			calls := 0
			f.controller.Authorize = func(context.Context, int64) (bool, error) { calls++; return true, nil }
			a := f.action
			tc.change(&a)
			arn, err := f.controller.Handle(context.Background(), a)
			if arn != "" || err == nil || !strings.Contains(err.Error(), "invalid resume action identity") || calls != 0 || f.ex.starts != 0 || len(f.pr.receipts) != 0 {
				t.Fatalf("arn=%q err=%v auth=%d starts=%d receipts=%v", arn, err, calls, f.ex.starts, f.pr.receipts)
			}
		})
	}
	t.Run("rerequested without identifier", func(t *testing.T) {
		f := newFixture(t)
		a := f.action
		a.Action, a.Identifier = "rerequested", ""
		arn, err := f.controller.Handle(context.Background(), a)
		if err != nil || arn == "" || f.ex.starts != 1 {
			t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
		}
	})
}

func TestHandleAuthorizationErrorStartsNothing(t *testing.T) {
	f := newFixture(t)
	injected := errors.New("authorization unavailable")
	f.controller.Authorize = func(context.Context, int64) (bool, error) { return false, injected }
	arn, err := f.controller.Handle(context.Background(), f.action)
	if arn != "" || !errors.Is(err, injected) || f.ex.starts != 0 || len(f.pr.receipts) != 0 {
		t.Fatalf("arn=%q err=%v starts=%d receipts=%v", arn, err, f.ex.starts, f.pr.receipts)
	}
}

func stealClaim(f *fixture) {
	f.controller.Progress = &claimScript{progress: f.pr, claim: func(ctx context.Context, r reviewprogress.Recovery, _ string) (bool, error) {
		ok, err := f.pr.ClaimRecovery(ctx, r, strings.Repeat("e", 64))
		if !ok || err != nil {
			return false, fmt.Errorf("stealing claim: %v", err)
		}
		f.ex.input[r.Execution], f.ex.status[r.Execution] = "winner input", st.ExecutionStatusRunning
		return false, nil
	}}
}
func TestHandleLostClaimReentersAsWinner(t *testing.T) {
	for _, mode := range []string{"allowed", "denied", "error"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			stealClaim(f)
			calls := 0
			injected := errors.New("reentry authorization unavailable")
			f.controller.Authorize = func(context.Context, int64) (bool, error) {
				calls++
				if calls == 2 && mode == "denied" {
					return false, nil
				}
				if calls == 2 && mode == "error" {
					return false, injected
				}
				return true, nil
			}
			arn, err := f.controller.Handle(context.Background(), f.action)
			want := f.pr.r.Execution
			if mode != "allowed" {
				want = ""
			}
			if arn != want || (mode == "error" && !errors.Is(err, injected)) || (mode != "error" && err != nil) || calls != 2 || f.ex.starts != 0 || !f.pr.receipts[f.action.Delivery] || f.pr.r.Generation != 1 {
				t.Fatalf("arn=%q err=%v auth=%d starts=%d root=%+v receipts=%v", arn, err, calls, f.ex.starts, f.pr.r, f.pr.receipts)
			}
		})
	}
}
func TestHandleClaimConflictWithoutWinnerFails(t *testing.T) {
	f := newFixture(t)
	f.controller.Progress = &claimScript{progress: f.pr, claim: func(context.Context, reviewprogress.Recovery, string) (bool, error) { return false, nil }}
	arn, err := f.controller.Handle(context.Background(), f.action)
	if arn != "" || err == nil || !strings.Contains(err.Error(), "recovery claim conflict has no winning generation") || f.ex.starts != 0 {
		t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
	}
}

func interruptedInput(t *testing.T, f *fixture) string {
	t.Helper()
	injected := errors.New("claim interrupted")
	calls := 0
	f.controller.Progress = &claimScript{progress: f.pr, claim: func(ctx context.Context, r reviewprogress.Recovery, d string) (bool, error) {
		calls++
		if calls == 1 {
			return false, injected
		}
		return f.pr.ClaimRecovery(ctx, r, d)
	}}
	arn, err := f.controller.Handle(context.Background(), f.action)
	if arn != "" || !errors.Is(err, injected) || f.pr.r.Generation != 0 || f.ex.starts != 0 {
		t.Fatalf("interruption: arn=%q err=%v root=%+v starts=%d", arn, err, f.pr.r, f.ex.starts)
	}
	key := "runs/" + runID + "/" + cloudstage.RecoveryInputPath(1)
	if _, ok := f.s.objects[key]; !ok {
		t.Fatal("interrupted write absent")
	}
	return key
}
func changeDeployment(f *fixture) {
	prior := f.controller.Deployment
	f.controller.Deployment = func(ctx context.Context) (deployment.Snapshot, error) {
		s, err := prior(ctx)
		s.Images["trusted"] = "sha256:" + strings.Repeat("b", 64)
		return s, err
	}
}
func TestHandleReusesInterruptedRecoveryInput(t *testing.T) {
	for _, mode := range []string{"existing", "wrapped conditional conflict", "release changed"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			key := interruptedInput(t, f)
			var previous cloudstage.PrepareRequest
			if err := json.Unmarshal(f.s.objects[key], &previous); err != nil {
				t.Fatal(err)
			}
			// An insignificant formatting change must affect the claimed identity.
			body, err := json.MarshalIndent(previous, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			_, oldHash := artifacts.HashBytes(f.s.objects[key])
			f.s.objects[key] = body
			size, sum := artifacts.HashBytes(body)
			if sum == oldHash {
				t.Fatal("input bytes unchanged")
			}
			if mode == "release changed" {
				changeDeployment(f)
			}
			if mode == "wrapped conditional conflict" {
				f.controller.Store = storeScript{Store: f.s, put: func(ctx context.Context, b, k string, r io.Reader, n int64, h, content string) error {
					if _, ok := f.s.objects[k]; ok {
						return fmt.Errorf("%w: %w", artifacts.ErrConditionalConflict, errors.New("409"))
					}
					return f.s.PutImmutable(ctx, b, k, r, n, h, content)
				}}
			}
			arn, err := f.controller.Handle(context.Background(), f.action)
			if arn != executionARN(f.controller.Machine, "resume-"+runID+"-1") || f.pr.r.Input != (manifests.ObjectIdentity{Path: previous.StoredInputPath, SizeBytes: size, SHA256: sum}) {
				t.Fatalf("arn=%q err=%v root=%+v", arn, err, f.pr.r)
			}
			if mode == "release changed" {
				if err == nil || !strings.Contains(err.Error(), "release changed") || f.ex.starts != 0 {
					t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
				}
				return
			}
			if err != nil || f.ex.starts != 1 {
				t.Fatalf("arn=%q err=%v starts=%d", arn, err, f.ex.starts)
			}
			started, err := cloudstage.DecodeExecutionInput([]byte(f.ex.input[arn]))
			if err != nil {
				t.Fatal(err)
			}
			if started.StoredInput == nil || started.StoredInput.SizeBytes != size || started.StoredInput.SHA256 != sum || started.Recovery == nil || *started.Recovery != *previous.Recovery {
				t.Fatalf("started=%+v previous=%+v", started, previous)
			}
		})
	}
}
func TestHandleRejectsConflictingRecoveryInput(t *testing.T) {
	for _, mode := range []string{"generation", "run", "read error", "undecodable"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			key := interruptedInput(t, f)
			injected := errors.New("reuse unavailable")
			switch mode {
			case "generation", "run":
				var req cloudstage.PrepareRequest
				if err := json.Unmarshal(f.s.objects[key], &req); err != nil {
					t.Fatal(err)
				}
				if mode == "generation" {
					req.Recovery.Generation++
				} else {
					req.RunID = "anotherrun000001"
				}
				f.s.objects[key] = encoded(req)
			case "undecodable":
				f.s.objects[key] = []byte("{")
			case "read error":
				f.controller.Store = storeScript{Store: f.s, get: func(ctx context.Context, b, k string, w io.Writer, max int64) (int64, string, error) {
					if k == key {
						return 0, "", injected
					}
					return f.s.GetExact(ctx, b, k, w, max)
				}}
			}
			arn, err := f.controller.Handle(context.Background(), f.action)
			if arn != "" || err == nil || f.pr.r.Generation != 0 || f.ex.starts != 0 || len(f.pr.receipts) != 0 {
				t.Fatalf("arn=%q err=%v root=%+v starts=%d receipts=%v", arn, err, f.pr.r, f.ex.starts, f.pr.receipts)
			}
			if (mode == "generation" || mode == "run") && !strings.Contains(err.Error(), "recovery generation input conflicts") {
				t.Fatal(err)
			}
			if mode == "read error" && !errors.Is(err, injected) {
				t.Fatal(err)
			}
			if mode == "undecodable" && err.Error() != manifests.DecodeJSON([]byte("{"), &cloudstage.PrepareRequest{}).Error() {
				t.Fatal(err)
			}
		})
	}
}
func lostLaunch(t *testing.T, f *fixture) {
	t.Helper()
	f.ex.lost = true
	arn, err := f.controller.Handle(context.Background(), f.action)
	if err == nil || arn == "" || f.pr.r.Generation != 1 {
		t.Fatalf("lost launch: arn=%q err=%v root=%+v", arn, err, f.pr.r)
	}
	delete(f.ex.input, arn)
	delete(f.ex.status, arn)
	f.ex.starts = 0
	f.ex.lost = false
}
func TestHandleLostLaunchRelaunchGuards(t *testing.T) {
	for _, mode := range []string{"active", "denied", "error"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			lostLaunch(t, f)
			a := f.action
			a.Delivery = strings.Repeat("c", 64)
			calls, observed := 0, false
			injected := errors.New("relaunch authorization unavailable")
			f.controller.Authorize = func(context.Context, int64) (bool, error) {
				calls++
				if calls == 2 {
					observed = f.pr.receipts[a.Delivery]
					if mode == "denied" {
						return false, nil
					}
					if mode == "error" {
						return false, injected
					}
				}
				return true, nil
			}
			if mode == "active" {
				f.tasks.active = true
				f.controller.Tasks = tasksScript{Tasks: f.tasks, list: func(ctx context.Context, in *ecs.ListTasksInput) (*ecs.ListTasksOutput, error) {
					observed = f.pr.receipts[a.Delivery]
					return f.tasks.ListTasks(ctx, in)
				}}
			}
			arn, err := f.controller.Handle(context.Background(), a)
			if arn != "" || f.ex.starts != 0 || !observed || !f.pr.receipts[a.Delivery] || (mode == "active" && (err == nil || !strings.Contains(err.Error(), "still active"))) || (mode == "denied" && err != nil) || (mode == "error" && !errors.Is(err, injected)) {
				t.Fatalf("arn=%q err=%v auth=%d starts=%d receiptObserved=%v", arn, err, calls, f.ex.starts, observed)
			}
			wantCalls := 2
			if mode == "active" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("auth=%d want=%d", calls, wantCalls)
			}
		})
	}
}
func TestHandleDescribeExecutionFailure(t *testing.T) {
	f := newFixture(t)
	injected := errors.New("describe unavailable")
	f.controller.SFN = executionScript{Executions: f.ex, describe: func(context.Context, *sfn.DescribeExecutionInput) (*sfn.DescribeExecutionOutput, error) {
		return nil, injected
	}}
	arn, err := f.controller.Handle(context.Background(), f.action)
	if arn != "" || !errors.Is(err, injected) || f.ex.starts != 0 || len(f.pr.receipts) != 0 {
		t.Fatalf("arn=%q err=%v starts=%d receipts=%v", arn, err, f.ex.starts, f.pr.receipts)
	}
}
func TestHandleAbsentExecutionRequiresLostLaunchGuards(t *testing.T) {
	for _, mode := range []string{"original", "recorded successor"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			a := f.action
			if mode == "recorded successor" {
				lostLaunch(t, f)
				f.pr.r.LatestCheckID = 8
				a.Generation, a.CheckID = 1, 8
				a.Delivery = strings.Repeat("c", 64)
			} else {
				delete(f.ex.input, originalARN)
				delete(f.ex.status, originalARN)
			}
			injected := &st.ExecutionDoesNotExist{}
			f.controller.SFN = executionScript{Executions: f.ex, describe: func(context.Context, *sfn.DescribeExecutionInput) (*sfn.DescribeExecutionOutput, error) {
				return nil, injected
			}}
			arn, err := f.controller.Handle(context.Background(), a)
			if arn != "" || !errors.Is(err, injected) || f.ex.starts != 0 || f.pr.receipts[a.Delivery] {
				t.Fatalf("arn=%q err=%v starts=%d receipts=%v", arn, err, f.ex.starts, f.pr.receipts)
			}
		})
	}
}
func generationTwoLostLaunch(t *testing.T, f *fixture) reviewstatus.CheckActionRequest {
	t.Helper()
	ctx := context.Background()
	arn, err := f.controller.Handle(ctx, f.action)
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := f.controller.input(ctx, f.pr.r)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range req.Providers {
		if !p.ReuseNative {
			f.nativeReview(t, p, "success")
		}
		f.normalizeFixture(t, p, req.ConsolidationAttemptID, true)
	}
	f.group(t, req.Providers, req.ConsolidationAttemptID)
	f.ex.status[arn] = st.ExecutionStatusSucceeded
	f.pr.r.LatestCheckID = 8
	a := f.action
	a.Generation, a.CheckID, a.Delivery = 1, 8, strings.Repeat("e", 64)
	f.ex.lost = true
	arn, err = f.controller.Handle(ctx, a)
	if err == nil || arn == "" || f.pr.r.Generation != 2 {
		t.Fatalf("second claim: arn=%q err=%v root=%+v", arn, err, f.pr.r)
	}
	delete(f.ex.input, arn)
	delete(f.ex.status, arn)
	f.ex.starts = 0
	f.ex.lost = false
	a.Delivery = strings.Repeat("c", 64)
	return a
}
func TestHandleGenerationTwoRelaunchChecksPredecessor(t *testing.T) {
	f := newFixture(t)
	a := generationTwoLostLaunch(t, f)
	var histories []string
	f.controller.SFN = executionScript{Executions: f.ex, history: func(ctx context.Context, in *sfn.GetExecutionHistoryInput) (*sfn.GetExecutionHistoryOutput, error) {
		histories = append(histories, aws.ToString(in.ExecutionArn))
		return f.ex.GetExecutionHistory(ctx, in)
	}}
	arn, err := f.controller.Handle(context.Background(), a)
	wantPrevious := executionARN(f.controller.Machine, "resume-"+runID+"-1")
	wantNext := executionARN(f.controller.Machine, "resume-"+runID+"-2")
	if err != nil || arn != wantNext || f.ex.starts != 1 || len(histories) != 1 || histories[0] != wantPrevious {
		t.Fatalf("arn=%q err=%v starts=%d histories=%v", arn, err, f.ex.starts, histories)
	}
}

func TestInspectReadsEachStoredResultOnce(t *testing.T) {
	f := newFixture(t)
	reads := map[string]int{}
	store := storeScript{Store: f.s, get: func(ctx context.Context, b, k string, w io.Writer, max int64) (int64, string, error) {
		reads[k]++
		return f.s.GetExact(ctx, b, k, w, max)
	}}
	got, err := Inspect(t.Context(), store, f.request)
	if err != nil || got.LicenseBlocked || !slices.Equal(got.ReuseNative, []bool{true, true, true, true, true, false}) {
		t.Fatalf("inspection=%+v err=%v", got, err)
	}
	if n := reads["runs/"+runID+"/"+artifacts.PrepareResultPath]; n != 1 {
		t.Fatalf("Prepare reads=%d", n)
	}
	for _, p := range f.request.Providers {
		if n := reads["runs/"+runID+"/"+manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)]; n != 1 {
			t.Fatalf("%s reads=%d", p.ReviewerKey(), n)
		}
	}
}

func TestResumeRerunsOnlyTheLimitedReviewerOfOneProvider(t *testing.T) {
	f := newFixture(t)
	limited, norm := f.request.Providers[2], f.request.ConsolidationAttemptID // reviewer3 is also Claude.
	for _, path := range []string{manifests.ReviewResultPath(limited.Provider, limited.ReviewerKey(), limited.ProviderAttemptID), manifests.NormalizeResultPath(limited.ReviewerKey(), norm), manifests.ConsolidateResultPath(norm)} {
		delete(f.s.objects, "runs/"+runID+"/"+path)
	}
	f.nativeReview(t, limited, "usage_limit")
	f.group(t, f.request.Providers, norm)
	arn, err := f.controller.Handle(t.Context(), f.action)
	if err != nil {
		t.Fatal(err)
	}
	launched, err := cloudstage.DecodeExecutionInput([]byte(f.ex.input[arn]))
	if err != nil || len(launched.Providers) != len(f.request.Providers) {
		t.Fatalf("launched=%+v err=%v", launched, err)
	}
	for i, p := range launched.Providers {
		old, reuse := f.request.Providers[i], i != 2 && i != 5
		if p.ReviewerID != old.ReviewerID || p.ReuseNative != reuse || (p.ProviderAttemptID == old.ProviderAttemptID) != reuse {
			t.Fatalf("launched reviewer %d = %+v, want reuse %v of %+v", i, p, reuse, old)
		}
	}
}

func TestOfferReturnsTransferFailuresForRetry(t *testing.T) {
	for _, step := range []string{artifacts.PrepareResultPath, "/review/", "/normalize/", "/consolidate/"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			f.controller.Store = storeScript{Store: f.s, get: func(ctx context.Context, b, k string, w io.Writer, max int64) (int64, string, error) {
				if strings.Contains(k, step) {
					return 0, "", snapshotReadFailure(http.StatusServiceUnavailable)
				}
				return f.s.GetExact(ctx, b, k, w, max)
			}}
			ok, err := f.controller.Offer(t.Context(), f.request, originalARN)
			if ok || !errors.Is(err, snapshotReadFailure(http.StatusServiceUnavailable)) {
				t.Fatalf("offer=%v err=%v", ok, err)
			}
		})
	}
}

func TestOfferRejectsReviewFromAnotherSelection(t *testing.T) {
	f := newFixture(t)
	p := f.request.Providers[2]
	key := "runs/" + runID + "/" + manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
	result, err := manifests.DecodeReviewResult(f.s.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	result.Manifest.ReviewIntensity = "high"
	if f.s.objects[key], err = manifests.EncodeReviewResult(result); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.controller.Offer(t.Context(), f.request, originalARN); ok || err == nil || !strings.Contains(err.Error(), "native model differs from frozen selection") {
		t.Fatalf("offer=%v err=%v", ok, err)
	}
}

func TestInspectRejectsCorruptResultPayloads(t *testing.T) {
	for _, step := range []string{"review", "normalize", "consolidate"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			p := f.request.Providers[0]
			rel := manifests.NormalizeResultPath(p.ReviewerKey(), f.request.ConsolidationAttemptID)
			switch step {
			case "review":
				rel = manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
			case "consolidate":
				rel = manifests.ConsolidateResultPath(f.request.ConsolidationAttemptID)
			}
			key := "runs/" + runID + "/" + rel
			if step == "normalize" {
				delete(f.s.objects, key)
				f.normalizeFixture(t, p, f.request.ConsolidationAttemptID, false)
			}
			if _, err := Inspect(t.Context(), f.s, f.request); err != nil {
				t.Fatalf("intact result was ineligible: %v", err)
			}
			raw := f.s.objects[key]
			if len(raw) < 8 {
				t.Fatalf("missing %s fixture", key)
			}
			f.s.objects[key] = raw[:len(raw)-8]
			if _, err := Inspect(t.Context(), f.s, f.request); err == nil {
				t.Fatalf("Resume accepted %s with a truncated gzip trailer", key)
			}
		})
	}
}

func TestLicenseBlockedOfferHandleAndReusePreservation(t *testing.T) {
	ctx := context.Background()

	// Gen 0 blocked after Prepare (no review tasks completed): Offer=true and Handle creates gen 1 with ReuseNative=false.
	f := newFixture(t)
	for k := range f.s.objects {
		if strings.Contains(k, "/review/") || strings.Contains(k, "/normalize/") || strings.Contains(k, "/group/") {
			delete(f.s.objects, k)
		}
	}
	block0, err := json.Marshal(cloudstage.LicenseBlock{
		SchemaVersion: cloudstage.LicenseBlockSchema,
		RunID:         runID,
		Generation:    0,
		Reason:        "trial_expired",
		AuthorID:      101,
		AuthorLogin:   "alice",
		RecordedAt:    "2026-11-28T12:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.s.objects["runs/"+runID+"/"+cloudstage.LicenseBlockPath(0)] = block0

	ok, err := f.controller.Offer(ctx, f.request, originalARN)
	if err != nil || !ok {
		t.Fatalf("gen-0 license_blocked Offer = (%v, %v), want (true, nil)", ok, err)
	}
	arn, err := f.controller.Handle(ctx, f.action)
	if err != nil || arn == "" || arn == originalARN {
		t.Fatalf("gen-0 Handle = (%q, %v), want non-empty new arn", arn, err)
	}
	gen1Req, err := cloudstage.DecodeExecutionInput([]byte(f.ex.input[arn]))
	if err != nil || gen1Req.Recovery == nil || gen1Req.Recovery.Generation != 1 {
		t.Fatalf("gen1Req = %+v, err=%v", gen1Req, err)
	}
	loaded1, _, err := f.controller.input(ctx, f.pr.r)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range loaded1.Providers {
		if p.ReuseNative {
			t.Fatalf("expected ReuseNative=false on gen-0 license block, got %+v", loaded1.Providers)
		}
	}

	// Repeated license_blocked at gen 1 preserves prior gen-0 partial work on gen 2!
	f2 := newFixture(t) // has native reviews complete except codex usage_limit (index 5)
	gen1ExecutionARN, err := f2.controller.Handle(ctx, f2.action)
	if err != nil || gen1ExecutionARN == "" {
		t.Fatalf("gen1 Handle = (%q, %v)", gen1ExecutionARN, err)
	}
	f2.ex.mu.Lock()
	f2.ex.status[gen1ExecutionARN] = st.ExecutionStatusSucceeded
	f2.ex.mu.Unlock()
	gen1Req2, err := cloudstage.DecodeExecutionInput([]byte(f2.ex.input[gen1ExecutionARN]))
	if err != nil {
		t.Fatal(err)
	}
	block1, _ := json.Marshal(cloudstage.LicenseBlock{
		SchemaVersion: cloudstage.LicenseBlockSchema,
		RunID:         runID,
		Generation:    1,
		Reason:        "subscription_expired",
		AuthorID:      101,
		AuthorLogin:   "alice",
		RecordedAt:    "2026-11-28T12:05:00Z",
	})
	f2.s.objects["runs/"+runID+"/"+cloudstage.LicenseBlockPath(1)] = block1
	f2.pr.r.LatestCheckID = 8
	ok, err = f2.controller.Offer(ctx, gen1Req2, gen1ExecutionARN)
	if err != nil || !ok {
		t.Fatalf("gen-1 license_blocked Offer = (%v, %v), want (true, nil)", ok, err)
	}
	act2 := f2.action
	act2.Generation = 1
	act2.CheckID = 8
	act2.Delivery = strings.Repeat("e", 64)
	arn2, err := f2.controller.Handle(ctx, act2)
	if err != nil || arn2 == "" || arn2 == gen1ExecutionARN {
		t.Fatalf("gen-1 Handle = (%q, %v), want non-empty gen2 arn", arn2, err)
	}
	gen2Req, err := cloudstage.DecodeExecutionInput([]byte(f2.ex.input[arn2]))
	if err != nil || gen2Req.Recovery == nil || gen2Req.Recovery.Generation != 2 {
		t.Fatalf("gen2Req = %+v, err=%v", gen2Req, err)
	}
	loaded2, _, err := f2.controller.input(ctx, f2.pr.r)
	if err != nil {
		t.Fatal(err)
	}
	wantReuse := []bool{true, true, true, true, true, false}
	if len(loaded2.Providers) != len(wantReuse) {
		t.Fatalf("gen2 Providers len = %d, want %d", len(loaded2.Providers), len(wantReuse))
	}
	for i := range wantReuse {
		if loaded2.Providers[i].ReuseNative != wantReuse[i] {
			t.Fatalf("gen2 ReuseNative[%d] = %v, want %v (full=%+v)", i, loaded2.Providers[i].ReuseNative, wantReuse[i], loaded2.Providers)
		}
	}
}
