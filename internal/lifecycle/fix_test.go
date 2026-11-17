package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func heldFailure(t *testing.T) (*preparationReviewFixture, State, Candidate) {
	t.Helper()
	f := newPreparationReviewFixture(t)
	ctx := context.Background()
	st, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fix, err := f.a.Catalog.Latest(ctx, st.Binding)
	if err != nil {
		t.Fatal(err)
	}
	old := fixtureCandidate().Pinned()
	old.Version = "failed B"
	f.catalogDoc.Entries = append(f.catalogDoc.Entries, CatalogEntry{BundleID: old.Compatibility.BundleID})
	next := st
	next.AdmissionOpen, next.WritersOpen, next.AdmissionEpoch = false, false, 17
	o := next.Operation
	o.Target, o.Phase, o.Hold = old, "plan_failed", true
	o.PreviousAdmission, o.PreviousWriters = true, true
	o.PlanHash, o.Failure, o.BaselineKey = "failed-plan", "old target failed", "original-sql"
	o.FixtureKeys = []string{"original-fixture"}
	o.Native = map[string]string{"plan-prepared": "old-plan", "plan-prepared-hash": "old-hash", "plan-inspected": "old-inspected", "prepare-index": "9", "image-index": "3", "verified-sql": "old-check", "efs-baseline": "original-efs", "build-request/prepare-trusted/1/1": "prepare-trusted/1/1", "build-id/prepare-trusted/1/1": "terminal-B-build", "build-ended/prepare-trusted/1/1": "true", "build-status/prepare-trusted/1/1": "SUCCEEDED"}
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	o.Backup = &Backup{ID: "original", Operation: o.ID, Account: o.Source.Account, Region: o.Source.Region, Created: now, Expires: now.AddDate(0, 0, 60), Hold: true, Complete: true, SourceKey: "original-source", BaselineKey: o.BaselineKey, CredentialKey: "original-efs", ConfigurationKey: "original-config", InventoryKey: "original-inventory", QueueWatermark: "original-queue", Qualification: fingerprint(old.Compatibility.Restore), Resources: []BackupResource{{Kind: "aurora", Source: "cluster", Copy: "snapshot", Status: "available"}, {Kind: "dynamodb", Source: "table", Copy: "table-backup", Status: "AVAILABLE"}, {Kind: "efs", Source: "filesystem", Copy: "efs-point", Status: "COMPLETED"}, {Kind: "s3", Source: "bucket", Copy: "s3-point", Status: "COMPLETED"}}}
	if err = f.store.Save(ctx, st, next); err != nil {
		t.Fatal(err)
	}
	f.native.executions[o.Execution].Status = "FAILED"
	f.c = f.a.Controller(f.c.Machine)
	f.c.SFN = f.native
	f.w.Controller = f.c
	st, err = f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return f, st, fix
}

func preservedFixFacts(st State) string {
	o := st.Operation
	return fingerprint(struct {
		Source                                                 Binding
		Backup                                                 *Backup
		Baseline                                               string
		Fixtures                                               []string
		Admission, Writers, PreviousAdmission, PreviousWriters bool
		Epoch                                                  int64
		EFS                                                    string
	}{o.Source, o.Backup, o.BaselineKey, o.FixtureKeys, st.AdmissionOpen, st.WritersOpen, o.PreviousAdmission, o.PreviousWriters, st.AdmissionEpoch, o.Native["efs-baseline"]})
}

