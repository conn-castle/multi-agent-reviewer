package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	cbtypes "github.com/aws/aws-sdk-go-v2/service/codebuild/types"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sf "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type preparationTasks struct {
	PhaseTasks
	prepare   func(context.Context, *Operation) (bool, error)
	drained   bool
	reconcile bool
	drains    int
}

func (p *preparationTasks) Prepare(ctx context.Context, o *Operation) (bool, error) {
	return p.prepare(ctx, o)
}
func (p *preparationTasks) Drain(context.Context, State) (bool, error) {
	p.drains++
	return p.drained, nil
}
func (p *preparationTasks) Reconcile(context.Context, *Operation) (bool, error) {
	return p.reconcile, nil
}
func startPreparation(t *testing.T) (Store, Controller, State, *nativeExecutions) {
	t.Helper()
	s, _ := localStore(t)
	st, err := s.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:lifecycle", CheckSource: func(_ context.Context, source Binding) error {
		if fingerprint(source) != fingerprint(st.Binding) {
			return ErrStale
		}
		return nil
	}}
	target := fixtureCandidate()
	if err = c.Start(context.Background(), 1, Readiness(st, target), target, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s, c, saved, native
}
func TestPreparationPreservesServiceGatesFailureRetryAndOneAdmissionHandoff(t *testing.T) {
	s, c, initial, native := startPreparation(t)
	ctx := context.Background()
	if !initial.AdmissionOpen || !initial.WritersOpen || initial.AdmissionEpoch != 0 || initial.Operation.Hold || initial.Operation.ApplyStarted || initial.Operation.Phase != "prepare" {
		t.Fatalf("start entered maintenance: %+v", initial)
	}
	tasks := &preparationTasks{prepare: func(context.Context, *Operation) (bool, error) { return false, errors.New("transient exhausted") }, reconcile: true}
	w := Worker{Controller: c, Tasks: tasks}
	in := Tick{Operation: initial.Operation.ID, Execution: initial.Operation.Execution}
	result, err := w.Tick(ctx, in)
	if err != nil || !result.Failed {
		t.Fatalf("failure: %+v %v", result, err)
	}
	failed, _ := s.Read(ctx)
	if failed.Operation.Phase != "prepare_failed" || failed.Operation.Hold || failed.Operation.ApplyStarted || !failed.AdmissionOpen || !failed.WritersOpen || failed.AdmissionEpoch != 0 {
		t.Fatal("failed preparation paused service")
	}
	native.executions[in.Execution].Status = sf.ExecutionStatusFailed
	if err = c.Action(ctx, 1, failed.Revision, "retry-prepare"); err != nil {
		t.Fatal(err)
	}
	retry, _ := s.Read(ctx)
	if retry.Operation.Phase != "prepare" || retry.Operation.ID != in.Operation || retry.Operation.Hold || !retry.AdmissionOpen || !retry.WritersOpen || retry.AdmissionEpoch != 0 {
		t.Fatal("retry changed service gates or jumped to drain")
	}
	in.Execution = retry.Operation.Execution
	tasks.prepare = func(context.Context, *Operation) (bool, error) { return true, nil }
	if _, err = w.Tick(ctx, in); err != nil {
		t.Fatal(err)
	}
	handed, _ := s.Read(ctx)
	if handed.AdmissionOpen || !handed.WritersOpen || handed.AdmissionEpoch != 1 || !handed.Operation.Hold || handed.Operation.Phase != "drain" || tasks.drains != 0 {
		t.Fatalf("handoff violated admission/writer ordering: %+v drains=%d", handed, tasks.drains)
	}
	// An admitted review is still allowed to finish while new reviews are paused.
	writer := maintenance.LambdaWriter("admitted-review-finish", c.now())
	if err = s.Barrier().Register(ctx, writer, false); err != nil {
		t.Fatalf("writer closed before drain: %v", err)
	}
	if _, err = w.Tick(ctx, in); err != nil {
		t.Fatal(err)
	}
	waiting, _ := s.Read(ctx)
	if !waiting.WritersOpen || waiting.AdmissionEpoch != 1 {
		t.Fatal("unfinished reviews closed writers or advanced epoch")
	}
	tasks.drained = true
	if _, err = w.Tick(ctx, in); err != nil {
		t.Fatal(err)
	}
	closed, _ := s.Read(ctx)
	if closed.WritersOpen || closed.AdmissionEpoch != 1 || closed.Operation.Phase != "drain" {
		t.Fatal("drain did not close writers once")
	}
}
func TestCancelPreparationNeverRestoresGatesAndRequiresNativeTermination(t *testing.T) {
	s, c, st, _ := startPreparation(t)
	ctx := context.Background()
	// Capture service gates that changed independently while preparation ran.
	next := st
	next.AdmissionOpen = false
	next.WritersOpen = false
	next.AdmissionEpoch = 7
	if err := s.Save(ctx, st, next); err != nil {
		t.Fatal(err)
	}
	st, _ = s.Read(ctx)
	if err := c.Action(ctx, 1, st.Revision, "cancel"); err != nil {
		t.Fatal(err)
	}
	tasks := &preparationTasks{reconcile: false}
	w := Worker{Controller: c, Tasks: tasks}
	in := Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}
	if _, err := w.Tick(ctx, in); err != nil {
		t.Fatal(err)
	}
	pending, _ := s.Read(ctx)
	if pending.Operation.Terminal() {
		t.Fatal("cancel ignored native termination")
	}
	tasks.reconcile = true
	if _, err := w.Tick(ctx, in); err != nil {
		t.Fatal(err)
	}
	canceled, _ := s.Read(ctx)
	if canceled.AdmissionOpen || canceled.WritersOpen || canceled.AdmissionEpoch != 7 || canceled.Operation.Phase != "canceled" {
		t.Fatalf("pre-handoff cancel rewrote gates: %+v", canceled)
	}
}
func TestPreparationFenceTracksLiveOwnershipRatherThanRevision(t *testing.T) {
	s, _, st, _ := startPreparation(t)
	ctx := context.Background()
	o := st.Operation
	o.Target.Worker.Key = "releases/worker"
	o.Target.Worker.SHA256 = o.Target.Compatibility.WorkerSHA
	key := "prepare-codex/1/1"
	o.Native["build-request/"+key] = key
	o.Native["build-id/"+key] = "owned-build"
	next := st
	next.Operation = o
	if err := s.Save(ctx, st, next); err != nil {
		t.Fatal(err)
	}
	a := &AWS{Store: s}
	if err := a.prepareFence(ctx, o, key, "owned-build"); err != nil {
		t.Fatal(err)
	}
	live, _ := s.Read(ctx)
	advanced := live
	advanced.Operation.Subphase = "Preparing review tools"
	if err := s.Save(ctx, live, advanced); err != nil {
		t.Fatal(err)
	}
	if err := a.prepareFence(ctx, o, key, "owned-build"); err != nil {
		t.Fatalf("ordinary progress invalidated ownership: %v", err)
	}
	if err := a.prepareFence(ctx, o, key, "unregistered-build"); !errors.Is(err, ErrStale) {
		t.Fatal("unregistered build accepted")
	}
	live, _ = s.Read(ctx)
	cancel := live
	cancel.Operation.Cancel = true
	if err := s.Save(ctx, live, cancel); err != nil {
		t.Fatal(err)
	}
	if err := a.prepareFence(ctx, o, key, "owned-build"); !errors.Is(err, ErrStale) {
		t.Fatal("canceled writer accepted")
	}
}
func TestGenericFailureMapsPreparationWithoutMaintenance(t *testing.T) {
	s, _, st, _ := startPreparation(t)
	a := &AWS{Store: s}
	if err := a.Failure(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err != nil {
		t.Fatal(err)
	}
	failed, _ := s.Read(context.Background())
	if failed.Operation.Phase != "prepare_failed" || failed.Operation.Hold || failed.Operation.ApplyStarted || !failed.AdmissionOpen || !failed.WritersOpen {
		t.Fatal("generic failure misreported preparation")
	}
	// Repeated cancellation failures must stay in pre-maintenance ownership,
	// outside the lifetime of ordinary review provision jobs.
	next := failed
	next.Operation.Cancel = true
	if err := s.Save(context.Background(), failed, next); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(context.Background(), "provision/ordinary-review", provisionTask{Stack: st.Operation.Source.AppStack, ARN: "ordinary-running-task"}, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.Failure(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err != nil {
			t.Fatal(err)
		}
		failed, _ = s.Read(context.Background())
		if failed.Operation.Phase != "prepare_failed" || failed.Operation.Hold || !failed.AdmissionOpen || !failed.WritersOpen {
			t.Fatal("repeated canceled failure adopted maintenance ownership")
		}
	}
	if done, err := a.Reconcile(context.Background(), failed.Operation); err != nil || !done {
		t.Fatalf("ordinary provision task blocked preparation cancellation: %v %v", done, err)
	}
}

func TestPreparationAutomaticallyRetriesOnlyTransientTerminatedBuilds(t *testing.T) {
	for _, test := range []struct {
		name, status string
		transient    bool
	}{{"timeout", "TIMED_OUT", true}, {"integrity", "FAILED", false}} {
		t.Run(test.name, func(t *testing.T) {
			store, _, st, _ := startPreparation(t)
			ctx := context.Background()
			o := st.Operation
			o.Target.Worker.Key = "releases/worker"
			o.Target.Worker.SHA256 = o.Target.Compatibility.WorkerSHA
			key := "prepare-codex/1/1"
			o.Native["build-request/"+key] = key
			o.Native["build-id/"+key] = "owned-build"
			next := st
			next.Operation = o
			if err := store.Save(ctx, st, next); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), "BatchGetBuilds") {
					t.Errorf("unexpected call %s", r.Header.Get("X-Amz-Target"))
				}
				fmt.Fprintf(w, `{"builds":[{"id":"owned-build","buildComplete":true,"buildStatus":%q}]}`, test.status)
			}))
			defer server.Close()
			cache := memoryRecovery()
			if !test.transient {
				_, err := cache.Write(ctx, "operations/"+o.ID+"/build/"+key+"/failure.json", prepareDiagnostic{Operation: o.ID, Execution: o.Execution, Key: key, Target: "prepare-codex", Transient: false})
				if err != nil {
					t.Fatal(err)
				}
			}
			a := &AWS{Store: store, Cache: cache, Build: codebuild.NewFromConfig(syntheticConfig(server.URL))}
			done, _, err := a.build(ctx, o, "prepare-codex")
			if done || test.transient && (err != nil || nativePrepareTry(o, "prepare-codex") != 2) || !test.transient && err == nil {
				t.Fatalf("done=%v try=%d error=%v", done, nativePrepareTry(o, "prepare-codex"), err)
			}
			if o.ApplyStarted || o.Hold {
				t.Fatal("build retry entered maintenance")
			}
		})
	}
}
func TestPreparationStopsOnlyExactOwnedBuildAndWaitsForTerminalProof(t *testing.T) {
	store, _, st, _ := startPreparation(t)
	ctx := context.Background()
	o := st.Operation
	key := "prepare-codex/1/1"
	o.Native["build-request/"+key] = key
	o.Native["build-id/"+key] = "owned-build"
	o.Cancel = true
	// Ordinary review helpers keep running; preparing cancellation owns only
	// its native acquisition builds. No ECS client is configured in this fixture.
	if err := store.Record(ctx, "provision/ordinary-review", provisionTask{Stack: o.Source.AppStack, ARN: "ordinary-review-task", Task: SQLTask{Cluster: "ordinary-cluster", Definition: "ordinary-definition"}}, nil); err != nil {
		t.Fatal(err)
	}
	stopped := 0
	complete := false
	vars := []cbtypes.EnvironmentVariable{{Name: aws.String("MAR_OPERATION_ID"), Value: aws.String(o.ID)}, {Name: aws.String("MAR_BUILD_KEY"), Value: aws.String(key)}, {Name: aws.String("MAR_WORKER_SHA256"), Value: aws.String(o.Target.Compatibility.WorkerSHA)}}
	owned := cbtypes.Build{Id: aws.String("owned-build"), ProjectName: aws.String("owned-project"), Environment: &cbtypes.ProjectEnvironment{EnvironmentVariables: vars}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StopBuild"):
			stopped++
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "BatchGetBuilds"):
			native := owned
			native.BuildComplete = complete
			json.NewEncoder(w).Encode(map[string]any{"builds": []any{map[string]any{"id": aws.ToString(native.Id), "projectName": aws.ToString(native.ProjectName), "buildComplete": native.BuildComplete, "environment": map[string]any{"environmentVariables": []any{map[string]string{"name": "MAR_OPERATION_ID", "value": o.ID}, map[string]string{"name": "MAR_BUILD_KEY", "value": key}, map[string]string{"name": "MAR_WORKER_SHA256", "value": o.Target.Compatibility.WorkerSHA}}}}}})
		default:
			t.Errorf("unexpected call %s", r.Header.Get("X-Amz-Target"))
		}
	}))
	defer server.Close()
	a := &AWS{Store: store, Project: "owned-project", Build: codebuild.NewFromConfig(syntheticConfig(server.URL))}
	wrong := owned
	wrong.ProjectName = aws.String("other-project")
	if err := a.stopPrepareBuild(ctx, o, key, wrong); err == nil || stopped != 0 {
		t.Fatal("unowned build was stopped")
	}
	if done, err := a.Reconcile(ctx, o); err != nil || done || stopped != 1 || o.Native["build-ended/"+key] == "true" {
		t.Fatalf("stop response substituted for termination: %v %v stops %d", done, err, stopped)
	}
	complete = true
	if done, err := a.Reconcile(ctx, o); err != nil || !done || o.Native["build-ended/"+key] != "true" {
		t.Fatalf("terminal proof lost: %v %v", done, err)
	}
}

