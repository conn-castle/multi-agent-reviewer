package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func handoffAfterRejectedPreparationLaunch(t *testing.T) (*preparationReviewFixture, State) {
	t.Helper()
	f := newPreparationReviewFixture(t)
	f.cloud.reject = true
	f.tick()       // SHA-checked worker cache
	st := f.tick() // actual SDK client rejection, fenced first request
	if st.Operation.Native["build-fenced/prepare-trusted/1/1"] != "UNREGISTERED_FENCED" {
		t.Fatal("launch was not rejected and fenced")
	}
	f.cloud.mu.Lock()
	f.cloud.reject = false
	f.cloud.mu.Unlock()
	st = f.until("drain", len(install.Targets)+3)
	if !st.Operation.Hold || st.AdmissionOpen || !st.WritersOpen {
		t.Fatal("fixture did not cross actual admission handoff")
	}
	return f, st
}

func TestFencedPreparationRequestsRemainInertDuringHeldCancelAndBackupRetry(t *testing.T) {
	for _, action := range []string{"cancel", "retry-backup"} {
		t.Run(action, func(t *testing.T) {
			f, st := handoffAfterRejectedPreparationLaunch(t)
			ctx := context.Background()
			if action == "retry-backup" {
				st = f.until("backup", 2) // real drain closes writers before backup
				if err := f.a.Failure(ctx, Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err != nil {
					t.Fatal(err)
				}
				st, _ = f.store.Read(ctx)
				if st.Operation.Phase != "backup_failed" {
					t.Fatal("failure did not cross runtime boundary")
				}
				f.native.executions[st.Operation.Execution].Status = "FAILED"
			}
			id := st.Operation.ID
			if err := f.c.Action(ctx, 1, st.Revision, action); err != nil {
				t.Fatal(err)
			}
			st = f.tick()
			if st.Operation.ID != id || st.Operation.Native["build-ended/prepare-trusted/1/1"] != "" {
				t.Fatal("recovery changed operation or fabricated unregistered termination")
			}
			if action == "cancel" {
				if st.Operation.Phase != "canceled" || !st.AdmissionOpen || !st.WritersOpen || st.Operation.Hold {
					t.Fatalf("held cancel wedged: %+v", st)
				}
			} else if st.Operation.Phase != "backup" || st.Operation.Native["reconciled-execution"] != st.Operation.Execution || st.AdmissionOpen || st.WritersOpen || !st.Operation.Hold {
				t.Fatalf("backup retry failed predecessor reconciliation: %+v", st)
			}
		})
	}
}

func TestHeldReconciliationDoesNotSkipOrdinaryRequestsWithFenceMarkers(t *testing.T) {
	for _, kind := range []string{"build", "sql"} {
		t.Run(kind, func(t *testing.T) {
			f, st := handoffAfterRejectedPreparationLaunch(t)
			key := "inventory-ordinary/1"
			next := st
			value := key
			if kind == "sql" {
				value = strings.Repeat("a", 64)
			}
			next.Operation.Native[kind+"-request/"+key] = value
			next.Operation.Native["build-fenced/"+key] = "UNREGISTERED_FENCED"
			if err := f.store.Save(context.Background(), st, next); err != nil {
				t.Fatal(err)
			}
			st, _ = f.store.Read(context.Background())
			if err := f.c.Action(context.Background(), 1, st.Revision, "cancel"); err != nil {
				t.Fatal(err)
			}
			if result, err := f.w.Tick(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err == nil || result.Done {
				t.Fatalf("ordinary %s request bypassed proof: %+v %v", kind, result, err)
			}
			live, _ := f.store.Read(context.Background())
			if live.Operation.Terminal() || !live.Operation.Hold || live.AdmissionOpen {
				t.Fatal("unconfirmed ordinary request reopened service")
			}
		})
	}
}

func TestHeldRegisteredPreparationBuildStillRequiresStopAndCompleteWithFenceMarker(t *testing.T) {
	f := newPreparationReviewFixture(t)
	f.cloud.complete = false
	f.tick()
	st := f.tick() // actual registered live native job
	key := "prepare-trusted/1/1"
	// Held recovery must retain native proof even if a stray fence marker is
	// present alongside a registered identity. No completion receipt is seeded.
	next := st
	next.AdmissionOpen = false
	next.Operation.Phase = "drain"
	next.Operation.Hold = true
	next.Operation.Native["build-fenced/"+key] = "UNREGISTERED_FENCED"
	if err := f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.Read(context.Background())
	if err := f.c.Action(context.Background(), 1, st.Revision, "cancel"); err != nil {
		t.Fatal(err)
	}
	st = f.tick()
	if !f.cloud.stop || st.Operation.Phase == "canceled" || st.Operation.Native["build-ended/"+key] != "" {
		t.Fatal("registered build bypassed stop/termination proof")
	}
	f.cloud.mu.Lock()
	f.cloud.complete = true
	f.cloud.mu.Unlock()
	st = f.tick()
	if st.Operation.Phase != "canceled" || st.Operation.Native["build-ended/"+key] != "true" {
		t.Fatal("authoritative termination did not release held cancellation")
	}
}

func TestPreparationLaunchRetriesLogSafeSDKCauseThroughExhaustion(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			var output bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
			defer slog.SetDefault(previous)
			f := newPreparationReviewFixture(t)
			f.cloud.ambiguous = ambiguous
			f.cloud.reject = !ambiguous
			st := f.until("prepare_failed", 20)
			code, want := "AWS AccountLimitExceededException", 3
			if ambiguous {
				code, want = "AWS InternalFailure", 9
			}
			found := 0
			for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
				var event map[string]any
				if json.Unmarshal([]byte(line), &event) != nil {
					t.Fatal("invalid structured log")
				}
				if event["msg"] != "lifecycle_preparation_retry" {
					continue
				}
				found++
				if event["level"] != "WARN" || event["reason"] != code || event["operation"] != st.Operation.ID || event["execution"] != st.Operation.Execution || event["key"] == "" || event["error_type"] == "" {
					t.Fatalf("incomplete safe retry diagnostic: %v", event)
				}
			}
			if found != want || strings.Contains(output.String(), "capacity") || strings.Contains(output.String(), "unconfirmed") {
				t.Fatalf("retry cause missing or raw SDK body exposed: %s", output.String())
			}
			if !strings.Contains(st.Operation.Failure, "Couldn’t prepare review tools") {
				t.Fatal("retry exhaustion lost failure outcome")
			}
		})
	}
}

