package reviewindex_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/jackc/pgx/v5"
)

const testBucket = "mar-index-test"
const testAWS = "arn:aws:"
const testRegion = ":us-east-1:123456789012:"
const clusterARN = testAWS + "ecs" + testRegion + "cluster/review-test"

var origin = time.Date(2026, 11, 22, 14, 0, 0, 0, time.UTC)

func database(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	baseURL := postgres.URLFromEnv()
	if baseURL == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(baseURL)
	if err != nil {
		t.Fatal("invalid MAR_DATABASE_URL")
	}
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("qualification database unavailable")
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	name := "mar_index_test_" + hex.EncodeToString(id)
	quoted := pgx.Identifier{name}.Sanitize()
	t.Logf("disposable database %s", name)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := admin.Close(closeCtx); err != nil {
			t.Error(err)
		}
	})
	execSQL(t, admin, "CREATE DATABASE "+quoted)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if _, err := admin.Exec(closeCtx, "DROP DATABASE "+quoted); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	connCtx, connCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer connCancel()
	conn, err := pgx.ConnectConfig(connCtx, cfg)
	if err != nil {
		t.Fatal("disposable database unavailable")
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := conn.Close(closeCtx); err != nil {
			t.Error(err)
		}
	})
	// pgx's original connection string does not reflect changes to Config.
	// Derive the database URL from the same qualification URL instead.
	disposable, err := url.Parse(baseURL)
	if err != nil || (disposable.Scheme != "postgres" && disposable.Scheme != "postgresql") {
		t.Fatal("qualification URL cannot select a disposable database")
	}
	disposable.Path = "/" + name
	q := disposable.Query()
	q.Del("dbname")
	q.Del("database")
	disposable.RawQuery = q.Encode()
	return disposable.String(), conn
}