func TestPreparationStatusKeepsRunningVersionAndDoesNotClaimPausedWorkOrBackup(t *testing.T) {
	store, c, st, _ := startPreparation(t)
	ctx := context.Background()
	a := &AWS{Store: store}
	summary, err := a.Summary(ctx)
	if err != nil || summary.Installed != "v1.0.0" || !summary.AdmissionOpen || summary.Phase != "prepare" {
		t.Fatalf("running-version summary: %+v %v", summary, err)
	}
	page := HTTP{Controller: c, Target: func(context.Context) (Candidate, error) {
		t.Fatal("active preparation queried vendor catalog")
		return Candidate{}, nil
	}}
	render := func() string {
		w := httptest.NewRecorder()
		page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
		if w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		return w.Body.String()
	}
	body := render()
	if !strings.Contains(body, "Preparing review tools") || strings.Contains(body, "New reviews are paused") || strings.Contains(body, "(last verified)") || strings.Contains(body, "<dt>Backup hold</dt>") {
		t.Fatalf("preparation page claims maintenance: %s", body)
	}
	next := st
	next.Operation.Phase = "prepare_failed"
	next.Operation.Failure = "Couldn’t prepare review tools. Your current version is still running."
	if err = store.Save(ctx, st, next); err != nil {
		t.Fatal(err)
	}
	body = render()
	if !strings.Contains(body, "Couldn’t prepare review tools. Your current version is still running.") || !strings.Contains(body, "retry-prepare") || strings.Contains(body, "New reviews are paused") {
		t.Fatal("failed preparation lost retry or misreported maintenance")
	}
}