func TestForwardFixCatalogAndReviewKeepOriginalTarget(t *testing.T) {
	f, st, fix := heldFailure(t)
	ctx := context.Background()
	offer, err := f.a.ReviewFix(ctx, st)
	if err != nil || offer.Compatibility.BundleID != fix.Bundle.ID() {
		t.Fatalf("forward offer: %v", err)
	}
	for _, path := range []string{"/", "/guide"} {
		w := httptest.NewRecorder()
		HTTP{Controller: f.c}.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test"+path, nil), Actor{ID: 1})
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "Choose this qualified fix") != (path == "/") || !strings.Contains(body, "failed B") || !strings.Contains(body, "/actions/retry-plan") {
			t.Fatalf("review: %d %s", w.Code, body)
		}
	}
	after, _ := f.store.Read(ctx)
	if fingerprint(st) != fingerprint(after) || f.native.starts != 1 || f.cloud.starts != 0 {
		t.Fatal("GET changed target or launched native work")
	}
	original := append([]CatalogEntry(nil), f.catalogDoc.Entries...)
	for _, scenario := range []string{"older", "missing B", "withdrawn", "pin changed", "unqualified", "lookup", "accepted failure", "original source"} {
		t.Run(scenario, func(t *testing.T) {
			f.catalogDoc.Entries = append([]CatalogEntry(nil), original...)
			defer func() { f.catalogDoc.Entries = original; f.withdrawn.Store(false); f.catalogStatus.Store(0) }()
			switch scenario {
			case "older":
				f.catalogDoc.Entries[0], f.catalogDoc.Entries[1] = f.catalogDoc.Entries[1], f.catalogDoc.Entries[0]
			case "missing B":
				f.catalogDoc.Entries = f.catalogDoc.Entries[:1]
			case "withdrawn":
				f.withdrawn.Store(true)
			case "pin changed":
				f.catalogDoc.Entries[0].Release.SHA256 = strings.Repeat("f", 64)
			case "unqualified":
				f.catalogDoc.Entries[0].Sidecar = ObjectRef{}
			case "lookup":
				f.catalogStatus.Store(503)
			case "accepted failure":
				key := "failed-target/" + st.Operation.ID + "/prior"
				if err := f.store.Record(ctx, key, failedTarget{Target: fix.Pinned()}, nil); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := f.store.DeleteRecord(ctx, key); err != nil {
						t.Error(err)
					}
				}()
			case "original source":
				f.catalogDoc.Entries[0].BundleID = st.Operation.Source.Installed
			}
			if _, err := f.a.ReviewFix(ctx, st); err == nil {
				t.Fatal("unavailable forward fix offered")
			}
			w := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if w.Code != 200 || strings.Contains(w.Body.String(), "Choose this qualified fix") || !strings.Contains(w.Body.String(), "/actions/retry-plan") {
				t.Fatal("catalog failure removed retry or enabled fix")
			}
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err == nil {
				t.Fatal("old review authorized unavailable fix")
			}
		})
	}
}

func TestForwardFixNilNativeHTTPPreservesOriginalAuthority(t *testing.T) {
	f, st, fix := heldFailure(t)
	ctx := context.Background()
	st.Operation.Native = nil
	if err := f.store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	st, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Operation.Native != nil {
		t.Fatal("fixture did not retain a null native map")
	}
	facts := preservedFixFacts(st)
	w := postReviewedFix(t, f.c, st, fix)
	if w.Code != 303 {
		t.Fatalf("acceptance: %d %s", w.Code, w.Body.String())
	}
	after, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Operation.Target.Compatibility.BundleID != fix.Bundle.ID() || after.Operation.Native["held-fix"] != "true" || after.Operation.Attempt != st.Operation.Attempt+1 || preservedFixFacts(after) != facts {
		t.Fatal("null-map acceptance lost original backup, source or gate authority")
	}
}

func TestForwardFixPreparationGuardFailureIsSavedAndActionable(t *testing.T) {
	for _, scenario := range []string{"baseline changed", "backup incomplete", "admission reopened", "writers reopened"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			ctx := context.Background()
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			st, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "baseline changed":
				st.Operation.BaselineKey = "changed-baseline"
			case "backup incomplete":
				st.Operation.Backup.Complete = false
			case "admission reopened":
				st.AdmissionOpen = true
			case "writers reopened":
				st.WritersOpen = true
			}
			if err := f.store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			st, err = f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			facts, native := preservedFixFacts(st), fingerprint(st.Operation.Native)
			starts := f.cloud.starts
			result, err := f.w.Tick(ctx, Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution})
			if err != nil || !result.Failed || result.Done {
				t.Fatalf("guard failure was not durably reported: %+v %v", result, err)
			}
			failed, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if failed.Operation.Phase != "prepare_failed" || !strings.Contains(failed.Operation.Failure, "preparation authority changed") || preservedFixFacts(failed) != facts || fingerprint(failed.Operation.Native) != native || f.cloud.starts != starts {
				t.Fatal("guard failure lost authority, launched native preparation, or failed to save diagnostics")
			}
			page := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			body := page.Body.String()
			for _, want := range []string{"/actions/retry-prepare", "preparation authority changed"} {
				if !strings.Contains(body, want) {
					t.Fatalf("saved failure missing %q: %s", want, body)
				}
			}
			if strings.Contains(body, "Your current version is still running") || strings.Contains(failed.Operation.Failure, "cancel safely") {
				t.Fatal("held guard failure rendered ordinary preparation guidance")
			}
		})
	}
}