func execSQL(t *testing.T, c *pgx.Conn, query string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func get[T any](t *testing.T, c *pgx.Conn, want T, query string, args ...any) {
	t.Helper()
	var value T
	if err := c.QueryRow(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(value, want) {
		t.Fatalf("%s returned %#v, want %#v", query, value, want)
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fixtureStore lets the real stage writers retain ordinary files for the
// loader. Only this test writer implements the write side of artifacts.Store.
type fixtureStore struct{ dir string }

func (s fixtureStore) path(key string) string                   { return filepath.Join(s.dir, filepath.FromSlash(key)) }
func (s fixtureStore) HeadBucket(context.Context, string) error { return nil }
func (s fixtureStore) PutImmutable(_ context.Context, _, key string, src io.Reader, size int64, sum, _ string) error {
	b, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	n, h := artifacts.HashBytes(b)
	if n != size || h != sum {
		return artifacts.ErrIntegrity
	}
	p := s.path(key)
	if err = os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return artifacts.ErrAlreadyExists
	}
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}
func (s fixtureStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	_, err := os.Stat(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s fixtureStore) GetExact(_ context.Context, _, key string, dst io.Writer, max int64) (int64, string, error) {
	b, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return 0, "", fixtureNotFound{err}
	}
	if err != nil {
		return 0, "", err
	}
	n, h := artifacts.HashBytes(b)
	if n > max {
		return 0, "", artifacts.ErrSizeLimit
	}
	_, err = dst.Write(b)
	return n, h, err
}

type fixtureNotFound struct{ error }

func (e fixtureNotFound) Unwrap() error     { return e.error }
func (fixtureNotFound) HTTPStatusCode() int { return 404 }

func (s fixtureStore) GetVerified(ctx context.Context, bucket, key string, dst io.Writer, size int64, sum string) error {
	var b bytes.Buffer
	n, h, err := s.GetExact(ctx, bucket, key, &b, size)
	if err != nil {
		return err
	}
	if n != size || h != sum {
		return artifacts.ErrIntegrity
	}
	_, err = b.WriteTo(dst)
	return err
}

func put(t *testing.T, s fixtureStore, key string, b []byte) manifests.ObjectIdentity {
	t.Helper()
	n, h := artifacts.HashBytes(b)
	if err := s.PutImmutable(t.Context(), testBucket, key, bytes.NewReader(b), n, h, "application/json"); err != nil {
		t.Fatal(err)
	}
	return manifests.ObjectIdentity{Path: key, SizeBytes: n, SHA256: h}
}

func runKey(run, rel string) string { return "runs/" + run + "/" + rel }

func start(t *testing.T, s fixtureStore, mode string, providers ...string) hosted.ExecutionInput {
	t.Helper()
	opts := hosted.StartOptions{Repository: "test-owner/sample", PullNumber: 42, Bucket: testBucket, Providers: providers}
	switch mode {
	case "fixture":
		opts.Fixture = true
	case "canary":
		opts.ResumeCanary = true
		opts.Settings = &reviewsettings.Snapshot{RepositoryID: 112, Settings: reviewsettings.Defaults()}
	case "configured":
		opts.Settings = &reviewsettings.Snapshot{RepositoryID: 112, Settings: reviewsettings.Defaults()}
	}
	i, err := hosted.NewExecutionInput(opts)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "fixture" && mode != "pre-recorder" {
		i.Deployment = retainDeployment(t, s)
	}
	if _, err = hosted.EncodeExecution(t.Context(), i, s); err != nil {
		t.Fatal(err)
	}
	return i
}

func host(t *testing.T, s fixtureStore) cloudstage.Host {
	return cloudstage.Host{Store: s, PrepareRoot: t.TempDir(), Now: func() time.Time { return origin }, Lookup: func(string) (string, bool) { return "", false }}
}

func prepareRun(t *testing.T, s fixtureStore, i hosted.ExecutionInput, description bool) stage.LoadedRun {
	t.Helper()
	h := host(t, s)
	if _, err := cloudstage.FixturePrepare(t.Context(), encode(t, i), h); err != nil {
		t.Fatal(err)
	}
	m, err := stage.LoadRunManifest(t.Context(), s, testBucket, i.RunID)
	if err != nil {
		t.Fatal(err)
	}
	// Construct the historical layout from the same verified fixture inputs.
	put(t, s, runKey(i.RunID, "run-manifest.json"), m.Raw)
	diff, err := os.ReadFile(filepath.Join(h.PrepareRoot, "prepare", "diff.patch"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, runKey(i.RunID, "diff.patch"), diff)
	var snapshot string
	for _, pin := range m.Manifest.Artifacts {
		if pin.Path == "checkout.tar.gz" {
			snapshot, err = artifacts.SnapshotKey(i.RunID, pin.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if err := os.Rename(s.path(snapshot), s.path(runKey(i.RunID, "checkout.tar.gz"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.path(runKey(i.RunID, artifacts.PrepareResultPath))); err != nil {
		t.Fatal(err)
	}
	if description {
		r := reviewrecord.ProjectDescription(map[string]any{"title": "Synthetic review", "user": map[string]any{"id": float64(17), "login": "review-author"}, "head": map[string]any{"ref": "topic"}, "base": map[string]any{"ref": "main"}})
		r.ObservedAt = origin
		r.RunManifest = manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: m.Size, SHA256: m.SHA256}
		put(t, s, runKey(i.RunID, reviewrecord.DescriptionPath), encode(t, r))
	}
	return m
}

type workflow struct {
	machine, run    string
	generation      int64
	admissionResult string
	events          []types.HistoryEvent
}

func (w *workflow) event(kind types.HistoryEventType, previous int64) *types.HistoryEvent {
	id := int64(len(w.events) + 1)
	clock := origin.Add(time.Duration(id) * time.Second)
	w.events = append(w.events, types.HistoryEvent{Id: id, PreviousEventId: previous, Type: kind, Timestamp: &clock})
	return &w.events[len(w.events)-1]
}
func (w *workflow) entered(kind types.HistoryEventType, name string, previous int64) int64 {
	e := w.event(kind, previous)
	e.StateEnteredEventDetails = &types.StateEnteredEventDetails{Name: aws.String(w.machine + name)}
	return e.Id
}
func (w *workflow) launchTask(name string, previous int64, task string) (int64, int64) {
	entry := w.entered(types.HistoryEventTypeTaskStateEntered, name, previous)
	sched := w.event(types.HistoryEventTypeTaskScheduled, entry).Id
	prev := sched
	if task != "" {
		e := w.event(types.HistoryEventTypeTaskSubmitted, prev)
		e.TaskSubmittedEventDetails = &types.TaskSubmittedEventDetails{ResourceType: aws.String("ecs"), Output: aws.String(fmt.Sprintf(`{"TaskArn":%q}`, task))}
		prev = e.Id
	}
	return sched, prev
}

func (w *workflow) task(name string, previous int64, task, digest, mode, fail string) (int64, int64) {
	sched, prev := w.launchTask(name, previous, task)
	if fail != "" {
		e := w.event(types.HistoryEventTypeTaskSubmitFailed, prev)
		e.TaskSubmitFailedEventDetails = &types.TaskSubmitFailedEventDetails{Error: &fail}
		return sched, e.Id
	}
	e := w.event(types.HistoryEventTypeTaskSucceeded, prev)
	if digest != "" {
		e.TaskSucceededEventDetails = &types.TaskSucceededEventDetails{ResourceType: aws.String("ecs"),
			Output: aws.String(fmt.Sprintf(`{"task_arn":%q,"run_id":%q,"stage":%q,"committed_result_sha256":%q}`, task, w.run, mode, digest))}
	}
	return sched, e.Id
}
func (w *workflow) iteration(previous int64, index int32) int64 {
	e := w.event(types.HistoryEventTypeMapIterationStarted, previous)
	e.MapIterationStartedEventDetails = &types.MapIterationEventDetails{Index: index}
	return e.Id
}
func (w *workflow) wait(name string, prev int64) int64 {
	entry := w.entered(types.HistoryEventTypeWaitStateEntered, name, prev)
	e := w.event(types.HistoryEventTypeWaitStateExited, entry)
	e.StateExitedEventDetails = &types.StateExitedEventDetails{Name: aws.String(w.machine + name)}
	return e.Id
}
func (w *workflow) arn() string {
	name := w.run
	if w.generation != 0 {
		name = fmt.Sprintf("resume-%s-%d", w.run, w.generation)
	}
	return testAWS + "states" + testRegion + "execution:" + w.machine + "Physical:" + name
}
func (w *workflow) end(t *testing.T, s fixtureStore, i hosted.ExecutionInput, status types.ExecutionStatus, previous int64) string {
	t.Helper()
	end := types.HistoryEventTypeExecutionSucceeded
	switch status {
	case types.ExecutionStatusFailed:
		end = types.HistoryEventTypeExecutionFailed
	case types.ExecutionStatusAborted:
		end = types.HistoryEventTypeExecutionAborted
	}
	terminal := w.event(end, previous)
	if end == types.HistoryEventTypeExecutionFailed {
		terminal.ExecutionFailedEventDetails = &types.ExecutionFailedEventDetails{Error: aws.String("States.TaskFailed")}
	} else if w.admissionResult != "" {
		terminal.ExecutionSucceededEventDetails = &types.ExecutionSucceededEventDetails{Output: aws.String(string(encode(t, w.admissionResult)))}
	}
	rec := recorder.NewExecutionHistory(clusterARN, status, terminal.Timestamp.UnixMilli())
	if err := rec.Add(&sfn.GetExecutionHistoryOutput{Events: w.events}); err != nil {
		t.Fatal(err)
	}
	name := w.arn()[strings.LastIndexByte(w.arn(), ':')+1:]
	r, err := recorder.DeriveExecutionEnd(&sfn.DescribeExecutionOutput{ExecutionArn: aws.String(w.arn()), Name: &name,
		StateMachineArn: aws.String(testAWS + "states" + testRegion + "stateMachine:" + w.machine + "Physical"),
		StartDate:       &origin, Input: aws.String(string(encode(t, i)))}, rec)
	if err != nil {
		t.Fatal(err)
	}
	key := recorder.ExecutionEndKey(w.run, w.generation, *r.RedriveCount)
	raw := encode(t, r)
	if _, err = recorder.DecodeExecutionEnd(raw, w.run, w.generation, *r.RedriveCount); err != nil {
		t.Fatal(err)
	}
	put(t, s, key, raw)
	return key
}

func taskARN(i int) string {
	return fmt.Sprintf("%secs%stask/review-test/%032x", testAWS, testRegion, i)
}

func fullStop(t *testing.T, s fixtureStore, task, execution string) {
	t.Helper()
	zero := 0
	start, stop := origin.Add(time.Second), origin.Add(3*time.Second)
	pull := origin.Add(700 * time.Millisecond)
	r := taskproof.StopReport{SchemaVersion: taskproof.StopReportSchema, Cluster: clusterARN, Task: task, Group: execution,
		Definition: testAWS + "ecs" + testRegion + "task-definition/model:1", StopCode: aws.String("EssentialContainerExited"),
		ExitCode: &zero, StoppedAt: stop, StartedAt: &start, PullStartedAt: &pull, PullStoppedAt: &start,
		Unavailable: map[string]string{"created_at": "not_reported", "stopping_at": "not_reported", "stopped_reason": "not_categorised", "container_reason": "not_reported"}}
	raw := encode(t, r)
	if _, err := taskproof.DecodeStopReport(raw, clusterARN, task, execution); err != nil {
		t.Fatal(err)
	}
	put(t, s, taskproof.ReportKey(task), raw)
}

func callDigest(t *testing.T, s fixtureStore, mode string, req any) string {
	t.Helper()
	got, err := cloudstage.CompletionResult(t.Context(), mode, encode(t, req), s)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func runLoad(t *testing.T, url string, s fixtureStore, rebuild bool) reviewindex.Report {
	t.Helper()
	report, err := reviewindex.Load(t.Context(), url, s.dir, rebuild)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func hasIssue(t *testing.T, r reviewindex.Report, key, reason string) {
	t.Helper()
	if !slices.ContainsFunc(append(slices.Clone(r.Issues), r.Unrecognized...), func(i reviewindex.Issue) bool { return (i.Key == key || i.SourceKey == key) && i.Reason == reason }) {
		t.Fatalf("missing %s for %s in %+v %+v", reason, key, r.Issues, r.Unrecognized)
	}
}

func retainDeployment(t *testing.T, s fixtureStore) *manifests.FixedObjectIdentity {
	t.Helper()
	return retainDeploymentFor(t, s, true)
}

func retainDeploymentFor(t *testing.T, s fixtureStore, recorderPresent bool) *manifests.FixedObjectIdentity {
	t.Helper()
	snap := deployment.Snapshot{SchemaVersion: 1, ImageRepository: "example.invalid/mar",
		Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"review": {Definition: testAWS + "ecs" + testRegion + "task-definition/model:1", Image: "trusted", CPU: 1024, MemoryMiB: 2048, TimeoutSeconds: 600}},
		Functions: map[string]deployment.Function{"prepare": {MemoryMiB: 512, TimeoutSeconds: 60}},
		Workflow:  deployment.Workflow{TimeoutSeconds: 3600, ProviderConcurrency: reviewsettings.MaxEnabledReviewers, PlatformVersion: "1.4.0"}}
	if recorderPresent {
		snap.Functions["recorder"] = deployment.Function{MemoryMiB: 512, TimeoutSeconds: 60}
	}
	ref, err := deployment.Retain(t.Context(), s, testBucket, snap)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

type modelWarnings struct{ evidence reviewer.EvidenceConfig }

func (m modelWarnings) Run(ctx context.Context, req findings.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	var in struct {
		Findings []struct {
			ID string `json:"id"`
		} `json:"findings"`
	}
	if err = json.Unmarshal(b, &in); err != nil {
		return err
	}
	if len(in.Findings) != 2 {
		return fmt.Errorf("expected two findings, got %d", len(in.Findings))
	}
	a, bID := in.Findings[0].ID, in.Findings[1].ID
	result := findings.Consolidation{Groups: []findings.FindingGroup{{Members: []string{a, bID}, Representative: a, Rationale: "Same synthetic passage."}},
		Warnings: []findings.FidelityWarning{{FindingID: bID, Reason: "Synthetic wording differs."}}}
	b, err = json.Marshal(result)
	if err != nil {
		return err
	}
	cfg := m.evidence
	cfg.Provider, cfg.Model, cfg.Reasoning, cfg.Operation, cfg.Result = req.Agent, req.Model, req.Reasoning, string(req.Operation), req.Evidence
	cfg.Sealed.Call = req.Sequence
	seq := (reviewer.Config{Evidence: &cfg}).NewProcessSequence(ctx)
	seq.Snapshot("fixture-output", b)
	_ = seq.Finish(nil)
	return os.WriteFile(req.OutputPath, b, 0600)
}

func provider(t *testing.T, s fixtureStore, i hosted.ExecutionInput, p cloudstage.ProviderWork, m stage.LoadedRun, usage bool) {
	t.Helper()
	providerWith(t, s, i, p, m, usage, true, nil)
}

// providerWith commits a provider attempt through the stage writer. A failed
// attempt has no native output. edit changes the retained evidence index.
func providerWith(t *testing.T, s fixtureStore, i hosted.ExecutionInput, p cloudstage.ProviderWork, m stage.LoadedRun, usage, succeed bool, edit func(*reviewer.EvidenceIndex)) {
	t.Helper()
	providerWithCapture(t, s, i, p, m, usage, succeed, edit, nil)
}

// providerWithCapture is providerWith with a final change to the encoded
// evidence index, which the attempt then pins.
func providerWithCapture(t *testing.T, s fixtureStore, i hosted.ExecutionInput, p cloudstage.ProviderWork, m stage.LoadedRun, usage, succeed bool,
	edit func(*reviewer.EvidenceIndex), rewrite func([]byte) []byte) {
	t.Helper()
	sel := containerrun.Defaults[p.Provider]
	if i.Settings != nil {
		item, _ := i.Settings.Settings.FindInstance(p.ReviewerKey())
		sel = item.Selection
	}
	a := stage.NewProviderManifest(i.RunID, p.Provider, p.ProviderAttemptID, sel.Model, sel.Reasoning, m.SHA256, m.Size, origin)
	a.ReviewerID = p.ReviewerKey()
	pID := p.ProviderAttemptID
	a.ReviewIntensity = sel.ReviewIntensity
	if usage {
		stopped := origin.Add(700 * time.Millisecond)
		sum := reviewer.CodexTokenUsage{InputTokens: 5, OutputTokens: 2, TotalTokens: 7}
		zero := int64(0)
		c := reviewer.EvidenceIndex{Version: "execution-evidence.v1", Provider: p.Provider, Model: sel.Model, Reasoning: sel.Reasoning, ReviewIntensity: sel.ReviewIntensity,
			Operation: "review", Outcome: "success", NativeVersion: "1.2.3", Started: origin, Finished: stopped, CaptureFinished: stopped,
			NativeStarted: &origin, NativeFinished: &origin, NativeElapsedMS: &zero, Complete: true, Chunks: []reviewer.EvidenceChunk{}, Unavailable: []string{}}
		if p.Provider == reviewer.Codex {
			c.CodexReviewUsage = &reviewer.CodexReviewUsage{Status: "complete", RequestCount: 1, Observed: &sum, Total: &sum}
		} else {
			c.MuseReviewUsage = &reviewer.MuseReviewUsage{Status: "partial", Reasons: []string{"capture_incomplete", "session_incomplete"},
				RequestCount: 1, Observed: &sum, Models: []reviewer.MuseModelUsage{{Model: "vendor/resolved-model", RequestCount: 1, Observed: sum}}}
		}
		if edit != nil {
			edit(&c)
		}
		rel := strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, pID), "manifest.json") + "evidence/native/index.json"
		body := encode(t, c)
		if rewrite != nil {
			body = rewrite(body)
		}
		ref := put(t, s, runKey(i.RunID, rel), body)
		a.ExecutionEvidence = &reviewer.EvidenceReference{Path: rel, SHA256: ref.SHA256, SizeBytes: ref.SizeBytes, Complete: c.Complete, Gap: c.Gap}
	}
	a.Outcome, a.Classification, a.CheckoutIntegrity = "failed", string(reviewer.InvalidOutput), "clean"
	a.CompletedAt = origin.Format(time.RFC3339)
	if succeed {
		native := []byte("README wording may surprise a maintainer in this fixture.\n\nThe remaining change looks consistent with the intended update.\n")
		ref := put(t, s, runKey(i.RunID, manifests.ProviderOutputPath(p.Provider, pID)), native)
		a.NativeOutput = &manifests.RetainedObject{Path: "native-output", SizeBytes: ref.SizeBytes, SHA256: ref.SHA256}
		a.Outcome, a.Classification = "success", string(reviewer.Success)
	}
	raw, err := stage.EncodeAttempt(a)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, runKey(i.RunID, manifests.ProviderAttemptPath(p.Provider, pID)), raw)
}

func normalizeFixture(t *testing.T, s fixtureStore, i hosted.ExecutionInput, p cloudstage.ProviderWork) cloudstage.NormalizeRequest {
	t.Helper()
	req := cloudstage.NormalizeRequest{RunID: i.RunID, Bucket: testBucket, ReviewerID: p.ReviewerKey(), Provider: p.Provider,
		ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: i.ConsolidationAttemptID, Fixture: true}
	if out, err := cloudstage.Normalize(t.Context(), encode(t, req), host(t, s)); err != nil || out.Classification != "success" {
		t.Fatalf("fixture normalization: %+v %v", out, err)
	}
	return req
}

func completeRun(t *testing.T, s fixtureStore) hosted.ExecutionInput {
	t.Helper()
	return completeRunMode(t, s, "deployed", reviewer.Codex, reviewer.Muse)
}

func completeRunMode(t *testing.T, s fixtureStore, mode string, providers ...string) hosted.ExecutionInput {
	t.Helper()
	i := start(t, s, mode, providers...)
	m := prepareRun(t, s, i, true)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	wait := w.wait("NormalizeRetryWait1", first)
	var selected []stage.ProviderAttemptIdentity
	var tasks []string
	for index, p := range i.Providers {
		provider(t, s, i, p, m, true)
		x := normalizeFixture(t, s, i, p)
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: p.Provider, ReviewerID: p.ReviewerID, AttemptID: p.ProviderAttemptID})
		branch := w.iteration(wait, int32(index))
		call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
		task := taskARN(10 + index)
		tasks = append(tasks, task)
		state := strings.ToUpper(p.Provider[:1]) + p.Provider[1:] + "Review1"
		_, reviewed := w.task(state, branch, task, callDigest(t, s, "review", call), "review", "")
		task = taskARN(20 + index)
		tasks = append(tasks, task)
		w.task("Extract", reviewed, task, callDigest(t, s, "extract", x), "extract", "")
	}
	schemas, err := findings.LoadOperationSchemas("../../schemas")
	if err != nil {
		t.Fatal(err)
	}
	resultPath := manifests.ConsolidateResultPath(i.ConsolidationAttemptID)
	capture := &reviewer.StepCapture{Path: resultPath, Identity: agentoutput.Invocation{Local: "localcapture0001"}}
	evidence := reviewer.EvidenceConfig{Store: s, Bucket: testBucket, Prefix: runKey(i.RunID, reviewer.StepCapturePath(resultPath)),
		Sealed: &reviewer.SealedCaptureConfig{Step: capture}}
	n := stage.ExecuteConsolidate(t.Context(), stage.ConsolidateRequest{Store: s, Bucket: testBucket, RunID: i.RunID, ConsolidationAttemptID: i.ConsolidationAttemptID,
		Providers: selected, FindingsAgent: modelWarnings{evidence: evidence}, Capture: capture, Schemas: schemas, WorkDir: t.TempDir(), Now: func() time.Time { return origin }})
	if n.Err != nil || len(n.Warnings) != 1 {
		t.Fatalf("fixture consolidation: %+v", n)
	}
	request := cloudstage.ConsolidateRequest{RunID: i.RunID, Bucket: testBucket, Repository: i.Repository, PullNumber: i.PullNumber, ConsolidationAttemptID: i.ConsolidationAttemptID, Providers: i.Providers}
	task := taskARN(30)
	tasks = append(tasks, task)
	_, done := w.task("Normalize", w.events[len(w.events)-1].Id, task, callDigest(t, s, "normalize", request), "normalize", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	for _, task := range tasks {
		fullStop(t, s, task, w.arn())
	}
	return i
}

func TestRedrivenNormalizeLaunchAttribution(t *testing.T) {
	for _, binding := range []string{"callback", "result task", "none"} {
		t.Run(binding, func(t *testing.T) {
			url, c := database(t)
			s := fixtureStore{t.TempDir()}
			i := start(t, s, "deployed", reviewer.Codex)
			m := prepareRun(t, s, i, true)
			work := i.Providers[0]
			provider(t, s, i, work, m, true)

			w := workflow{machine: "ReviewMachine", run: i.RunID}
			branch := w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0)
			reviewTask, stoppedTask, committedTask := taskARN(10), taskARN(20), taskARN(21)
			_, reviewed := w.task("CodexReview1", branch, reviewTask, "", "review", "")
			firstSchedule, submitted := w.launchTask("Extract", reviewed, stoppedTask)
			firstEnd := w.end(t, s, i, types.ExecutionStatusAborted, submitted)

			redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
			req := normalizeFixture(t, s, i, work)
			folder := manifests.NormalizePrefix(work.ReviewerKey(), i.ConsolidationAttemptID)
			key := runKey(i.RunID, manifests.NormalizeResultPath(work.ReviewerKey(), i.ConsolidationAttemptID))
			var digest string
			switch binding {
			case "callback":
				digest = callDigest(t, s, "extract", req)
			case "result task":
				result, err := manifests.DecodeNormalizeResult(storedBytes(t, s, key))
				if err != nil {
					t.Fatal(err)
				}
				result.Measurements.Task = &telemetry.TaskTiming{Version: "task-timing.v1", TaskARN: committedTask}
				result.Measurements.TaskUnavailable = ""
				body, err := result.EncodeCommit(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.path(key), body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			secondSchedule, done := w.task("Extract", w.iteration(redrive, 0), committedTask, digest, "extract", "")
			secondEnd := w.end(t, s, i, types.ExecutionStatusSucceeded, done)
			for _, task := range []string{reviewTask, stoppedTask, committedTask} {
				fullStop(t, s, task, w.arn())
			}
			report := runLoad(t, url, s, false)
			if binding == "none" {
				hasIssue(t, report, runKey(i.RunID, folder), "ambiguous_attempt")
				get(t, c, true, `SELECT task_arn IS NULL AND schedule_event_id IS NULL
					AND unavailable->>'outcome'='ambiguous_attempt'
					FROM mar_index.steps WHERE kind='normalize'`)
				return
			}
			for _, issue := range report.Issues {
				if strings.HasPrefix(issue.Key, runKey(i.RunID, folder)) {
					t.Fatalf("unexpected Normalize coverage issue: %+v", issue)
				}
			}
			get(t, c, true, `SELECT generation=0 AND launch_ordinal=0 AND step_folder=$1
				AND task_arn=$2 AND schedule_event_id=$3 AND outcome='success'
				AND sources @> jsonb_build_array(jsonb_build_object('key', $4::text),
					jsonb_build_object('key', $5::text), jsonb_build_object('key', $6::text))
				FROM mar_index.steps WHERE kind='normalize'`, folder, committedTask, secondSchedule, firstEnd, secondEnd, key)
			get(t, c, 0, `SELECT count(*) FROM mar_index.timing WHERE timing_key=$1`, fmt.Sprintf("workflow/%d", firstSchedule))
		})
	}
}

func TestCompleteReviewAndRebuild(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	r := runLoad(t, url, s, false)
	want := map[string]int{"reviews": 1, "pull_requests": 1, "executions": 1, "steps": 5, "timing": 23, "token_use": 3, "findings": 4, "warnings": 1, "publish_results": 0, "load_state": 1, "schema_version": 1}
	if !reflect.DeepEqual(r.Rows["all"], want) {
		t.Fatalf("rows=%v, issues=%+v", r.Rows["all"], r.Issues)
	}
	if r.Runs["real"].Found != 1 || len(r.Open) != 0 {
		t.Fatalf("complete real run coverage: %+v", r)
	}
	get(t, c, true, `SELECT NOT automatic AND NOT fixture AND repository_id=1 AND pull_number=42
		AND title='Synthetic review' AND author_id=17 AND pr_metadata_source='github_preparation' FROM mar_index.reviews`)
	get(t, c, true, `SELECT ran AND record_complete AND redrive_count=0 AND deployment_sha256=$1 FROM mar_index.executions`, i.Deployment.SHA256)
	get(t, c, 5, `SELECT count(*) FROM mar_index.steps WHERE container_exit_code=0 AND stop_code='EssentialContainerExited'
		AND jsonb_typeof(sources)='array'`)
	get(t, c, 2, `SELECT count(*) FROM mar_index.findings WHERE kind='context' AND path IS NULL AND unavailable->>'path'='not_recorded_in_layout'`)
	get(t, c, 2, `SELECT count(*) FROM mar_index.findings WHERE kind='finding' AND start_byte=0`)
	get(t, c, false, `SELECT selected FROM mar_index.warnings`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.token_use WHERE status='complete' AND request_count=1 AND model IS NULL AND total->>'total_tokens'='7'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.token_use WHERE model_key='model/vendor/resolved-model' AND observed->>'total_tokens'='7' AND total IS NULL`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.token_use WHERE status='partial' AND total IS NULL AND unavailable->>'total'='capture_incomplete'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE scope='execution' AND kind='ReviewMachineNormalizeRetryWait1' AND step_folder IS NULL AND elapsed_ms=1000`)
	get(t, c, 2, `SELECT count(*) FROM mar_index.timing WHERE scope='step' AND kind='native' AND elapsed_ms=0`)
	for _, work := range i.Providers {
		if work.Provider == reviewer.Muse {
			evidence := strings.TrimSuffix(manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID), "manifest.json") + "evidence/native/index.json"
			hasIssue(t, r, runKey(i.RunID, evidence), "session_incomplete")
		}
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews r, jsonb_array_elements(r.sources) s
		WHERE s->>'key'=$1 AND s->>'sha256' ~ '^[0-9a-f]{64}$'`, runKey(i.RunID, "review-description.json"))
	old := r.Rows["all"]
	r = runLoad(t, url, s, true)
	if !reflect.DeepEqual(old, r.Rows["all"]) || r.Runs["all"].Loaded != 1 {
		t.Fatalf("rebuild: %+v", r.Runs)
	}
}

func TestLoadProjectsPublishResultAndHistoricalTiming(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	current := start(t, s, "real", reviewer.Codex)
	old := start(t, s, "real", reviewer.Grok)
	w := workflow{machine: "ReviewMachine", run: old.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	scheduled, done := w.task("Finalize", first, taskARN(71), "", "", "")
	w.events[scheduled].TaskSubmittedEventDetails.Output = aws.String("{}")
	w.end(t, s, old, types.ExecutionStatusSucceeded, done)
	event := func(run, name string) map[string]any {
		return map[string]any{"version": "stage-timing.v1", "run_id": run, "stage": "finalize", "name": name,
			"phase": "completed", "time": origin, "elapsed_ms": 14}
	}
	putJSON := func(run, name string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		put(t, s, runKey(run, name), body)
	}
	const newKey = "publish/1-2/result.json"
	req := event(current.RunID, "github_query")
	req["duration_ms"], req["request_id"] = 8, "test-request"
	putJSON(current.RunID, newKey, map[string]any{
		"schema_version": "publish-result.v1", "run_id": current.RunID, "generation": 1, "redrive_count": 2,
		"outcome": "published", "classification": "success", "github_review_id": 451, "history_run_id": current.RunID,
		"marker": fmt.Sprintf(`<!-- mar-review run="%s" -->`, current.RunID), "inline_comments": 0, "source_findings": 2,
		"measurements": map[string]any{"events": []any{req, event(current.RunID, "stage")},
			"task": map[string]any{"version": "task-timing.v1", "TaskARN": taskARN(70), "PullStartedAt": origin}},
		"resources": map[string]any{"sample_count": 3},
	})
	const oldTiming = "finalization/timing/abcdefghijklmnop"
	oldPhase := event(old.RunID, "database_history_write")
	oldPhase["duration_ms"] = 13
	putJSON(old.RunID, oldTiming+"/0001.json", oldPhase)
	putJSON(old.RunID, oldTiming+"/0002.json", event(old.RunID, "stage"))
	putJSON(old.RunID, oldTiming+"/task.json", map[string]any{
		"version": "task-timing.v1", "TaskARN": taskARN(71), "PullStartedAt": origin,
	})
	r := runLoad(t, url, s, false)
	if r.Rows["all"]["publish_results"] != 2 {
		t.Fatalf("publish coverage: %+v", r)
	}
	get(t, c, true, `SELECT generation=1 AND redrive_count=2 AND outcome='published' AND classification='success' AND github_review_id=451
		AND history_run_id=run_id AND inline_comments=0 AND source_findings=2 AND task->>'TaskARN'=$2
		AND resources->>'sample_count'='3' AND events->0->>'request_id'='test-request'
		AND fixture_review_id IS NULL AND github_review_url IS NULL AND publisher_login IS NULL AND finalized_at IS NULL
		FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$3`, current.RunID, taskARN(70), newKey)
	get(t, c, true, `SELECT outcome IS NULL AND github_review_id IS NULL AND task->>'TaskARN'=$2
		AND events->0->>'duration_ms'='13' AND events->1->>'name'='stage'
		AND generation IS NULL AND redrive_count IS NULL AND unavailable->>'generation'='unattributed'
		FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$3`, old.RunID, taskARN(71), oldTiming)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND kind='publish' AND task_arn IS NULL`, old.RunID)
	if slices.ContainsFunc(r.Issues, func(i reviewindex.Issue) bool {
		return i.RunID == old.RunID && strings.HasPrefix(i.Key, runKey(old.RunID, "publish/"))
	}) {
		t.Fatalf("pre-release Publish was reported as missing a result: %+v", r.Issues)
	}

	// Legacy timing from a distinct invocation is allowed on the same run.
	putJSON(current.RunID, oldTiming+"/task.json", map[string]any{"version": "task-timing.v1", "TaskARN": taskARN(71)})
	r = runLoad(t, url, s, false)
	if r.Rows["all"]["publish_results"] != 3 {
		t.Fatalf("mixed layout coverage: %+v", r)
	}
	// A second layout for the same ECS task cannot silently shadow it.
	const conflict = "finalization/timing/bcdefghijklmnopq"
	putJSON(current.RunID, conflict+"/task.json", map[string]any{"version": "task-timing.v1", "TaskARN": taskARN(70)})
	r = runLoad(t, url, s, false)
	hasIssue(t, r, runKey(current.RunID, newKey), "ambiguous_attempt")
	get(t, c, 0, `SELECT count(*) FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$2`, current.RunID, newKey)
}

func TestLoadPublishMatchesEarlierLaunchAndChecksMissingResumeResult(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	original := workflow{machine: "ReviewMachine", run: i.RunID}
	_, done := original.task("Finalize", original.event(types.HistoryEventTypeExecutionStarted, 0).Id, taskARN(73), "", "", "")
	original.end(t, s, i, types.ExecutionStatusSucceeded, done)
	const legacy = "finalization/timing/abcdefghijklmnop"
	put(t, s, runKey(i.RunID, legacy+"/task.json"), encode(t, map[string]any{
		"version": "task-timing.v1", "TaskARN": taskARN(73),
	}))

	input := encode(t, i)
	size, sum := artifacts.HashBytes(input)
	i.StoredInputPath = cloudstage.RecoveryInputPath(1)
	i.ConsolidationAttemptID = "newnormalization"
	i.Recovery = &cloudstage.RecoveryReference{RequestedBy: 21, Generation: 1,
		OriginalInput: manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum},
		PreviousInput: manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: size, SHA256: sum}}
	put(t, s, runKey(i.RunID, i.StoredInputPath), encode(t, i))

	resume := workflow{machine: "ReviewMachine", run: i.RunID, generation: 1}
	// Include two observed launches in redrive zero. Task identity can only
	// be checked against the attempt, since sequence alone does not bind it.
	_, done = resume.task("Finalize", resume.event(types.HistoryEventTypeExecutionStarted, 0).Id, taskARN(74), "", "", "States.TaskFailed")
	_, done = resume.task("FinalizeRetry2", done, taskARN(75), "", "", "States.TaskFailed")
	resume.end(t, s, i, types.ExecutionStatusFailed, done)
	redrive := resume.event(types.HistoryEventTypeExecutionRedriven, int64(len(resume.events))).Id
	_, done = resume.task("Finalize", redrive, taskARN(76), "", "", "States.TaskFailed")
	scheduled, done := resume.task("FinalizeRetry2", done, taskARN(77), "", "", "")
	resume.events[scheduled].TaskSubmittedEventDetails.Output = aws.String("{}")
	resume.end(t, s, i, types.ExecutionStatusSucceeded, done)

	result := map[string]any{
		"schema_version": "publish-result.v1", "run_id": i.RunID, "generation": 1, "redrive_count": 0,
		"outcome": "failed", "classification": "finalizer_failed", "failure_phase": "github",
		"measurements": map[string]any{
			"task": map[string]any{"version": "task-timing.v1", "TaskARN": taskARN(74)},
			"events": []any{map[string]any{"version": "stage-timing.v1", "run_id": i.RunID, "stage": "finalize",
				"name": "stage", "phase": "completed", "time": origin, "elapsed_ms": 14}},
		},
	}
	const present = "publish/1-0/result.json"
	const absent = "publish/1-1/result.json"
	const rejectedWithinTrace = legacy + "/0001.json"
	put(t, s, runKey(i.RunID, rejectedWithinTrace), []byte(`{"version":"invalid"}`))
	put(t, s, runKey(i.RunID, present), encode(t, result))
	r := runLoad(t, url, s, false)
	hasIssue(t, r, runKey(i.RunID, rejectedWithinTrace), "invalid_record")
	hasIssue(t, r, runKey(i.RunID, absent), "missing_object")
	get(t, c, true, `SELECT generation=1 AND redrive_count=0 AND task->>'TaskARN'=$3
		FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$2`, i.RunID, present, taskARN(74))
	get(t, c, true, `SELECT generation=0 AND redrive_count=0 FROM mar_index.publish_results
		WHERE run_id=$1 AND result_key=$2`, i.RunID, legacy)

	const rejected = "finalization/timing/bcdefghijklmnopq/task.json"
	put(t, s, runKey(i.RunID, rejected), []byte(`{"version":"task-timing.v1","TaskARN":"invalid"}`))
	r = runLoad(t, url, s, false)
	hasIssue(t, r, runKey(i.RunID, rejected), "invalid_record")
	if slices.ContainsFunc(r.Issues, func(issue reviewindex.Issue) bool {
		return issue.Key == runKey(i.RunID, absent)
	}) {
		t.Fatalf("rejected legacy evidence produced a Publish result gap: %+v", r.Issues)
	}

	result["redrive_count"] = 1
	result["schema_version"] = "publish-result.v2"
	result["outcome"], result["classification"] = "published", "success"
	result["github_review_id"], result["history_run_id"] = "451", i.RunID
	result["github_review_url"], result["publisher_login"], result["finalized_at"] = "https://example.invalid/reviews/451", "mar-test", "2026-11-22T12:00:00.123456Z"
	result["marker"] = fmt.Sprintf(`<!-- mar-review run="%s" -->`, i.RunID)
	delete(result, "failure_phase")
	task := result["measurements"].(map[string]any)["task"].(map[string]any)
	task["TaskARN"] = taskARN(77)
	put(t, s, runKey(i.RunID, absent), encode(t, result))
	_ = runLoad(t, url, s, false)
	get(t, c, true, `SELECT task->>'TaskARN'=$3 AND github_review_id=451 AND history_run_id=run_id
		AND fixture_review_id IS NULL AND github_review_url='https://example.invalid/reviews/451'
		AND publisher_login='mar-test' AND finalized_at='2026-11-22T12:00:00.123456Z'::timestamptz
		FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$2`, i.RunID, absent, taskARN(77))

	task["TaskARN"] = taskARN(74)
	if err := os.WriteFile(s.path(runKey(i.RunID, absent)), encode(t, result), 0600); err != nil {
		t.Fatal(err)
	}
	r = runLoad(t, url, s, false)
	hasIssue(t, r, runKey(i.RunID, absent), "hash_mismatch")
}

func TestLoadKeepsValidFixturePublicationWhenOtherResultsAreInvalid(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "fixture", reviewer.Codex)
	const path = "publish/0-0/result.json"
	const id = "4611686018427387905"
	const at = "2026-11-22T12:00:00.123456Z"
	reviewURL := "https://example.invalid/reviews/" + i.RunID
	valid := map[string]any{
		"schema_version": "publish-result.v2", "run_id": i.RunID, "generation": 0, "redrive_count": 0,
		"outcome": "skipped", "classification": "success", "fixture": true, "history_run_id": i.RunID,
		"github_review_id": id, "github_review_url": reviewURL, "publisher_login": "fixture", "finalized_at": at,
		"marker": fmt.Sprintf(`<!-- mar-review run="%s" -->`, i.RunID),
		"measurements": map[string]any{"events": []any{map[string]any{
			"version": "stage-timing.v1", "run_id": i.RunID, "stage": "finalize", "name": "stage",
			"phase": "completed", "time": origin, "elapsed_ms": 14,
		}}},
	}
	put(t, s, runKey(i.RunID, path), encode(t, valid))
	var invalidKeys []string
	for n, bad := range []struct{ key, value string }{
		{"github_review_url", "https://example.invalid/\x00review"},
		{"publisher_login", "fixture\x00"},
		{"finalized_at", "0000-01-01T00:00:00Z"},
	} {
		result := maps.Clone(valid)
		result["redrive_count"], result[bad.key] = n+1, bad.value
		key := runKey(i.RunID, fmt.Sprintf("publish/0-%d/result.json", n+1))
		put(t, s, key, encode(t, result))
		invalidKeys = append(invalidKeys, key)
	}
	report := runLoad(t, url, s, false)
	for _, key := range invalidKeys {
		hasIssue(t, report, key, "invalid_record")
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.publish_results WHERE run_id=$1`, i.RunID)
	get(t, c, true, `SELECT fixture AND github_review_id IS NULL AND fixture_review_id::text=$3
		AND github_review_url IS NULL AND publisher_login IS NULL
		AND fixture_review_url=$4 AND fixture_publisher_login='fixture' AND finalized_at=$5::text::timestamptz
		FROM mar_index.publish_results WHERE run_id=$1 AND result_key=$2`, i.RunID, path, id, reviewURL, at)
}

func TestGenerationsFixtureAndRedrive(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	base := start(t, s, "canary", reviewer.Codex, reviewer.Grok)
	m := prepareRun(t, s, base, true)
	w := workflow{machine: "ResumeCanaryMachine", run: base.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	_, admitted := w.task("Admission", first, "", "", "", "")
	_, prepared := w.task("Prepare", admitted, "", "", "", "")
	prev := w.wait("NormalizeRetryWait1", prepared)
	p := base.Providers[0]
	provider(t, s, base, p, m, false)
	task := taskARN(41)
	req := cloudstage.ReviewRequest{RunID: base.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	state := strings.ToUpper(p.Provider[:1]) + p.Provider[1:] + "Review1"
	reviewSchedule, done := w.task(state, w.iteration(prev, 0), task, callDigest(t, s, "review", req), "review", "")
	reviewTask := task
	w.end(t, s, base, types.ExecutionStatusFailed, done)
	fullStop(t, s, task, w.arn())
	before := runLoad(t, url, s, false)
	if before.Runs["fixture_canary"].Found != 1 {
		t.Fatalf("bad canary counts: %+v", before.Runs)
	}
	firstKey := p.ProviderAttemptID
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE generation=0 AND kind='review' AND fixture AND step_folder LIKE '%'||$1`, firstKey)
	get(t, c, 2, `SELECT count(*) FROM mar_index.steps WHERE generation=0 AND kind IN ('admission','prepare') AND NOT fixture`)

	// Redrive retries the same slot. The commit was bound to the first launch.
	redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	_, done = w.task(state, w.iteration(redrive, 0), "", "", "", "ECS.AmazonECSException")
	w.end(t, s, base, types.ExecutionStatusSucceeded, done)

	next := base
	next.Providers = slices.Clone(base.Providers)
	next.ConsolidationAttemptID = "newnormalization"
	next.StoredInputPath = cloudstage.RecoveryInputPath(1)
	root := encode(t, base)
	size, sum := artifacts.HashBytes(root)
	next.Recovery = &cloudstage.RecoveryReference{RequestedBy: 21, Generation: 1,
		OriginalInput: manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum},
		PreviousInput: manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: size, SHA256: sum}}
	next.Providers[0].ReuseNative = true
	next.Providers[1].ProviderAttemptID = "newnativeattempt"
	put(t, s, runKey(next.RunID, next.StoredInputPath), encode(t, next))
	x := normalizeFixture(t, s, next, next.Providers[0])
	resume := workflow{machine: "ResumeCanaryMachine", run: next.RunID, generation: 1}
	branch := resume.iteration(resume.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0)
	task = taskARN(42)
	_, done = resume.task("Extract", branch, task, callDigest(t, s, "extract", x), "extract", "")
	resume.end(t, s, next, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, task, resume.arn())

	fixture := start(t, s, "fixture", reviewer.Grok)
	prepareRun(t, s, fixture, false)
	fw := workflow{machine: "FixtureMachine", run: fixture.RunID}
	_, done = fw.task("Prepare", fw.event(types.HistoryEventTypeExecutionStarted, 0).Id, "", "", "", "")
	fw.end(t, s, fixture, types.ExecutionStatusSucceeded, done)
	r := runLoad(t, url, s, false)
	if r.Runs["fixture_canary"].Found != 2 || r.Runs["real"].Found != 0 {
		t.Fatalf("bad fixture counts: %+v", r.Runs)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.executions WHERE run_id=$1 AND generation=0 AND redrive_count=1 AND status='SUCCEEDED' AND jsonb_array_length(sources)>=3`, base.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE run_id=$1 AND scope='execution' AND kind='ResumeCanaryMachineNormalizeRetryWait1'`, base.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND generation=0 AND kind='review' AND launch_ordinal=0
		AND step_folder LIKE '%'||$2 AND task_arn=$3 AND schedule_event_id=$4`, base.RunID, firstKey, reviewTask, reviewSchedule)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE run_id=$1 AND step_folder LIKE '%'||$2 AND timing_key=$3`,
		base.RunID, firstKey, fmt.Sprintf("workflow/%d", reviewSchedule))
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND generation=1 AND kind='normalize' AND fixture AND step_folder LIKE '%'||$2`, base.RunID, next.ConsolidationAttemptID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND generation=1 AND kind='review'`, base.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.executions WHERE run_id=$1 AND generation=1 AND requested_by=21`, base.RunID)
}

func TestFailedLaunchAndLateEndAndStop(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i, true)
	r := runLoad(t, url, s, false)
	if len(r.Open) != 1 || !slices.Contains(r.Open[0].PendingKeys, recorder.ExecutionEndKey(i.RunID, 0, 0)) {
		t.Fatalf("missing pending end: %+v", r.Open)
	}
	if r.Runs["unclassified"].Found != 1 {
		t.Fatalf("input without fixture evidence was classified: %+v", r.Runs)
	}
	get(t, c, true, `SELECT fixture IS NULL AND unavailable->>'fixture'='missing_object' FROM mar_index.reviews`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.executions WHERE ran IS NULL AND unavailable->>'ran'='missing_object'`)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	wait := w.wait("NormalizeRetryWait1", first)
	_, failed := w.task("GrokReview1", w.iteration(wait, 0), "", "", "", "ECS.AmazonECSException")
	oldTask := taskARN(44)
	_, done := w.task("GrokReview2", failed, oldTask, "", "", "States.TaskFailed")
	initialEnd := w.end(t, s, i, types.ExecutionStatusFailed, done)
	initialBytes := storedBytes(t, s, initialEnd)
	fullStop(t, s, oldTask, w.arn())
	r = runLoad(t, url, s, false)
	if len(r.Open) != 0 || r.Runs["all"].Loaded != 1 {
		t.Fatalf("late end did not close: %+v", r.Open)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE workflow_error='ECS.AmazonECSException' AND launch_ordinal=0 AND task_arn IS NULL`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE scope='execution'`)

	retry := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	task := taskARN(45)
	_, done = w.task("GrokReview3", w.iteration(retry, 0), task, "", "", "States.TaskFailed")
	w.end(t, s, i, types.ExecutionStatusFailed, done)
	if err := os.Remove(s.path(initialEnd)); err != nil {
		t.Fatal(err)
	}
	writeReceipt(t, s, task, w.arn(), "EssentialContainerExited")
	r = runLoad(t, url, s, false)
	pending := []string{taskproof.ReportKey(task), initialEnd}
	slices.Sort(pending)
	if len(r.Open) != 1 || !slices.Equal(r.Open[0].PendingKeys, pending) {
		t.Fatalf("wrong pending keys: %+v", r.Open)
	}
	hasIssue(t, r, initialEnd, "missing_object")
	get(t, c, false, `SELECT record_complete FROM mar_index.executions`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.timing WHERE scope='execution'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=1 AND task_arn IS NULL
		AND unavailable->>'task_arn'='missing_object' AND unavailable->>'stop_code'='missing_object'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=2 AND task_arn=$1
		AND stop_code='EssentialContainerExited' AND container_exit_code IS NULL`, task)
	fullStop(t, s, task, w.arn())
	r = runLoad(t, url, s, false)
	if len(r.Open) != 1 || !slices.Equal(r.Open[0].PendingKeys, []string{initialEnd}) {
		t.Fatalf("earlier segment did not stay open: %+v", r.Open)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=2 AND task_arn=$1 AND container_exit_code=0`, task)
	put(t, s, initialEnd, initialBytes)
	r = runLoad(t, url, s, false)
	if r.HasGaps() || r.Runs["all"].Loaded != 1 {
		t.Fatalf("restored segment did not close run: %+v", r.Open)
	}
	get(t, c, true, `SELECT record_complete FROM mar_index.executions`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE scope='execution'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=1 AND task_arn=$1 AND container_exit_code=0`, oldTask)
	get(t, c, 3, `SELECT count(*) FROM mar_index.steps`)
}

func TestBadFilesWithholdOnlyDependentFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	a := i.Providers[0]
	native := runKey(i.RunID, manifests.ProviderOutputPath(a.Provider, a.ProviderAttemptID))
	if err := os.WriteFile(s.path(native), []byte("different contents"), 0600); err != nil {
		t.Fatal(err)
	}
	rel := "future-record.json"
	put(t, s, runKey(i.RunID, rel), []byte(`{"anything":true}`))
	bad := start(t, s, "real", reviewer.Codex)
	put(t, s, runKey(bad.RunID, "run-manifest.json"), []byte(`{"schema_version":"run-manifest.v900"}`))
	put(t, s, runKey(bad.RunID, reviewrecord.DescriptionPath), []byte(`{"broken"`))
	attempt := runKey(bad.RunID, manifests.ProviderAttemptPath(reviewer.Codex, bad.Providers[0].ProviderAttemptID))
	// Keep the real writer's first chunk while simulating terminal-index loss.
	capturePrefix := strings.TrimSuffix(attempt, "manifest.json") + "evidence/native"
	cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{Store: s, Bucket: testBucket, Prefix: capturePrefix, Provider: reviewer.Codex, Operation: "review"}}
	capture := cfg.NewProcessSequence(t.Context())
	capture.Snapshot("fixture-output", []byte("Synthetic retained chunk.\n"))
	if err := capture.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.path(capturePrefix + "/index.json")); err != nil {
		t.Fatal(err)
	}
	r := runLoad(t, url, s, false)
	if r.Runs["all"].Loaded != 2 || r.Runs["all"].Open != 1 || len(r.Unrecognized) != 1 {
		t.Fatalf("coverage counts: %+v %+v", r.Runs, r.Unrecognized)
	}
	for _, issue := range []struct{ key, reason string }{
		{runKey(bad.RunID, "run-manifest.json"), "unknown_version"},
		{runKey(bad.RunID, reviewrecord.DescriptionPath), "invalid_record"},
		{capturePrefix + "/000001-fixture-output", "not_recorded_in_layout"},
		{native, "hash_mismatch"},
		{runKey(i.RunID, rel), "unknown_version"},
	} {
		hasIssue(t, r, issue.key, issue.reason)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews WHERE run_id=$1 AND repository_name='test-owner/sample'
		AND repository_id IS NULL AND unavailable->>'repository_id'='unknown_version' AND title IS NULL`, bad.RunID)
	get(t, c, 2, `SELECT count(*) FROM mar_index.findings WHERE run_id=$1`, i.RunID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.warnings WHERE run_id=$1`, i.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews WHERE run_id=$1 AND title='Synthetic review'`, i.RunID)
}

func TestIdempotenceAndRunRollback(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	first := start(t, s, "real", reviewer.Grok)
	second := start(t, s, "real", reviewer.Grok)
	if first.RunID > second.RunID {
		first, second = second, first
	}
	r := runLoad(t, url, s, false)
	if r.Runs["all"].Loaded != 2 {
		t.Fatalf("initial load: %+v", r.Runs)
	}
	versions := func(run string) string {
		t.Helper()
		var v string
		err := c.QueryRow(t.Context(), `SELECT r.xmin::text||':'||e.xmin::text||':'||s.xmin::text FROM mar_index.reviews r
			JOIN mar_index.executions e USING(run_id) JOIN mar_index.load_state s USING(run_id) WHERE run_id=$1`, run).Scan(&v)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v1, v2 := versions(first.RunID), versions(second.RunID)
	r = runLoad(t, url, s, false)
	if r.Runs["all"].Unchanged != 2 || versions(first.RunID) != v1 || versions(second.RunID) != v2 {
		t.Fatal("repeat load performed DML")
	}
	prepareRun(t, s, first, true)
	r = runLoad(t, url, s, false)
	if r.Runs["all"].Loaded != 1 || r.Runs["all"].Unchanged != 1 || versions(first.RunID) == v1 || versions(second.RunID) != v2 {
		t.Fatal("a change affected the wrong run")
	}
	v1 = versions(first.RunID)
	for _, i := range []hosted.ExecutionInput{first, second} {
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		_, done := w.task("Prepare", w.event(types.HistoryEventTypeExecutionStarted, 0).Id, "", "", "", "")
		w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	}
	// The trigger aborts after the earlier write statements in the same
	// transaction have created the first run's step.
	// The first run sorts first, so the sweep continues past the failed run.
	execSQL(t, c, fmt.Sprintf(`CREATE FUNCTION mar_index.interrupt_run() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.run_id=%s AND EXISTS (SELECT FROM mar_index.steps WHERE run_id=NEW.run_id) THEN
			RAISE EXCEPTION 'synthetic interrupt holding stored-secret-value' USING ERRCODE='57014',
				DETAIL='stored-secret-detail', SCHEMA='mar_index', TABLE='load_state', CONSTRAINT='synthetic_guard'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER interrupt_run BEFORE UPDATE ON mar_index.load_state FOR EACH ROW EXECUTE FUNCTION mar_index.interrupt_run()`, "'"+first.RunID+"'"))
	r, err := reviewindex.Load(t.Context(), url, s.dir, false)
	if err != nil || !r.Incomplete() || r.Runs["all"].Failed != 1 || r.Runs["all"].Loaded != 1 || r.Runs["real"].Failed != 1 {
		t.Fatalf("a failed run must not stop the sweep: %v %+v", err, r.Runs)
	}
	failed := slices.IndexFunc(r.Issues, func(i reviewindex.Issue) bool { return i.Key == runKey(first.RunID, "") && i.Reason == "load_failed" })
	if failed < 0 {
		t.Fatalf("missing load_failed issue: %+v", r.Issues)
	}
	detail := r.Issues[failed].Detail
	for _, want := range []string{`SQLSTATE 57014, schema "mar_index", table "load_state", constraint "synthetic_guard"`} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail %q lacks %s", detail, want)
		}
	}
	if strings.Contains(detail, "stored-secret") {
		t.Fatalf("detail exposes the database message: %q", detail)
	}
	// The failed run's earlier committed rows are not this pass's coverage.
	if r.Rows["all"]["reviews"] != 1 || r.Rows["all"]["load_state"] != 1 || r.Columns["all"]["reviews.run_id"].Known != 1 {
		t.Fatalf("failed run counted in coverage: %+v", r.Rows["all"])
	}
	if versions(first.RunID) != v1 || versions(second.RunID) == v2 {
		t.Fatal("run transaction boundaries failed")
	}
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, first.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, second.RunID)
	get(t, c, true, `SELECT open FROM mar_index.load_state WHERE run_id=$1`, first.RunID)
	execSQL(t, c, "DROP TRIGGER interrupt_run ON mar_index.load_state; DROP FUNCTION mar_index.interrupt_run()")
	r = runLoad(t, url, s, false)
	if r.Runs["all"].Loaded != 1 || r.Runs["all"].Unchanged != 1 || len(r.Open) != 0 {
		t.Fatalf("retry: %+v", r.Runs)
	}
}

