package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func TestPreparationHandoffRequiresSourceVerifier(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprint(configured), func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.w.Controller = f.a.Controller(f.c.Machine)
			if f.w.Controller.CheckSource == nil {
				t.Fatal("production constructor omitted source verifier")
			}
			if !configured {
				f.w.Controller.CheckSource = nil
			}
			phase := "prepare_failed"
			if configured {
				phase = "drain"
			}
			if configured {
				for range 11 {
					f.tick()
				}
			}
			final := f.tick()
			if final.Operation.Phase != phase {
				t.Fatalf("unexpected handoff phase: %s, want %s", final.Operation.Phase, phase)
			}
			if configured {
				if final.AdmissionOpen || !final.WritersOpen || !final.Operation.Hold || final.AdmissionEpoch != 1 {
					t.Fatalf("configured source verifier failed handoff: %+v", final)
				}
				return
			}
			if !final.AdmissionOpen || !final.WritersOpen || final.Operation.Hold || final.AdmissionEpoch != 0 || f.cloud.starts != 0 || final.Operation.Target.Worker.Key != "" || final.Operation.Native["prepare-start"] != "" || !strings.Contains(final.Operation.Failure, "source verification") {
				t.Fatalf("missing verifier changed gates or hid failure: %+v", final)
			}
		})
	}
}

func TestPreparationTransferFailureStaysPrimaryOverOwnershipThrottle(t *testing.T) {
	for _, tc := range []struct {
		reason string
		status int
		retry  bool
	}{{"image_copy_failed", 403, false}, {"ecr_tag_conflict", 0, false}, {"image_copy_failed", 503, true}} {
		t.Run(fmt.Sprintf("%s/%d", tc.reason, tc.status), func(t *testing.T) {
			store, c, initial, _ := startPreparation(t)
			original := &install.Error{Reason: tc.reason, Message: "authored registry refusal", HTTPStatus: tc.status, Registry: "destination", RegistryOperation: "inspect_destination"}
			throttle := &smithy.GenericAPIError{Code: "ThrottlingException", Fault: smithy.FaultClient}
			combined := &install.ImagePreparationError{Transfer: original, Ownership: throttle}
			tasks := &preparationTasks{prepare: func(_ context.Context, o *Operation) (bool, error) {
				o.Native["prepare-start"] = time.Now().UTC().Format(time.RFC3339Nano)
				return false, combined
			}}
			result, err := (Worker{Controller: c, Tasks: tasks}).Tick(context.Background(), Tick{Operation: initial.Operation.ID, Execution: initial.Operation.Execution})
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if result.Failed == tc.retry || (saved.Operation.Phase == "prepare") != tc.retry || !saved.AdmissionOpen || !saved.WritersOpen || saved.Operation.Hold {
				t.Fatalf("secondary throttle changed retry/permanence: result=%+v state=%+v", result, saved)
			}
			if !errors.Is(combined, throttle) || install.NativeFailureCode(combined) != tc.reason {
				t.Fatal("original diagnosis or secondary cause lost")
			}
		})
	}
}

func TestPreparationRetryRechecksWithdrawalWithoutRepeatingBuilds(t *testing.T) {
	f := newPreparationReviewFixture(t)
	for range 11 {
		f.tick()
	}
	f.sourceStatus.Store(400)
	pending := f.tick()
	if pending.Operation.Phase != "prepare" || pending.Operation.Hold || !pending.AdmissionOpen {
		t.Fatal("source throttle entered maintenance")
	}
	starts := f.cloud.starts
	f.sourceStatus.Store(0)
	f.withdrawn.Store(true)
	failed := f.tick()
	if failed.Operation.Phase != "prepare_failed" || failed.Operation.Hold || !failed.AdmissionOpen || f.cloud.starts != starts {
		t.Fatalf("retry reused stale authority or repeated builds: %+v starts=%d/%d", failed, starts, f.cloud.starts)
	}
}