func TestForwardFixHTTPRestrictsOfferLookupToEligibleOwnerPage(t *testing.T) {
	for _, scenario := range []string{"plan failure", "pre-apply failure", "held preparation failure", "ordinary preparation failure", "backup failure", "checks failure", "post-apply failure", "canceling", "recovery required", "admin", "guide", "catalog unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			ctx := context.Background()
			actor, path, eligible := int64(1), "/", false
			switch scenario {
			case "plan failure", "catalog unavailable":
				eligible = true
			case "pre-apply failure":
				st.Operation.Phase, eligible = "apply_failed", true
			case "held preparation failure":
				st.Operation.Phase = "prepare_failed"
				st.Operation.Native["held-fix"], eligible = "true", true
			case "ordinary preparation failure":
				st.Operation.Phase, st.Operation.Hold = "prepare_failed", false
				st.AdmissionOpen, st.WritersOpen = true, true
			case "backup failure":
				st.Operation.Phase = "backup_failed"
			case "checks failure":
				st.Operation.Phase, st.Operation.ApplyStarted = "checks_failed", true
			case "post-apply failure":
				st.Operation.Phase, st.Operation.ApplyStarted = "apply_failed", true
				st.Operation.Native["controller/ControlHTTP/source"] = "1"
			case "canceling":
				st.Operation.Cancel = true
			case "recovery required":
				st.Operation.RecoveryRequired = true
			case "admin":
				actor = 9
			case "guide":
				path = "/guide"
			}
			if err := f.store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			st, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			c := f.c
			c.FixTarget = func(context.Context, State) (Candidate, error) {
				calls++
				if scenario == "catalog unavailable" {
					return Candidate{}, errors.New("no newer qualified fix is available; retry remains available")
				}
				return fix, nil
			}
			page := httptest.NewRecorder()
			HTTP{Controller: c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test"+path, nil), Actor{ID: actor})
			body := page.Body.String()
			wantCalls := 0
			if eligible {
				wantCalls = 1
			}
			if page.Code != 200 || calls != wantCalls {
				t.Fatalf("page performed inappropriate catalog lookup: status=%d calls=%d want=%d", page.Code, calls, wantCalls)
			}
			if strings.Contains(body, "Choose this qualified fix") != (eligible && scenario != "catalog unavailable") || strings.Contains(body, "Newer fix unavailable:") != (scenario == "catalog unavailable") {
				t.Fatalf("inapplicable offer/blocker or missing eligible offer: %s", body)
			}
			after, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if fingerprint(after) != fingerprint(st) {
				t.Fatal("view changed the accepted update")
			}
		})
	}
}