func TestVersionRebuildAndOutsideDependencies(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	runLoad(t, url, s, false)
	execSQL(t, c, `CREATE TABLE public.index_sentinel (value integer); INSERT INTO public.index_sentinel VALUES (17);
		CREATE SCHEMA independent; CREATE TABLE independent.index_sentinel(value integer); INSERT INTO independent.index_sentinel VALUES (27);
		UPDATE mar_index.schema_version SET version=1`)
	if _, err := reviewindex.Load(t.Context(), url, s.dir, false); err == nil || err.Error() != "mar_index schema version must be 5, use --rebuild" {
		t.Fatalf("expected version error, got %v", err)
	}
	execSQL(t, c, `CREATE VIEW independent.outside AS SELECT run_id FROM mar_index.reviews`)
	if _, err := reviewindex.Load(t.Context(), url, s.dir, true); err == nil || !strings.Contains(err.Error(), "2BP01") {
		t.Fatalf("expected external dependency error, got %v", err)
	}
	get(t, c, i.RunID, `SELECT run_id FROM independent.outside`)
	get(t, c, 1, `SELECT version FROM mar_index.schema_version`)
	execSQL(t, c, `DROP VIEW independent.outside; CREATE SEQUENCE mar_index.unsupported`)
	if _, err := reviewindex.Load(t.Context(), url, s.dir, true); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("expected unsupported object error, got %v", err)
	}
	execSQL(t, c, `DROP SEQUENCE mar_index.unsupported;
		CREATE TABLE mar_index.operator_notes (note text);
		INSERT INTO mar_index.operator_notes VALUES ('keep me');
		CREATE VIEW mar_index.operator_view AS SELECT note FROM mar_index.operator_notes;
		CREATE INDEX operator_index ON mar_index.reviews (title);
		ALTER TABLE mar_index.reviews ADD CONSTRAINT operator_check CHECK (true), ADD COLUMN operator_column text;
		CREATE STATISTICS mar_index.inside_statistics ON title, author_login FROM mar_index.reviews;
		CREATE STATISTICS public.operator_statistics ON title, author_login FROM mar_index.reviews`)
	_, err := reviewindex.Load(t.Context(), url, s.dir, true)
	for _, name := range []string{"operator_notes", "operator_view", "operator_index"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("rebuild should refuse %s: %v", name, err)
		}
	}
	get(t, c, "keep me", `SELECT note FROM mar_index.operator_view`)
	get(t, c, 1, `SELECT version FROM mar_index.schema_version`)
	execSQL(t, c, `DROP VIEW mar_index.operator_view; DROP TABLE mar_index.operator_notes; DROP INDEX mar_index.operator_index`)
	// An outside object PostgreSQL would drop with the loader's tables blocks
	// rebuild and survives.
	if _, err = reviewindex.Load(t.Context(), url, s.dir, true); err == nil || !strings.Contains(err.Error(), "public.operator_statistics") {
		t.Fatalf("rebuild should refuse outside statistics: %v", err)
	}
	get(t, c, 1, `SELECT count(*) FROM pg_statistic_ext WHERE stxname='operator_statistics'`)
	execSQL(t, c, `DROP STATISTICS public.operator_statistics`)
	// Rebuild does not compare definitions: what is attached to the loader's
	// own tables is dropped with them.
	runLoad(t, url, s, true)
	get(t, c, 5, `SELECT version FROM mar_index.schema_version`)
	get(t, c, 0, `SELECT count(*) FROM pg_attribute WHERE attrelid='mar_index.reviews'::regclass AND attname='operator_column'`)
	get(t, c, 0, `SELECT count(*) FROM pg_statistic_ext WHERE stxname='inside_statistics'`)

	// A version that cannot be read is reported, not taken as a reason to
	// rebuild.
	tx, err := c.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(t.Context(), `LOCK TABLE mar_index.schema_version IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	_, err = reviewindex.Load(t.Context(), url, s.dir, false)
	if rollbackErr := tx.Rollback(t.Context()); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err == nil || !strings.Contains(err.Error(), "read index schema version (PostgreSQL SQLSTATE 55P03") || strings.Contains(err.Error(), "--rebuild") {
		t.Fatalf("a locked version table must be reported as unreadable: %v", err)
	}
	get(t, c, 17, `SELECT value FROM public.index_sentinel`)
	get(t, c, 27, `SELECT value FROM independent.index_sentinel`)
	execSQL(t, c, `DROP TABLE mar_index.schema_version`)
	if _, err := reviewindex.Load(t.Context(), url, s.dir, false); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing version, got %v", err)
	}
}

func TestUnavailableCheckForEveryFactTable(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	completeRun(t, s)
	runLoad(t, url, s, false)
	// Each target column is known in at least one stored row before the
	// direct SQL probes. Every failed statement is its own transaction.
	for _, probe := range []struct{ table, column string }{
		{"reviews", "title"}, {"executions", "status"}, {"steps", "fixture"}, {"timing", "elapsed_ms"},
		{"token_use", "status"}, {"findings", "kind"}, {"warnings", "selected"},
	} {
		t.Run(probe.table, func(t *testing.T) {
			table := "mar_index." + probe.table
			col := probe.column
			for _, change := range []string{
				col + "=NULL",
				col + "=NULL,unavailable=unavailable||jsonb_build_object('" + col + "',NULL::text)",
				col + "=NULL,unavailable=unavailable||jsonb_build_object('" + col + "','')",
				"unavailable=unavailable||jsonb_build_object('" + col + "','extra')",
				"unavailable=unavailable||'{\"unlisted\":\"extra\"}'::jsonb",
			} {
				_, err := c.Exec(t.Context(), "UPDATE "+table+" SET "+change+" WHERE "+col+" IS NOT NULL")
				var pe interface{ SQLState() string }
				if !errors.As(err, &pe) || pe.SQLState() != "23514" {
					t.Fatalf("%s did not violate CHECK: %v", change, err)
				}
			}
			execSQL(t, c, "UPDATE "+table+" SET "+col+"=NULL,unavailable=unavailable||jsonb_build_object('"+col+"','not_reported') WHERE "+col+" IS NOT NULL")
			get(t, c, 0, "SELECT count(*) FROM "+table+" WHERE "+col+" IS NOT NULL")
		})
	}
}

func TestPrepareLayoutsProjectTheSameReviewFacts(t *testing.T) {
	url, conn := database(t)
	legacy := fixtureStore{t.TempDir()}
	input := completeRun(t, legacy)
	before := runLoad(t, url, legacy, false)
	runRows := func() []string {
		t.Helper()
		var values []string
		for _, table := range []string{"reviews", "pull_requests", "executions", "steps", "timing", "token_use", "findings", "warnings"} {
			var value string
			if err := conn.QueryRow(t.Context(), "SELECT coalesce(jsonb_agg(r ORDER BY r), '[]'::jsonb)::text FROM (SELECT to_jsonb(t)-'sources' AS r FROM mar_index."+table+" t) rows").Scan(&value); err != nil {
				t.Fatal(err)
			}
			values = append(values, value)
		}
		return values
	}
	want := runRows()

	// Copy the synthetic review. Replace only Prepare's three old objects
	// using the production writer, leaving every downstream pin unchanged.
	current := fixtureStore{t.TempDir()}
	if err := os.CopyFS(current.dir, os.DirFS(legacy.dir)); err != nil {
		t.Fatal(err)
	}
	manifest := storedBytes(t, legacy, runKey(input.RunID, "run-manifest.json"))
	loaded, err := stage.DecodeRunManifest(manifest, input.RunID)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for _, name := range []string{"checkout.tar.gz", "diff.patch"} {
		key := runKey(input.RunID, name)
		if err := os.WriteFile(filepath.Join(work, name), storedBytes(t, legacy, key), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(current.path(key)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(current.path(runKey(input.RunID, "run-manifest.json"))); err != nil {
		t.Fatal(err)
	}
	prepared := prepare.Result{Manifest: loaded.Manifest, ManifestBytes: manifest, ManifestSize: loaded.Size, ManifestSHA256: loaded.SHA256}
	if err := stage.UploadRun(t.Context(), current, testBucket, prepared, work); err != nil {
		t.Fatal(err)
	}
	// Current recorder observations live in the execution end record and
	// still pin the logical manifest bytes inside the Prepare result.
	descriptionKey := runKey(input.RunID, reviewrecord.DescriptionPath)
	endKey := recorder.ExecutionEndKey(input.RunID, 0, 0)
	end := stored[recorder.ExecutionEnd](t, current, endKey)
	end.Description = storedBytes(t, current, descriptionKey)
	replaceStored(t, current, endKey, end)
	if err := os.Remove(current.path(descriptionKey)); err != nil {
		t.Fatal(err)
	}
	after := runLoad(t, url, current, true)
	if !reflect.DeepEqual(before.Rows, after.Rows) || !reflect.DeepEqual(want, runRows()) {
		t.Fatalf("index facts differ: old rows %v, new rows %v, issues %v", before.Rows, after.Rows, after.Issues)
	}
	get(t, conn, 1, `SELECT count(*) FROM mar_index.reviews r, jsonb_array_elements(r.sources) s WHERE s->>'key'=$1`, runKey(input.RunID, artifacts.PrepareResultPath))
}

func TestRecorderConsolidatedEvidenceMatchesEarlierLayout(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	prepareRun(t, s, i, true)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	gate := w.entered(types.HistoryEventTypeChoiceStateEntered, "ReconciliationGate", first)
	_, reported := w.task("ReportJoined", gate, "", "", "", "")
	endKey := w.end(t, s, i, types.ExecutionStatusSucceeded, reported)
	end := stored[recorder.ExecutionEnd](t, s, endKey)
	events := make([]wire, 0, len(*end.History))
	var joinEvent *recorder.ExecutionHistoryEvent
	for n := range *end.History {
		event := &(*end.History)[n]
		row := wire{"id": event.ID, "previous": *event.Previous, "type": event.Type, "time": event.Time}
		if event.State != "" {
			row["state"] = event.State
		}
		events = append(events, row)
		if event.State == "ReviewMachineReportJoined" && event.Type == "TaskStateEntered" {
			// The earlier recorder stored the gate path without its join observation.
			delete(event.Unavailable, "join_results")
			joinEvent = event
		}
	}
	if joinEvent == nil {
		t.Fatal("history has no gate report state")
	}
	replaceStored(t, s, endKey, end)
	historyKey := putLegacyHistory(t, s, i.RunID, "original", "v2", events...)
	provider := i.Providers[0]
	join := joinInstance(provider.ReviewerKey(), provider.Provider, provider.ProviderAttemptID)
	join["extraction"], join["extraction_report_error"] = "failed", "Lambda.ServiceException"
	joinKey := putJoinInstances(t, s, i.RunID, "original", w.arn(), join)
	runLoad(t, url, s, false)

	query := `SELECT jsonb_build_object(
		'description', jsonb_build_array(r.title, r.author_id, r.author_login, r.head_ref, r.base_ref, r.pr_metadata_observed_at),
		'history', (SELECT jsonb_agg(to_jsonb(t) - 'sources' ORDER BY t.timing_key) FROM mar_index.timing t WHERE t.run_id=r.run_id),
		'join', e.gate_join)::text FROM mar_index.reviews r JOIN mar_index.executions e USING (run_id) WHERE r.run_id=$1`
	var old string
	if err := c.QueryRow(t.Context(), query, i.RunID).Scan(&old); err != nil {
		t.Fatal(err)
	}
	get(t, c, true, `SELECT gate_join->>'decision'='passed' AND gate_join->>'expected_count'='1'
		AND gate_join->>'received_count'='1' AND gate_join#>>'{instances,0,reviewer_id}'=$2
		AND gate_join#>>'{instances,0,attempt_id}'=$3 AND gate_join#>>'{instances,0,extraction_report_error}'='Lambda.ServiceException'
		FROM mar_index.executions WHERE run_id=$1`, i.RunID, provider.ReviewerKey(), provider.ProviderAttemptID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE run_id=$1 AND kind='ReviewMachineReportJoined'`, i.RunID)

	descriptionKey := runKey(i.RunID, reviewrecord.DescriptionPath)
	end.Description = storedBytes(t, s, descriptionKey)
	joinEvent.Join = &reviewrecord.JoinResults{Received: 1, Instances: []reviewrecord.JoinInstance{{
		ReviewerID: provider.ReviewerKey(), Provider: provider.Provider, AttemptID: provider.ProviderAttemptID,
		Reconciliation: "recorded", Normalization: "failed", ReportError: "Lambda.ServiceException",
	}}}
	replaceStored(t, s, endKey, end)
	for _, key := range []string{descriptionKey, historyKey, joinKey} {
		if err := os.Remove(s.path(key)); err != nil {
			t.Fatal(err)
		}
	}
	runLoad(t, url, s, false)
	get(t, c, old, query, i.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews r, jsonb_array_elements(r.sources) source
		WHERE r.run_id=$1 AND source->>'key'=$2`, i.RunID, endKey)
}

func TestGateJoinUnavailableReasons(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	for _, tc := range []struct {
		name, state, want string
		end, legacy       bool
	}{
		{name: "Prepare failed before gate", state: "Prepare", end: true, want: "not_applicable"},
		{name: "end pending", want: "missing_object"},
		{name: "execution stopped at gate", state: "ReconciliationGate", end: true, want: "missing_object"},
		{name: "gate input unreported", state: "ReportJoined", end: true, want: "missing_object"},
		{name: "legacy execution stopped at gate", state: "ReconciliationGate", legacy: true, want: "missing_object"},
		{name: "legacy join reporter without join record", state: "ReportJoined", legacy: true, want: "missing_object"},
		{name: "legacy history without a join reporter", state: "Prepare", legacy: true, want: "not_recorded_in_layout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := "real"
			if tc.legacy {
				mode = "pre-recorder"
			}
			i := start(t, s, mode, reviewer.Codex)
			kind := types.HistoryEventTypeTaskStateEntered
			if tc.state == "ReconciliationGate" {
				kind = types.HistoryEventTypeChoiceStateEntered
			}
			if tc.legacy {
				putLegacyHistory(t, s, i.RunID, "no-join", "v2",
					legacyHistoryEvent(1, 0, "ExecutionStarted", &origin),
					wire{"id": 2, "previous": 1, "type": kind, "time": origin, "state": "ReviewMachine" + tc.state},
					legacyHistoryEvent(3, 2, "ExecutionFailed", &origin))
			}
			if tc.end {
				w := workflow{machine: "ReviewMachine", run: i.RunID}
				first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
				state := w.entered(kind, tc.state, first)
				w.end(t, s, i, types.ExecutionStatusFailed, state)
			}
			runLoad(t, url, s, false)
			get(t, c, tc.want, `SELECT unavailable->>'gate_join' FROM mar_index.executions
				WHERE run_id=$1 AND generation=0 AND gate_join IS NULL`, i.RunID)
			get(t, c, !tc.end && !tc.legacy, `SELECT pending_keys ? $2::text FROM mar_index.load_state WHERE run_id=$1`,
				i.RunID, recorder.ExecutionEndKey(i.RunID, 0, 0))
		})
	}
}

func TestCumulativeEndKeepsEarlierJoinFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	prepareRun(t, s, i, false)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	gate := w.entered(types.HistoryEventTypeChoiceStateEntered, "ReconciliationGate", first)
	_, reported := w.task("ReportJoined", gate, "", "", "", "")
	originalKey := w.end(t, s, i, types.ExecutionStatusFailed, reported)
	redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	newKey := w.end(t, s, i, types.ExecutionStatusSucceeded, redrive)
	findJoin := func(end recorder.ExecutionEnd) *recorder.ExecutionHistoryEvent {
		for n, event := range *end.History {
			if event.State == "ReviewMachineReportJoined" {
				return &(*end.History)[n]
			}
		}
		t.Fatal("history did not include the joined state")
		return nil
	}
	original := stored[recorder.ExecutionEnd](t, s, originalKey)
	joined := findJoin(original)
	delete(joined.Unavailable, "join_results")
	p := i.Providers[0]
	joined.Join = &reviewrecord.JoinResults{Received: 1, Instances: []reviewrecord.JoinInstance{{
		ReviewerID: p.ReviewerKey(), Provider: p.Provider, AttemptID: p.ProviderAttemptID,
		Reconciliation: "recorded", Normalization: "failed", ReportError: "Lambda.ServiceException",
	}}}
	replaceStored(t, s, originalKey, original)
	later := stored[recorder.ExecutionEnd](t, s, newKey)
	laterJoin := findJoin(later)
	for _, why := range []string{"not_reported", "execution_data_truncated", ""} {
		if why == "" {
			delete(laterJoin.Unavailable, "join_results")
		} else {
			laterJoin.Unavailable["join_results"] = why
		}
		replaceStored(t, s, newKey, later)
		runLoad(t, url, s, false)
		get(t, c, true, `SELECT gate_join->>'decision'='passed'
			AND gate_join#>>'{instances,0,extraction_report_error}'='Lambda.ServiceException'
			AND NOT (unavailable ? 'gate_join') FROM mar_index.executions WHERE run_id=$1`, i.RunID)
	}

	// If the merged fact names an unverified roster, its issue identifies
	// the original end that carried it.
	joined.Join.Instances[0].AttemptID = syntheticID("another-attempt")
	replaceStored(t, s, originalKey, original)
	report := runLoad(t, url, s, false)
	hasIssue(t, report, originalKey, "invalid_record")
	get(t, c, "invalid_record", `SELECT unavailable->>'gate_join' FROM mar_index.executions WHERE run_id=$1`, i.RunID)
}

func TestDescriptionSelectsVerifiedObservationAcrossRedriveCuts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	prepareRun(t, s, i, true)
	legacyKey := runKey(i.RunID, reviewrecord.DescriptionPath)
	body := storedBytes(t, s, legacyKey)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	originalKey := w.end(t, s, i, types.ExecutionStatusFailed, first)
	redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	newKey := w.end(t, s, i, types.ExecutionStatusSucceeded, redrive)
	original, later := stored[recorder.ExecutionEnd](t, s, originalKey), stored[recorder.ExecutionEnd](t, s, newKey)
	original.Description, later.Description = body, body
	replaceStored(t, s, originalKey, original)
	replaceStored(t, s, newKey, later)
	runLoad(t, url, s, false)
	get(t, c, "Synthetic review", `SELECT title FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews r, jsonb_array_elements(r.sources) s
		WHERE r.run_id=$1 AND s->>'key'=$2`, i.RunID, legacyKey)

	if err := os.WriteFile(s.path(legacyKey), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	report := runLoad(t, url, s, false)
	hasIssue(t, report, legacyKey, "invalid_record")
	get(t, c, "Synthetic review", `SELECT title FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews r, jsonb_array_elements(r.sources) s
		WHERE r.run_id=$1 AND s->>'key'=$2`, i.RunID, originalKey)
	description, err := reviewrecord.DecodeDescription(body)
	if err != nil {
		t.Fatal(err)
	}
	description.Title = aws.String("A different observation")
	later.Description = encode(t, description)
	replaceStored(t, s, newKey, later)
	report = runLoad(t, url, s, false)
	hasIssue(t, report, newKey, "ambiguous_attempt")
	get(t, c, "ambiguous_attempt", `SELECT unavailable->>'title' FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
}