type preparationReceiptReadFault struct {
	RecoveryObjects
	failed *s3.Client
	active atomic.Bool
	key    string
}

func (c *preparationReceiptReadFault) GetObject(ctx context.Context, in *s3.GetObjectInput, options ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == c.key && c.active.Load() {
		return c.failed.GetObject(ctx, in, options...)
	}
	return c.RecoveryObjects.GetObject(ctx, in, options...)
}

func TestPreparationCompletedVerificationReceiptReadRetriesOnlyTransientSDKFailure(t *testing.T) {
	for _, kind := range []string{"transient", "missing", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			var st State
			for range len(install.Targets) + 3 {
				st = f.tick()
				if st.Operation.Native["build-id/prepare-verify/1/1"] != "" {
					break
				}
			}
			if st.Operation.Native["build-id/prepare-verify/1/1"] == "" {
				t.Fatal("final verification was not submitted")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "transient":
					w.WriteHeader(503)
					fmt.Fprint(w, `<Error><Code>ServiceUnavailable</Code><Message>untrusted receipt server body</Message></Error>`)
				case "missing":
					w.WriteHeader(404)
					fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
				case "invalid":
					w.Header().Set("X-Amz-Server-Side-Encryption", "aws:kms")
					w.Header().Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", f.a.Cache.KeyARN)
					w.Header().Set("X-Amz-Meta-Sha256", "wrong")
					fmt.Fprint(w, `tampered`)
				}
			}))
			defer server.Close()
			cache := &preparationReceiptReadFault{RecoveryObjects: f.a.Cache.API, failed: s3.NewFromConfig(syntheticConfig(server.URL), func(o *s3.Options) { o.UsePathStyle = true }), key: "operations/" + st.Operation.ID + "/build/prepare-verify/1/1.json"}
			cache.active.Store(true)
			f.a.Cache.API = cache
			starts := f.cloud.starts
			st = f.tick()
			if kind != "transient" {
				if st.Operation.Phase != "prepare_failed" || !st.AdmissionOpen || st.Operation.Hold {
					t.Fatal("missing/invalid receipt authorized handoff or pending retry")
				}
				return
			}
			for range 2 {
				if st.Operation.Phase != "prepare" || st.Operation.Native["build-ended/prepare-verify/1/1"] != "true" || !st.AdmissionOpen || st.Operation.Hold || f.cloud.starts != starts {
					t.Fatal("receipt blip forced failure/resubmission/handoff")
				}
				st = f.tick()
			}
			cache.active.Store(false)
			st = f.tick()
			if st.Operation.Phase != "drain" || f.cloud.starts != starts {
				t.Fatal("receipt recovery did not reuse completed verification")
			}
		})
	}
}