func TestForwardFixAcceptanceFreshPreparationAndOriginalPlan(t *testing.T) {
	f, st, fix := heldFailure(t)
	ctx := context.Background()
	facts := preservedFixFacts(st)
	f.native.lost = true
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err == nil {
		t.Fatal("lost start falsely confirmed")
	}
	accepted, _ := f.store.Read(ctx)
	o := accepted.Operation
	if o.ID != st.Operation.ID || o.Attempt != 2 || o.Predecessor != st.Operation.Execution || o.Target.Compatibility.BundleID != fix.Bundle.ID() || !o.Hold || o.ApplyStarted || preservedFixFacts(accepted) != facts {
		t.Fatal("acceptance replaced original authority")
	}
	if o.PlanHash != "" || o.Native["plan-inspected"] != "" || o.Native["image-index"] != "" || o.Native["verified-sql"] != "" || o.Native["build-id/prepare-trusted/1/1"] != "terminal-B-build" {
		t.Fatal("old progress certified fix or native identity lost")
	}
	var old failedTarget
	if err := f.store.get(ctx, fmt.Sprintf("failed-target/%s/1/%d", o.ID, st.Revision), &old); err != nil || old.Target.Compatibility.BundleID != st.Operation.Target.Compatibility.BundleID || old.PlanHash != "failed-plan" || old.Progress["plan-inspected"] != "old-inspected" {
		t.Fatalf("old accepted diagnostics: %v", err)
	}
	if err := f.c.EnsureExecution(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	if f.native.starts != 2 {
		t.Fatal("lost start duplicated execution")
	}
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); !errors.Is(err, ErrStale) {
		t.Fatalf("duplicate: %v", err)
	}
	// Delayed B worker/helper cannot act against C even if worker pins coincide.
	if _, err := f.w.Tick(ctx, Tick{Operation: o.ID, Execution: st.Operation.Execution}); err == nil {
		t.Fatal("stale B worker accepted")
	}
	env := map[string]string{"MAR_OPERATION_ID": o.ID, "MAR_BUILD_MODE": "prepare-trusted", "MAR_BUILD_KEY": "prepare-trusted/1/1", "MAR_EXECUTION": st.Operation.Execution, "MAR_ATTEMPT": "1", "MAR_WORKER_SHA256": st.Operation.Target.Compatibility.WorkerSHA, "CODEBUILD_BUILD_ID": "terminal-B-build"}
	if err := RunBuild(ctx, f.a, func(k string) string { return env[k] }); !errors.Is(err, ErrStale) {
		t.Fatalf("stale B helper: %v", err)
	}
	// A correctly registered C helper crosses the held preparation fence and
	// reaches the real SDK-facing ECR boundary. The synthetic endpoint throttles.
	f.cloud.complete = false
	f.tick()
	f.tick()
	for id, vars := range f.cloud.jobs {
		vars["CODEBUILD_BUILD_ID"] = id
		err := RunBuild(ctx, f.a, func(k string) string { return vars[k] })
		var api smithy.APIError
		if !errors.As(err, &api) || api.ErrorCode() != "ThrottlingException" {
			t.Fatalf("held C helper did not reach SDK preparation: %v", err)
		}
	}
	f.cloud.complete = true
	planned := f.until("plan", 14)
	if preservedFixFacts(planned) != facts || planned.Operation.ApplyStarted || f.cloud.starts != len(install.Targets)+1 {
		t.Fatal("held prep reclosed gates, rebacked up, mutated release or reused B receipts")
	}
	for _, vars := range f.cloud.jobs {
		if vars["MAR_EXECUTION"] != planned.Operation.Execution || vars["MAR_WORKER_SHA256"] != fix.Compatibility.WorkerSHA {
			t.Fatal("wrong target helper")
		}
	}
	// Run the existing planner against the retained original source inventory.
	api, observed := resumeCloudAPI(t, fix.Bundle)
	assets, err := install.InspectIdentity(ctx, api, "assets")
	if err != nil {
		t.Fatal(err)
	}
	app, err := install.InspectIdentity(ctx, api, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.a.Cache.Write(ctx, sourceKey(planned.Operation), SourceInventory{Assets: assets, App: app}); err != nil {
		t.Fatal(err)
	}
	f.a.CFN = api
	f.tick()
	ready := f.until("apply", 2)
	if ready.Operation.PlanHash == "" || ready.Operation.Native["plan-inspected"] == "old-inspected" || ready.Operation.ApplyStarted || preservedFixFacts(ready) != facts || len(observed.urls) != 2 {
		t.Fatal("fix lacks fresh original-source plan")
	}
	checkPinnedTemplates(t, f.a.Cache, observed.urls, fix.Bundle)
}

func TestForwardFixRefusesUnsafeOwnerAndNativeStates(t *testing.T) {
	for _, scenario := range []string{"nonowner", "stale", "same target", "unqualified", "partial apply", "recovery", "cancel", "open admission", "open writers", "source changed", "source updating", "running predecessor", "pending task", "pending build", "missing backup"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			ctx := context.Background()
			owner, revision := int64(1), st.Revision
			switch scenario {
			case "nonowner":
				owner = 9
			case "stale":
				revision--
			case "same target":
				f.c.FixTarget = func(context.Context, State) (Candidate, error) { return fixtureCandidate(), nil }
			case "unqualified":
				f.c.FixTarget = func(context.Context, State) (Candidate, error) { c := fix; c.EvidenceVerified = false; return c, nil }
			case "partial apply":
				st.Operation.ApplyStarted = true
			case "recovery":
				st.Operation.RecoveryRequired = true
			case "cancel":
				st.Operation.Cancel = true
			case "open admission":
				st.AdmissionOpen = true
			case "open writers":
				st.WritersOpen = true
			case "source changed":
				st.Binding.AppRevision = "changed"
			case "source updating":
				f.c.CheckSource = func(context.Context, Binding) error { return errors.New("stack is updating") }
			case "running predecessor":
				f.native.executions[st.Operation.Execution].Status = "RUNNING"
			case "pending task":
				if err := f.store.Record(ctx, "task/pending", taskOwner{Execution: st.Operation.Execution, NotBefore: time.Now().Add(time.Hour).Unix()}, nil); err != nil {
					t.Fatal(err)
				}
			case "pending build":
				delete(st.Operation.Native, "build-ended/prepare-trusted/1/1")
				f.cloud.complete = false
				f.cloud.jobs["terminal-B-build"] = map[string]string{"MAR_OPERATION_ID": st.Operation.ID, "MAR_BUILD_KEY": "prepare-trusted/1/1", "MAR_WORKER_SHA256": st.Operation.Target.Compatibility.WorkerSHA}
			case "missing backup":
				st.Operation.Backup = nil
			}
			before, _ := f.store.Read(ctx)
			if err := f.store.Save(ctx, before, st); err != nil {
				t.Fatal(err)
			}
			live, _ := f.store.Read(ctx)
			if scenario != "stale" {
				revision = live.Revision
			}
			token := Readiness(live, fix)
			if err := f.c.AcceptFix(ctx, owner, revision, token); err == nil {
				t.Fatal("unsafe fix accepted")
			}
			after, _ := f.store.Read(ctx)
			if fingerprint(live) != fingerprint(after) {
				t.Fatal("refusal changed target, gates or holds")
			}
		})
	}
}