func TestPendingBackupChildrenTimeoutIsRecordedByScheduledReplay(t *testing.T) {
	for _, child := range []string{"RUNNING", "ABORTING", "CANCELED"} {
		t.Run(child, func(t *testing.T) {
			ctx := context.Background()
			store, _ := localStore(t)
			before, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			b, m, n := encryptedBackupFixture(t, "s3")
			n.job.IsParent = true
			n.job.NumberOfChildJobs = aws.Int64(1)
			n.job.ChildJobsInState = map[string]int64{child: 1}
			if done, err := b.Step(ctx, &m, 0); done || err != nil || m.Resources[0].Status != "COPYING" {
				t.Fatalf("unknown child termination was accepted or failed fast: %v %v", done, err)
			}
			execution := "arn:aws:states:us-east-1:111122223333:execution:MultiAgentReviewerLifecycle:timed-out"
			next := before
			next.AdmissionOpen = false
			next.WritersOpen = false
			next.Operation = &Operation{ID: m.Operation, Execution: execution, Source: before.Binding, Phase: "backup", Hold: true, Backup: &m, Native: map[string]string{}}
			if err = store.Save(ctx, before, next); err != nil {
				t.Fatal(err)
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetExecutionHistory") {
					t.Errorf("unexpected native lookup: %s", r.Header.Get("X-Amz-Target"))
					w.WriteHeader(400)
					return
				}
				fmt.Fprint(w, `{"events":[]}`)
			}))
			defer server.Close()
			a := &AWS{Store: store, Backups: b, SFN: sfn.NewFromConfig(syntheticConfig(server.URL))}
			if err = a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]string{"executionArn": execution, "status": "TIMED_OUT"})}); err != nil {
				t.Fatal(err)
			}
			if err = a.Replay(ctx, "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle"); err != nil {
				t.Fatal(err)
			}
			saved, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Operation.Phase != "backup_failed" || saved.Operation.Failure == "" || saved.AdmissionOpen || saved.WritersOpen || !saved.Operation.Hold || !saved.Operation.Backup.Hold || saved.Operation.ApplyStarted || n.start != nil || n.deletes != 0 || calls != 1 {
				t.Fatalf("workflow timeout failed to surface or lost holds: %+v native calls=%d", saved, calls)
			}
			result, err := (Worker{Controller: a.Controller("machine"), Tasks: a}).Tick(ctx, Tick{Operation: m.Operation, Execution: execution})
			if err != nil || !result.Failed || n.start != nil {
				t.Fatalf("failed workflow kept advancing backup: %+v %v", result, err)
			}
		})
	}
}

func TestImagePreparationRetryRequiresTransferAndOwnershipRecovery(t *testing.T) {
	throttle := &smithy.GenericAPIError{Code: "ThrottlingException", Fault: smithy.FaultClient}
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Fault: smithy.FaultClient}
	for _, tc := range []struct {
		name      string
		status    int
		ownership error
		retry     bool
	}{
		{"503 and throttle", 503, throttle, true},
		{"403 and throttle", 403, throttle, false},
		{"503 and denied", 503, denied, false},
		{"503 and other permanent refusal", 503, errors.New("synthetic stale owner"), false},
		{"503 and stale", 503, ErrStale, false},
		{"503 and canceled", 503, context.Canceled, false},
		{"403 and ownership deadline", 403, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, c, initial, _ := startPreparation(t)
			transfer := &install.Error{Reason: "image_copy_failed", Message: "authored transfer failure", HTTPStatus: tc.status}
			failure := &install.ImagePreparationError{Transfer: transfer, Ownership: tc.ownership}
			tasks := &preparationTasks{prepare: func(_ context.Context, o *Operation) (bool, error) {
				o.Native["prepare-start"] = time.Now().UTC().Format(time.RFC3339Nano)
				return false, fmt.Errorf("prepared image: %w", failure)
			}}
			result, err := (Worker{Controller: c, Tasks: tasks}).Tick(context.Background(), Tick{Operation: initial.Operation.ID, Execution: initial.Operation.Execution})
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if result.Failed == tc.retry || (saved.Operation.Phase == "prepare") != tc.retry || !saved.AdmissionOpen || !saved.WritersOpen || saved.Operation.Hold {
				t.Fatalf("unsafe retry/permanence: result=%+v state=%+v", result, saved)
			}
			if !errors.Is(failure, tc.ownership) || install.NativeFailureCode(failure) != "image_copy_failed" {
				t.Fatal("cause identity or transfer diagnosis lost")
			}
		})
	}
}

func TestPreparationKeepsOuterHTTPStatusOverJoinedCause(t *testing.T) {
	for _, tc := range []struct {
		status int
		retry  bool
	}{{503, true}, {403, false}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			store, c, initial, _ := startPreparation(t)
			cause := errors.Join(errors.New("inner permanent detail"), &smithy.GenericAPIError{Code: "AccessDeniedException", Fault: smithy.FaultClient})
			failure := &install.Error{Reason: "outer_failure", Message: "authored outer failure", HTTPStatus: tc.status, Cause: cause}
			tasks := &preparationTasks{prepare: func(_ context.Context, o *Operation) (bool, error) {
				o.Native["prepare-start"] = time.Now().UTC().Format(time.RFC3339Nano)
				return false, failure
			}}
			result, err := (Worker{Controller: c, Tasks: tasks}).Tick(context.Background(), Tick{Operation: initial.Operation.ID, Execution: initial.Operation.Execution})
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if result.Failed == tc.retry || (saved.Operation.Phase == "prepare") != tc.retry || install.NativeFailureCode(failure) != "outer_failure" {
				t.Fatalf("joined cause overrode outer contract: result=%+v state=%+v code=%s", result, saved, install.NativeFailureCode(failure))
			}
		})
	}
}