func retryPreparationWithRunningPredecessor(t *testing.T) (*preparationReviewFixture, State) {
	t.Helper()
	f := newPreparationReviewFixture(t)
	f.cloud.complete = false
	f.tick()
	st := f.tick()
	if err := f.a.Failure(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.Read(context.Background())
	f.native.executions[st.Operation.Execution].Status = "FAILED"
	if err := f.c.Action(context.Background(), 1, st.Revision, "retry-prepare"); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.Read(context.Background())
	return f, st
}

func TestPreparationPredecessorThrottleKeepsOnePersistedBudgetAndRecoversAutomatically(t *testing.T) {
	f, st := retryPreparationWithRunningPredecessor(t)
	f.cloud.mu.Lock()
	f.cloud.batchFailure = "throttle"
	f.cloud.mu.Unlock()
	attempt := st.Operation.Attempt
	st = f.tick()
	start := st.Operation.Native["prepare-start"]
	if _, err := time.Parse(time.RFC3339Nano, start); err != nil {
		t.Fatal("predecessor retry did not persist a valid budget")
	}
	st = f.tick()
	if st.Operation.Native["prepare-start"] != start || st.Operation.Phase != "prepare" || st.Operation.Attempt != attempt || st.Operation.Native["reconciled-execution"] != "" || !st.AdmissionOpen || st.Operation.Hold {
		t.Fatal("transient predecessor observation reset budget, failed, or skipped proof")
	}
	f.cloud.mu.Lock()
	f.cloud.batchFailure = ""
	f.cloud.mu.Unlock()
	st = f.tick()
	if !f.cloud.stop || st.Operation.Native["reconciled-execution"] != "" || st.Operation.Phase != "prepare" {
		t.Fatal("StopBuild response replaced termination proof")
	}
	f.cloud.mu.Lock()
	f.cloud.complete = true
	f.cloud.mu.Unlock()
	st = f.until("drain", len(install.Targets)+3)
	if st.Operation.Attempt != attempt || st.Operation.Native["prepare-start"] != start || st.Operation.Native["reconciled-execution"] != st.Operation.Execution {
		t.Fatal("predecessor recovery required another owner retry")
	}
}

func TestPreparationPredecessorPermanentAndInvalidBudgetFailuresRemainErrors(t *testing.T) {
	for _, kind := range []string{"permanent", "missing", "expired", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			f, st := retryPreparationWithRunningPredecessor(t)
			next := st
			if kind == "expired" {
				next.Operation.Native["prepare-start"] = time.Now().Add(-121 * time.Minute).UTC().Format(time.RFC3339Nano)
			}
			if kind == "invalid" {
				next.Operation.Native["prepare-start"] = "invalid"
			}
			if err := f.store.Save(context.Background(), st, next); err != nil {
				t.Fatal(err)
			}
			f.cloud.mu.Lock()
			f.cloud.batchFailure = kind
			if kind == "expired" || kind == "invalid" {
				f.cloud.batchFailure = "throttle"
			}
			f.cloud.mu.Unlock()
			if result, err := f.w.Tick(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err == nil || result.Done {
				t.Fatalf("permanent/invalid predecessor failure became pending success: %+v %v", result, err)
			}
		})
	}
	if preparationPending(&Operation{Native: map[string]string{"prepare-start": time.Now().UTC().Format(time.RFC3339Nano)}}, ErrStale) {
		t.Fatal("stale ownership classified as retryable")
	}
}