type fixCASFailure struct{ maintenance.API }

func (f fixCASFailure) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, item := range in.TransactItems {
		if item.Put != nil {
			if _, ok := item.Put.Item["revision"]; ok {
				return nil, &dt.TransactionCanceledException{CancellationReasons: []dt.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
			}
		}
	}
	return f.API.TransactWriteItems(ctx, in, opts...)
}

func TestForwardFixLostControlCASRecordsOnlyAlreadyAcceptedTarget(t *testing.T) {
	f, st, fix := heldFailure(t)
	f.c.Store.API = fixCASFailure{f.c.Store.API}
	if err := f.c.AcceptFix(context.Background(), 1, st.Revision, Readiness(st, fix)); !errors.Is(err, ErrStale) {
		t.Fatalf("CAS: %v", err)
	}
	after, _ := f.store.Read(context.Background())
	if fingerprint(after) != fingerprint(st) {
		t.Fatal("lost CAS changed accepted operation")
	}
	rows, err := f.store.query(context.Background(), "failed-target/"+st.Operation.ID+"/")
	if err != nil || len(rows) != 1 {
		t.Fatalf("old snapshot: %v", err)
	}
	var record failedTarget
	if err = json.Unmarshal([]byte(rows[0]["data"].(*dt.AttributeValueMemberS).Value), &record); err != nil || record.Target.Compatibility.BundleID != st.Operation.Target.Compatibility.BundleID {
		t.Fatal("phantom accepted C")
	}
}

func TestForwardFixHeldPreparationFailureRetryAndCancellation(t *testing.T) {
	for _, action := range []string{"retry-prepare", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			ctx := context.Background()
			facts := preservedFixFacts(st)
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			f.cloud.failed, f.cloud.diagnostic = true, true
			failed := f.until("prepare_failed", 4)
			if preservedFixFacts(failed) != facts || failed.Operation.ApplyStarted {
				t.Fatal("failed held preparation lost authority")
			}
			page := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if !strings.Contains(page.Body.String(), "original recovery copies stay held") || !strings.Contains(page.Body.String(), "/actions/retry-prepare") || strings.Contains(page.Body.String(), "/actions/cancel") {
				t.Fatal("held failure is not actionable")
			}
			f.native.executions[failed.Operation.Execution].Status = "FAILED"
			if err := f.c.Action(ctx, 1, failed.Revision, action); err != nil {
				t.Fatal(err)
			}
			f.cloud.failed, f.cloud.diagnostic = false, false
			if action == "retry-prepare" {
				next := f.until("plan", 14)
				if preservedFixFacts(next) != facts {
					t.Fatal("held retry replaced baseline or previous gates")
				}
			} else {
				next := f.until("canceled", 2)
				if !next.AdmissionOpen || !next.WritersOpen || next.Operation.Backup.Hold || next.Operation.ApplyStarted {
					t.Fatal("held cancel did not restore prior gates safely")
				}
			}
		})
	}
}
