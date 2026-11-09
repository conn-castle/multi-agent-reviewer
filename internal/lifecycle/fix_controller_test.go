package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Numeric immutable versions, aliases and latest code are independently modeled.
// The acceptance path has only GET authority; effects start in the worker.
type fixControllerCloud struct {
	recoveryReads                      map[string]int
	recoveryDrift                      string
	retainBaseFailure                  bool
	aliasWrites                        int
	controllers                        map[string]string
	active, latest                     map[string]string
	recovery                           map[string]string
	lostRecovery                       bool
	beforeRecoveryWrite                func()
	afterRecoveryRead                  func()
	published                          map[string]string
	digests                            map[string]string
	probes                             map[string]int
	latestReads                        map[string]int
	scenario                           string
	mutations                          int
	lostPublish, lostAlias, lostUpdate bool
	status                             map[string]string
}

func (n *fixControllerCloud) digest(name, version string) string {
	if version == "$LATEST" {
		return n.latest[name]
	}
	if version == "3" {
		return n.published[name]
	}
	return n.digests[version]
}

func (n *fixControllerCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
		send(map[string]any{"Parameter": map[string]string{"Value": string(mustJSON(controllerOutputs{Controllers: n.controllers}))}})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		http.Error(w, "unknown", 404)
		return
	}
	function := parts[2]
	name := strings.TrimPrefix(function, "arn:aws:lambda:us-east-1:111122223333:function:controller-")
	if _, ok := controllerModes[name]; !ok {
		http.Error(w, "unknown function", 404)
		return
	}
	if r.Method != "GET" {
		n.mutations++
	}
	cfg := func(version string) map[string]any {
		digest := n.digest(name, version)
		role := "arn:aws:iam::111122223333:role/controller"
		env := map[string]string{"MAR_HANDLER_MODE": controllerModes[name], "PRESERVED": "original"}
		if n.scenario == "mode" {
			env["MAR_HANDLER_MODE"] = "unexpected"
		}
		if version != "1" && n.scenario == "role" {
			role += "-drift"
		}
		if version != "1" && n.scenario == "environment" {
			env["PRESERVED"] = "drift"
		}
		status := "Successful"
		if version == "$LATEST" && n.status[name] != "" {
			status = n.status[name]
		}
		if version == "$LATEST" && n.scenario == "busy" {
			status = "InProgress"
		}
		return map[string]any{"Version": version, "Role": role, "CodeSha256": digest, "Environment": map[string]any{"Variables": env}, "LastUpdateStatus": status, "RevisionId": "revision"}
	}
	if len(parts) == 5 && parts[3] == "aliases" {
		version := n.active[name]
		recoveryChanged := false
		if parts[4] == "recovery" {
			if n.scenario == "missing recovery" {
				send(nil)
				return
			}
			if n.scenario == "missing recovery native" {
				w.Header().Set("X-Amzn-ErrorType", "ResourceNotFoundException")
				w.WriteHeader(404)
				send(map[string]string{"message": "missing"})
				return
			}
			if n.recoveryReads == nil {
				n.recoveryReads = map[string]int{}
			}
			n.recoveryReads[name]++
			recoveryChanged = n.recoveryDrift != "" && n.recoveryReads[name] > 1
			version = "1"
			if n.recovery != nil {
				version = n.recovery[name]
			}
			if recoveryChanged && n.recoveryDrift == "version" {
				version = "2"
			}
			if n.scenario == "recovery" {
				version = "2"
			}
		}
		if r.Method == "PUT" {
			n.aliasWrites++
			var body struct{ FunctionVersion string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if parts[4] == "recovery" {
				if n.beforeRecoveryWrite != nil {
					n.beforeRecoveryWrite()
				}
				if n.recovery == nil {
					http.Error(w, "recovery mutation forbidden", 403)
					return
				}
				n.recovery[name] = body.FunctionVersion
				if n.lostRecovery {
					n.lostRecovery = false
					http.Error(w, "lost recovery response", 500)
					return
				}
			} else {
				n.active[name] = body.FunctionVersion
			}
			version = body.FunctionVersion
			if n.lostAlias {
				n.lostAlias = false
				http.Error(w, "lost alias response", 500)
				return
			}
		}
		out := map[string]any{"FunctionVersion": version, "RevisionId": "alias-revision"}
		if n.scenario == "weighted" || n.scenario == "weighted recovery" && parts[4] == "recovery" || recoveryChanged && n.recoveryDrift == "weights" {
			out["RoutingConfig"] = map[string]any{"AdditionalVersionWeights": map[string]float64{"9": 0.1}}
		}
		if r.Method == "GET" && parts[4] == "recovery" && n.afterRecoveryRead != nil {
			n.afterRecoveryRead()
		}
		send(out)
		return
	}
	if len(parts) == 4 {
		switch parts[3] {
		case "code":
			if n.status == nil {
				n.status = map[string]string{}
			}
			var body struct{ ImageUri string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if n.retainBaseFailure {
				n.retainBaseFailure = false
				n.status[name] = "Failed"
				send(cfg("$LATEST"))
				return
			}
			n.status[name] = "Successful"
			_, n.latest[name], _ = strings.Cut(body.ImageUri, "@")
			if n.lostUpdate {
				n.lostUpdate = false
				http.Error(w, "lost update response", 500)
				return
			}
			send(cfg("$LATEST"))
			return
		case "versions":
			if r.Method == "POST" {
				if n.latest[name] == "" || (n.published[name] != "" && n.published[name] != n.latest[name]) {
					w.Header().Set("X-Amzn-ErrorType", "InvalidParameterValueException")
					http.Error(w, "fixture requires a current image and supports one new image per function", http.StatusBadRequest)
					return
				}
				// Publish the actual last code-update image; a lost response must
				// retain the same immutable version on retry.
				if n.published[name] == "" {
					n.published[name] = n.latest[name]
				}
				if n.lostPublish {
					n.lostPublish = false
					http.Error(w, "lost publish response", 500)
					return
				}
				send(cfg("3"))
				return
			}
			versions := []any{cfg("1"), cfg("2")}
			if n.published[name] != "" {
				versions = append(versions, cfg("3"))
			}
			send(map[string]any{"Versions": versions})
			return
		case "invocations":
			version := r.URL.Query().Get("Qualifier")
			n.probes[name+":"+version]++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if n.scenario == "bad probe" {
				send(map[string]string{"protocol": "invalid"})
				return
			}
			if n.scenario == "probe" {
				http.Error(w, "failed probe", 500)
				return
			}
			send(map[string]string{"protocol": Protocol, "operation": body["id"], "mode": controllerModes[name]})
			return
		}
	}
	version := r.URL.Query().Get("Qualifier")
	if version == "" {
		version = "$LATEST"
		if n.scenario == "unknown after proof" {
			if n.latestReads == nil {
				n.latestReads = map[string]int{}
			}
			n.latestReads[name]++
			if n.latestReads[name] > 1 {
				n.latest[name] = "sha256:" + strings.Repeat("f", 64)
			}
		}
	}
	if version == "active" {
		version = n.active[name]
	}
	if version == "1" && n.scenario == "deleted source" {
		http.Error(w, "deleted", 404)
		return
	}
	digest := n.digest(name, version)
	if digest == "" {
		w.Header().Set("X-Amzn-ErrorType", "ResourceNotFoundException")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	send(map[string]any{"Configuration": cfg(version), "Code": map[string]string{"ResolvedImageUri": "111122223333.dkr.ecr.us-east-1.amazonaws.com/images@" + digest}})
}
func controllerHeldFailure(t *testing.T, unchanged bool, preservation ...SourceInventory) (*preparationReviewFixture, State, Candidate, *partialFixCloud, *fixControllerCloud) {
	t.Helper()
	f, st, fix, stacks, _ := partialHeldFailure(t, preservation...)
	o := st.Operation
	o.Phase = "checks_failed"
	n := &fixControllerCloud{controllers: map[string]string{}, active: map[string]string{}, latest: map[string]string{}, published: map[string]string{}, probes: map[string]int{}, digests: map[string]string{"1": o.Source.ControllerDigest, "2": o.Target.Compatibility.ControllerDigest}}
	if !unchanged {
		n.digests["2"] = "sha256:" + strings.Repeat("b", 64)
		o.Target.Compatibility.ControllerDigest = n.digests["2"]
	}
	for name := range controllerModes {
		function := "arn:aws:lambda:us-east-1:111122223333:function:controller-" + name
		n.controllers[name] = function
		n.active[name] = "2"
		n.latest[name] = n.digests["2"]
		prefix := "controller/" + name + "/"
		o.Native[prefix+"source"] = "1"
		o.Native[prefix+"function"] = function
		o.Native[prefix+"installed"] = "2"
		o.Native[prefix+"accepted"] = "2"
	}
	o.Native["execution-worker"] = n.controllers["PhaseWorker"] + ":1"
	o.Native["execution-failure"] = n.controllers["Failure"] + ":1"
	o.Native["installed-controller-digest"] = n.digests["2"]
	server := httptest.NewServer(n)
	t.Cleanup(server.Close)
	f.a.SSM = ssm.NewFromConfig(syntheticConfig(server.URL))
	f.a.Lambda = lambda.NewFromConfig(syntheticConfig(server.URL))
	if err := f.store.Save(context.Background(), st, st); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.Read(context.Background())
	input, err := operationInput(st.Operation)
	if err != nil {
		t.Fatal(err)
	}
	f.native.executions[o.Execution].Input = aws.String(input)
	f.c = f.a.Controller(f.c.Machine)
	f.c.SFN = f.native
	f.w.Controller = f.c
	return f, st, fix, stacks, n
}

func TestControllerStageFixOwnerAcceptanceAndFreshSixProbes(t *testing.T) {
	for _, unchanged := range []bool{false, true} {
		t.Run(fmt.Sprint("unchanged=", unchanged), func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, stacks, n := controllerHeldFailure(t, unchanged)
			facts := preservedFixFacts(st)
			oldPlan := st.Operation.PlanHash
			get := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(get, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if get.Code != 200 || !strings.Contains(get.Body.String(), "Choose this qualified fix") || !strings.Contains(get.Body.String(), "Run checks again") || n.mutations != 0 {
				t.Fatalf("GET %d %s", get.Code, get.Body.String())
			}
			st.Operation.Native["fixture-input"] = "old-fixture-input"
			st.Operation.Native["fixture-run"] = "old-fixture-run"
			if err := f.store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			st, _ = f.store.Read(ctx)
			if w := postReviewedFix(t, f.c, st, fix); w.Code != 303 {
				t.Fatalf("accept %d %s", w.Code, w.Body.String())
			}
			accepted, _ := f.store.Read(ctx)
			if preservedFixFacts(accepted) != facts || accepted.Operation.Native["fix-base-hash"] != oldPlan {
				t.Fatal("lost original protection or applied B anchor")
			}
			var old failedTarget
			if err := f.store.get(ctx, accepted.Operation.Native["fix-controller-base"], &old); err != nil || old.Progress["controller/ControlHTTP/installed"] != "2" || old.Progress["fixture-run"] != "old-fixture-run" || accepted.Operation.Native["fixture-run"] != "" {
				t.Fatalf("predecessor evidence %v", err)
			}
			// Real preparation and both guarded plan inspections run with retained B live.
			stacks.readOnly = false
			f.until("plan", 16)
			stacks.planRelease = fix.Bundle.ID()
			creates, inspections := stacks.creates, stacks.inspections
			ready := f.until("apply", 3)
			if stacks.creates-creates != 2 || stacks.inspections-inspections != 2 || stacks.executions != 0 || ready.Operation.PlanHash == oldPlan {
				t.Fatal("C pair was not freshly inspected against B")
			}
			// Use the real worker Apply boundary, including first-write held-fix removal.
			n.lostPublish, n.lostAlias, n.lostUpdate = !unchanged, !unchanged, !unchanged
			failures := 0
			for i := 0; i < 90; i++ {
				current, err := f.store.Read(ctx)
				if err != nil || current.Operation == nil {
					t.Fatalf("read rollout before tick %d: table=%s operation=%v err=%v", i, f.store.Table, current.Operation, err)
				}
				_, err = f.w.Tick(ctx, Tick{Operation: current.Operation.ID, Execution: current.Operation.Execution})
				if err != nil {
					t.Fatal(err)
				}
				current, err = f.store.Read(ctx)
				if err != nil || current.Operation == nil {
					t.Fatalf("read rollout after tick %d: table=%s operation=%v err=%v", i, f.store.Table, current.Operation, err)
				}
				if current.Operation.Phase == "apply_failed" {
					failures++
					if failures > 3 {
						t.Fatalf("unexpected rollout failure: %s", current.Operation.Failure)
					}
					f.native.executions[current.Operation.Execution].Status = "FAILED"
					if err := f.c.Action(ctx, 1, current.Revision, "resume"); err != nil {
						t.Fatal(err)
					}
				}
				if current.Operation.Phase == "verify" {
					break
				}
			}
			installed, _ := f.store.Read(ctx)
			if installed.Operation.Phase != "verify" || installed.Operation.Native["held-fix"] != "" {
				t.Fatalf("did not reach verification: %s %s", installed.Operation.Phase, installed.Operation.Failure)
			}
			if err := f.a.VerifyController(ctx, installed.Operation); err != nil {
				t.Fatal(err)
			}
			version := "3"
			if unchanged {
				version = "2"
			}
			for name := range controllerModes {
				if n.active[name] != version || n.probes[name+":"+version] != 1 {
					t.Fatalf("%s active=%s probes=%v", name, n.active[name], n.probes)
				}
			}
			if preservedFixFacts(installed) != facts {
				t.Fatal("rollout changed protected original facts")
			}
			// A fully applied C may choose D and must advance the existing anchor to C.
			installed.Operation.Phase = "checks_failed"
			if err := f.store.Save(ctx, installed, installed); err != nil {
				t.Fatal(err)
			}
			installed, _ = f.store.Read(ctx)
			f.native.executions[installed.Operation.Execution].Status = "FAILED"
			d := laterFixCatalog(t, f, installed)
			c := f.a.Controller(f.c.Machine)
			c.SFN = f.native
			if w := postReviewedFix(t, c, installed, d); w.Code != 303 {
				t.Fatalf("D accept %d %s", w.Code, w.Body.String())
			}
			later, _ := f.store.Read(ctx)
			if later.Operation.Native["fix-base-hash"] != installed.Operation.PlanHash || later.Operation.Native["fix-controller-base"] == accepted.Operation.Native["fix-controller-base"] {
				t.Fatal("D lost actual applied C authority")
			}
		})
	}
}

func TestControllerStageFixRejectsUnprovedEntryWithoutMutation(t *testing.T) {
	for _, scenario := range []string{"weighted", "role", "environment", "busy", "recovery", "deleted source", "unknown numeric", "mixed", "legacy", "held entry", "missing installed", "unconfirmed writer", "withdrawn", "catalog outage"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix, _, n := controllerHeldFailure(t, false)
			n.scenario = scenario
			switch scenario {
			case "unknown numeric":
				n.active["ControlHTTP"] = "9"
				n.digests["9"] = n.digests["2"]
			case "mixed":
				n.active["ControlHTTP"] = "1"
			case "legacy":
				delete(st.Operation.Native, "execution-worker")
				delete(st.Operation.Native, "execution-failure")
			case "held entry":
				st.Operation.Native["held-fix"] = "true"
			case "missing installed":
				delete(st.Operation.Native, "controller/Failure/installed")
			case "unconfirmed writer":
				delete(st.Operation.Native, "build-ended/prepare-trusted/1/1")
			case "withdrawn":
				f.withdrawn.Store(true)
			case "catalog outage":
				f.catalogStatus.Store(503)
			}
			if err := f.store.Save(context.Background(), st, st); err != nil {
				t.Fatal(err)
			}
			st, _ = f.store.Read(context.Background())
			if w := postReviewedFix(t, f.c, st, fix); w.Code != 409 {
				t.Fatalf("refusal %d %s", w.Code, w.Body.String())
			}
			after, _ := f.store.Read(context.Background())
			if fingerprint(after) != fingerprint(st) || n.mutations != 0 {
				t.Fatal("refusal changed installation")
			}
		})
	}
}

func TestControllerStageFixFailedPreparationAndPlanRetrySameTarget(t *testing.T) {
	for _, stage := range []string{"prepare_failed", "plan_failed"} {
		t.Run(stage, func(t *testing.T) {
			f, st, fix, n, _ := controllerHeldFailure(t, false)
			ctx := context.Background()
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			accepted, _ := f.store.Read(ctx)
			base := accepted.Operation.Native["fix-base-hash"]
			accepted.Operation.Phase = stage
			if err := f.store.Save(ctx, accepted, accepted); err != nil {
				t.Fatal(err)
			}
			failed, _ := f.store.Read(ctx)
			f.native.executions[failed.Operation.Execution].Status = "FAILED"
			// No newer catalog entry exists; same-C retry must remain usable.
			page := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if page.Code != 200 || strings.Contains(page.Body.String(), "Choose this qualified fix") {
				t.Fatal("same C was offered as a distinct fix")
			}
			if w := postReviewedFix(t, f.c, failed, fix); w.Code != 409 {
				t.Fatal("same C must not be accepted as a distinct fix")
			}
			action := "retry-prepare"
			if stage == "plan_failed" {
				action = "retry-plan"
			}
			if err := f.c.Action(ctx, 1, failed.Revision, action); err != nil {
				t.Fatal(err)
			}
			n.readOnly = false
			if stage == "prepare_failed" {
				f.until("plan", 16)
			}
			n.planRelease = fix.Bundle.ID()
			ready := f.until("apply", 3)
			if ready.Operation.Native["fix-base-hash"] != base || ready.Operation.Target.Compatibility.BundleID != fix.Bundle.ID() {
				t.Fatal("same C retry lost B anchor or target")
			}
		})
	}
}

func TestControllerStageFixCASLossRetainsOnlyBAndSameSourceNeedsNoOldProbe(t *testing.T) {
	for _, scenario := range []string{"CAS", "unchanged source", "unchanged source bad accepted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, _, n := controllerHeldFailure(t, false)
			if strings.HasPrefix(scenario, "unchanged source") {
				st.Operation.Target.Compatibility.ControllerDigest = st.Operation.Source.ControllerDigest
				st.Operation.Native["installed-controller-digest"] = st.Operation.Source.ControllerDigest
				n.digests["2"] = st.Operation.Source.ControllerDigest
				for name := range controllerModes {
					prefix := "controller/" + name + "/"
					n.active[name] = "1"
					n.latest[name] = n.digests["1"]
					st.Operation.Native[prefix+"installed"] = "1"
					delete(st.Operation.Native, prefix+"accepted")
				}
				if scenario == "unchanged source bad accepted" {
					st.Operation.Native["controller/ControlHTTP/accepted"] = "9"
				}
				if err := f.store.Save(ctx, st, st); err != nil {
					t.Fatal(err)
				}
				st, _ = f.store.Read(ctx)
			} else {
				f.c.Store.API = fixCASFailure{f.c.Store.API}
			}
			err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix))
			after, _ := f.store.Read(ctx)
			if scenario == "unchanged source bad accepted" {
				if err == nil || fingerprint(after) != fingerprint(st) {
					t.Fatal("mismatched unchanged-source probe accepted")
				}
				return
			}
			if scenario == "unchanged source" {
				if err != nil {
					t.Fatal(err)
				}
				if err := f.a.CheckHeldSource(ctx, after.Operation); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrStale) || fingerprint(after) != fingerprint(st) {
				t.Fatalf("lost CAS changed B: %v", err)
			}
			rows, err := f.store.query(ctx, "failed-target/"+st.Operation.ID+"/")
			if err != nil || len(rows) != 1 {
				t.Fatalf("retained B rows %v", err)
			}
			// A later valid click can reuse the immutable old-target record, then launch.
			f.c.Store = f.store
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestControllerStageFixRejectsUnownedLatestAfterAcceptance(t *testing.T) {
	for _, scenario := range []string{"unknown image", "unknown after proof", "base pending", "base failed", "unregistered target", "old target registration", "future registration", "malformed registration", "owned pending", "owned prior attempt", "owned base pending"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, _, n := controllerHeldFailure(t, false)
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			accepted, _ := f.store.Read(ctx)
			o := accepted.Operation
			n.status = map[string]string{}
			n.scenario = scenario
			name := "ConfigurationCopy"
			prefix := "controller/" + name + "/"
			allowed := false
			switch scenario {
			case "unknown after proof":
			case "unknown image":
				n.latest[name] = "sha256:" + strings.Repeat("f", 64)
			case "base pending":
				n.status[name] = "InProgress"
			case "base failed":
				n.status[name] = "Failed"
			case "owned base pending":
				n.status[name] = "InProgress"
				o.Native[prefix+"code-attempt"] = fmt.Sprint(o.Attempt)
				allowed = true
			default:
				n.latest[name] = fix.Compatibility.ControllerDigest
				switch scenario {
				case "old target registration":
					o.Native[prefix+"code-attempt"] = "1"
				case "malformed registration":
					o.Native[prefix+"code-attempt"] = "0" + fmt.Sprint(o.Attempt)
				case "future registration":
					o.Native[prefix+"code-attempt"] = "99"
				case "owned pending":
					o.Native[prefix+"code-attempt"] = fmt.Sprint(o.Attempt)
					n.status[name] = "InProgress"
					allowed = true
				case "owned prior attempt":
					o.Native[prefix+"code-attempt"] = fmt.Sprint(o.Attempt)
					o.Attempt++
					n.status[name] = "InProgress"
					allowed = true
				}
			}
			if err := f.store.Save(ctx, accepted, accepted); err != nil {
				t.Fatal(err)
			}
			before, _ := f.store.Read(ctx)
			done, err := f.a.UpgradeController(ctx, before.Operation, "111122223333.dkr.ecr.us-east-1.amazonaws.com/images")
			if allowed && (err != nil || done) {
				t.Fatalf("owned update did not wait: done=%v err=%v", done, err)
			}
			if !allowed && err == nil {
				t.Fatal("unowned native state accepted")
			}
			after, _ := f.store.Read(ctx)
			if n.mutations != 0 || fingerprint(after) != fingerprint(before) || !after.Operation.Hold || !after.Operation.Backup.Hold {
				t.Fatal("native refusal/wait mutated Lambda or protection")
			}
		})
	}
}

func TestControllerStageFixRejectsRecoveryChangeOnMutationRead(t *testing.T) {
	for _, drift := range []string{"version", "weights"} {
		t.Run(drift, func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, _, n := controllerHeldFailure(t, false)
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			accepted, _ := f.store.Read(ctx)
			o := accepted.Operation
			name := "ConfigurationCopy"
			o.Native["controller/"+name+"/code-attempt"] = fmt.Sprint(o.Attempt)
			n.latest[name] = fix.Compatibility.ControllerDigest
			n.published[name] = n.latest[name]
			n.recoveryReads = map[string]int{}
			n.recoveryDrift = drift
			if err := f.store.Save(ctx, accepted, accepted); err != nil {
				t.Fatal(err)
			}
			before, _ := f.store.Read(ctx)
			done, err := f.a.UpgradeController(ctx, before.Operation, "111122223333.dkr.ecr.us-east-1.amazonaws.com/images")
			if err == nil || done || !strings.Contains(err.Error(), "controller ConfigurationCopy recovery alias") {
				t.Fatalf("unknown recovery not refused: done=%v err=%v", done, err)
			}
			after, _ := f.store.Read(ctx)
			if n.recoveryReads[name] != 2 || n.probes[name+":3"] != 1 {
				t.Fatal("test did not change recovery between proof and post-probe read")
			}
			if n.aliasWrites != 0 || fingerprint(after) != fingerprint(before) || !after.Operation.Hold || !after.Operation.Backup.Hold {
				t.Fatal("unknown recovery mutated aliases or retained protection")
			}
		})
	}
}

func TestControllerStageFixOwnedBaseFailureResumesSameTarget(t *testing.T) {
	ctx := context.Background()
	f, st, fix, stacks, n := controllerHeldFailure(t, false)
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	stacks.readOnly = false
	f.until("plan", 16)
	stacks.planRelease = fix.Bundle.ID()
	f.until("apply", 3)
	// Fail an actual owned C code call while Lambda retains the known B image.
	n.status = map[string]string{}
	n.retainBaseFailure = true
	failed := f.until("apply_failed", 80)
	name := "ConfigurationCopy"
	prefix := "controller/" + name + "/"
	if !strings.Contains(failed.Operation.Failure, "code update failed") || n.latest[name] != n.digests["2"] || failed.Operation.Native[prefix+"code-attempt"] != fmt.Sprint(failed.Operation.Attempt) {
		t.Fatalf("not an attributable B-image update failure: %s", failed.Operation.Failure)
	}
	if !failed.Operation.Hold || !failed.Operation.Backup.Hold || n.aliasWrites != 0 {
		t.Fatal("failed C update lost holds or moved aliases")
	}
	facts := preservedFixFacts(failed)
	attempt := failed.Operation.Attempt
	f.native.executions[failed.Operation.Execution].Status = "FAILED"
	if err := f.c.Action(ctx, 1, failed.Revision, "resume"); err != nil {
		t.Fatal(err)
	}
	installed := f.until("verify", 90)
	if installed.Operation.Attempt != attempt+1 || installed.Operation.Target.Compatibility.BundleID != fix.Bundle.ID() || preservedFixFacts(installed) != facts {
		t.Fatal("Resume did not preserve same C and original A protection")
	}
	for name := range controllerModes {
		if n.active[name] != "3" || n.probes[name+":3"] != 1 {
			t.Fatal("same C Resume failed to make real native progress", name)
		}
	}
}

func TestControllerSuccessiveOrdinaryRolloutsHandRecoveryToCurrentSource(t *testing.T) {
	ctx := context.Background()
	f, st, fix, _, n := controllerHeldFailure(t, false)
	repository := "111122223333.dkr.ecr.us-east-1.amazonaws.com/images"
	n.recovery = map[string]string{}
	for name := range controllerModes {
		n.active[name], n.latest[name], n.recovery[name] = "1", n.digests["1"], "1"
		delete(st.Operation.Native, "controller/"+name+"/source")
		delete(st.Operation.Native, "controller/"+name+"/function")
		delete(st.Operation.Native, "controller/"+name+"/installed")
		delete(st.Operation.Native, "controller/"+name+"/accepted")
	}
	delete(st.Operation.Native, "installed-controller-digest")
	// The first ordinary rollout really moves the changed controller.
	rollout := func(o *Operation, lost int) {
		t.Helper()
		complete, failures := false, 0
		for i := 0; i < 90; i++ {
			done, err := f.a.UpgradeController(ctx, o, repository)
			if err != nil {
				failures++
				if failures > lost {
					t.Fatal(err)
				}
			}
			if done {
				complete = true
				break
			}
		}
		if !complete || failures != lost {
			t.Fatalf("complete=%v failures=%d want=%d", complete, failures, lost)
		}
		if err := f.a.VerifyController(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	rollout(st.Operation, 0)
	for name := range controllerModes {
		if n.active[name] != "2" || n.recovery[name] != "1" {
			t.Fatal("first rollout did not move code and preserve source", name)
		}
	}
	// A new operation's verified A is the prior target, with its older recovery.
	st.Binding.ControllerDigest = n.digests["2"]
	st.Operation.Source = st.Binding
	for key := range st.Operation.Native {
		if strings.HasPrefix(key, "controller/") || key == "installed-controller-digest" {
			delete(st.Operation.Native, key)
		}
	}
	st.Operation.Native["execution-worker"] = n.controllers["PhaseWorker"] + ":2"
	st.Operation.Native["execution-failure"] = n.controllers["Failure"] + ":2"
	n.lostRecovery = true
	rollout(st.Operation, 1)
	for name := range controllerModes {
		if n.active[name] != "2" || n.recovery[name] != "2" || st.Operation.Native["controller/"+name+"/source"] != "2" {
			t.Fatal("unchanged rollout failed current-source recovery handoff", name)
		}
		// The original published version remains addressable, with its original image.
		out, err := f.a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(n.controllers[name]), Qualifier: aws.String("1")})
		if err != nil || aws.ToString(out.Code.ResolvedImageUri) != repository+"@"+n.digests["1"] {
			t.Fatal("old immutable recovery version lost", err)
		}
	}
	// Retain the real ordinary-rollout receipts in an otherwise valid failed update.
	// Existing completed native/plan evidence is untouched; only operation cursors
	// produced above replace the old synthetic controller receipts.
	original, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for k := range original.Operation.Native {
		if strings.HasPrefix(k, "controller/") || k == "installed-controller-digest" {
			delete(original.Operation.Native, k)
		}
	}
	for k, v := range st.Operation.Native {
		original.Operation.Native[k] = v
	}
	original.Binding.ControllerDigest = st.Binding.ControllerDigest
	original.Operation.Source = original.Binding
	original.Operation.Target.Compatibility.ControllerDigest = n.digests["2"]
	original.Operation.Phase = "checks_failed"
	if err = f.store.Save(ctx, original, original); err != nil {
		t.Fatal(err)
	}
	original, err = f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input, err := operationInput(original.Operation)
	if err != nil {
		t.Fatal(err)
	}
	f.native.executions[original.Operation.Execution].Input = aws.String(input)
	if err = f.a.CheckHeldSource(ctx, original.Operation); err != nil {
		t.Fatal(err)
	}
	if w := postReviewedFix(t, f.c, original, fix); w.Code != 303 {
		t.Fatalf("newer fix after two ordinary rollouts: %d %s", w.Code, w.Body.String())
	}
	after, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Operation.Hold || !after.Operation.Backup.Hold {
		t.Fatal("fix selection lost protection")
	}
}

func TestControllerDiagnosticsNameLogicalControllerAndPreserveHold(t *testing.T) {
	for _, scenario := range []string{"weighted", "non-numeric", "missing", "bad probe", "mode"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, _, n := controllerHeldFailure(t, true)
			if scenario == "bad probe" {
				if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
					t.Fatal(err)
				}
				st, _ = f.store.Read(ctx)
			} else if scenario == "non-numeric" {
				n.active["ConfigurationCopy"] = "$LATEST"
			} else if scenario == "missing" {
				n.active["ConfigurationCopy"] = ""
			}
			n.scenario = scenario
			before := fingerprint(st)
			done, err := f.a.UpgradeController(ctx, st.Operation, "111122223333.dkr.ecr.us-east-1.amazonaws.com/images")
			if err == nil || done {
				t.Fatal("invalid controller accepted")
			}
			message := err.Error()
			want := "active alias is weighted or not a published numeric version"
			if scenario == "missing" {
				want = "active alias version is missing"
			}
			if scenario == "mode" {
				want = "does not match the verified handler mode"
			}
			if scenario == "bad probe" {
				want = "version 2 failed its held-operation probe"
			}
			if !strings.Contains(message, "controller ConfigurationCopy") || !strings.Contains(message, want) || strings.Contains(message, "arn:") || strings.Contains(message, "new controller") {
				t.Fatalf("unhelpful diagnostic: %s", message)
			}
			after, _ := f.store.Read(ctx)
			if fingerprint(after) != before || !after.Operation.Hold || !after.Operation.Backup.Hold || n.aliasWrites != 0 {
				t.Fatal("diagnostic failure changed protection or aliases")
			}
		})
	}
}

func TestControllerRecoveryHandoffFencesOldOperation(t *testing.T) {
	ctx := context.Background()
	f, st, _, _, n := controllerHeldFailure(t, false)
	repository := "111122223333.dkr.ecr.us-east-1.amazonaws.com/images"
	var old Operation
	if err := json.Unmarshal(mustJSON(st.Operation), &old); err != nil {
		t.Fatal(err)
	}
	// A really installed v2 from v1. B has the same controller image, but v2 is
	// now its verified source. A delayed A still carries its durable v1 receipt.
	current := st
	var next Operation
	if err := json.Unmarshal(mustJSON(st.Operation), &next); err != nil {
		t.Fatal(err)
	}
	next.Execution += "-next"
	next.Attempt++
	next.Source.ControllerDigest = n.digests["2"]
	current.Binding = next.Source
	for name := range controllerModes {
		next.Native["controller/"+name+"/source"] = "2"
	}
	current.Operation = &next
	if err := f.store.Save(ctx, st, current); err != nil {
		t.Fatal(err)
	}
	current, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n.recovery = map[string]string{}
	for name := range controllerModes {
		n.recovery[name] = "1"
	}
	previousRevision := current.Revision
	n.beforeRecoveryWrite = func() {
		saved, err := f.store.Read(ctx)
		if err != nil || saved.Revision <= previousRevision || saved.Operation.Execution != next.Execution || saved.Operation.Native["controller/ConfigurationCopy/source"] != "2" {
			t.Error("native recovery write preceded current-operation effect registration", err)
		}
		previousRevision = saved.Revision
	}
	n.lostRecovery = true
	failures, done := 0, false
	for i := 0; i < 12; i++ {
		complete, err := f.a.UpgradeController(ctx, current.Operation, repository)
		if err != nil {
			failures++
			if failures > 1 {
				t.Fatal(err)
			}
		}
		if complete {
			done = true
			break
		}
	}
	if !done || failures != 1 {
		t.Fatalf("current handoff/lost response complete=%v failures=%d", done, failures)
	}
	for name := range controllerModes {
		if n.recovery[name] != "2" {
			t.Fatal("current source was not handed off", name)
		}
	}
	if err := f.a.VerifyController(ctx, current.Operation); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writes, mutations := n.aliasWrites, n.mutations
	complete, err := f.a.UpgradeController(ctx, &old, repository)
	if !errors.Is(err, ErrStale) || complete {
		t.Fatalf("old operation not fenced: done=%v err=%v", complete, err)
	}
	after, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n.aliasWrites != writes || n.mutations != mutations || fingerprint(after) != fingerprint(before) || !after.Operation.Hold || !after.Operation.Backup.Hold {
		t.Fatal("old worker changed native recovery or current held state")
	}
	if err := f.a.VerifyController(ctx, &old); err == nil || !strings.Contains(err.Error(), "verified source") {
		t.Fatal("old operation verified the newer recovery handoff", err)
	}
}

func TestControllerOrdinaryRecoveryRefusesMissingOrWeightedRouting(t *testing.T) {
	for _, scenario := range []string{"matching weights", "different weights", "missing", "native missing", "non-numeric"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, _, _, n := controllerHeldFailure(t, false)
			n.recovery = map[string]string{}
			for name := range controllerModes {
				n.recovery[name] = "1"
				delete(st.Operation.Native, "controller/"+name+"/installed")
			}
			switch scenario {
			case "matching weights":
				n.scenario = "weighted recovery"
			case "different weights":
				n.scenario = "weighted recovery"
				n.recovery["ConfigurationCopy"] = "2"
			case "missing":
				n.scenario = "missing recovery"
			case "native missing":
				n.scenario = "missing recovery native"
			case "non-numeric":
				n.recovery["ConfigurationCopy"] = "$LATEST"
			}
			if err := f.store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			before, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			done, err := f.a.UpgradeController(ctx, before.Operation, "111122223333.dkr.ecr.us-east-1.amazonaws.com/images")
			want := "weighted or not a published numeric version"
			if strings.Contains(scenario, "missing") {
				want = "recovery alias is missing"
			}
			if scenario == "native missing" {
				want = "recovery alias or function is unavailable"
			}
			if err == nil || done || !strings.Contains(err.Error(), "controller ConfigurationCopy") || !strings.Contains(err.Error(), want) {
				t.Fatalf("unsafe recovery reported success: done=%v err=%v", done, err)
			}
			after, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n.aliasWrites != 0 || fingerprint(after) != fingerprint(before) || !after.Operation.Hold || !after.Operation.Backup.Hold {
				t.Fatal("invalid recovery routing was normalized or protection changed")
			}
		})
	}
}

func TestControllerVerificationRechecksRecoveryWithoutRepair(t *testing.T) {
	for _, scenario := range []string{"version", "weights", "missing", "native missing", "non-numeric"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, _, _, n := controllerHeldFailure(t, false)
			if err := f.a.VerifyController(ctx, st.Operation); err != nil {
				t.Fatal("valid handoff refused", err)
			}
			switch scenario {
			case "version":
				n.recovery = map[string]string{}
				for name := range controllerModes {
					n.recovery[name] = "2"
				}
			case "weights":
				n.scenario = "weighted recovery"
			case "missing":
				n.scenario = "missing recovery"
			case "native missing":
				n.scenario = "missing recovery native"
			case "non-numeric":
				n.recovery = map[string]string{}
				for name := range controllerModes {
					n.recovery[name] = "$LATEST"
				}
			}
			before := fingerprint(st)
			err := f.a.VerifyController(ctx, st.Operation)
			if err == nil || !strings.Contains(err.Error(), "controller ") || !strings.Contains(err.Error(), "recovery alias") {
				t.Fatal("verification accepted unproved recovery or lost controller diagnostic", err)
			}
			after, readErr := f.store.Read(ctx)
			if readErr != nil || fingerprint(after) != before || n.aliasWrites != 0 || !after.Operation.Hold || !after.Operation.Backup.Hold {
				t.Fatal("verification repaired recovery or changed protection", readErr)
			}
		})
	}
}

func TestWorkerTickControllerRejectsStaleFirstRecoveryEffect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, st, _, stacks, n := controllerHeldFailure(t, false)
	// Both ticks own the same execution and immutable verified source v2.
	// Recovery still has v1 from the prior operation; no source change is invented.
	st.Operation.Phase = "apply"
	st.Operation.Source.ControllerDigest = n.digests["2"]
	st.Binding = st.Operation.Source
	st.Operation.Native["image-index"] = strconv.Itoa(len(install.Targets))
	for key := range st.Operation.Native {
		if strings.HasPrefix(key, "controller/") || key == "installed-controller-digest" {
			delete(st.Operation.Native, key)
		}
	}
	name := "ConfigurationCopy"
	prefix := "controller/" + name + "/"
	st.Operation.Native[prefix+"source"] = "2"
	st.Operation.Native[prefix+"function"] = n.controllers[name]
	// Execute the real Apply/controller boundary after both actual plans finished.
	var plan install.GuardedPlan
	raw, err := f.a.Cache.Read(ctx, st.Operation.Native["plan-inspected"], 2<<20)
	if err != nil || json.Unmarshal(raw, &plan) != nil {
		t.Fatal("saved plan missing", err)
	}
	stacks.readOnly = false
	stacks.executed = map[string]bool{plan.AssetsChangeID: true, plan.AppChangeID: true}
	stacks.releases[plan.Assets.ID], stacks.releases[plan.App.ID] = plan.Release, plan.Release
	n.recovery = map[string]string{}
	for name := range controllerModes {
		n.recovery[name] = "1"
	}
	if err = f.store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	st, err = f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	facts := preservedFixFacts(st)
	in := Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}
	worker := Worker{Controller: f.c, Tasks: f.a}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var reads atomic.Int32
	n.afterRecoveryRead = func() {
		if reads.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	go func() { _, err := worker.Tick(ctx, in); finished <- err }()
	released, joined := false, false
	defer func() {
		if !released {
			close(release)
		}
		if !joined {
			select {
			case <-finished:
			case <-ctx.Done():
				t.Error("stale tick did not terminate before test deadline")
			}
		}
	}()
	select {
	case <-entered:
	case err := <-finished:
		joined = true
		saved, _ := f.store.Read(ctx)
		t.Fatalf("old tick never reached its first native recovery effect: err=%v phase=%s failure=%s", err, saved.Operation.Phase, saved.Operation.Failure)
	case <-ctx.Done():
		t.Fatal("old tick did not reach recovery read", ctx.Err())
	}
	// The old read holds v1. Two real ticks hand recovery to v2 and save later
	// controller progress under the SAME ID/execution/phase/cancellation state.
	for i := 0; i < 2; i++ {
		result, err := worker.Tick(ctx, in)
		if err != nil || result.Done || result.Failed {
			t.Fatalf("current tick failed: %+v %v", result, err)
		}
	}
	current, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if current.Operation.Phase != "apply" || current.Operation.Native["controller/ControlHTTP/installed"] != "2" || n.recovery[name] != "2" || current.Operation.Source.ControllerDigest != st.Operation.Source.ControllerDigest {
		t.Fatal("overlap did not establish real same-attempt handoff/progress")
	}
	writes, mutations := n.aliasWrites, n.mutations
	close(release)
	released = true
	select {
	case err = <-finished:
		joined = true
	case <-ctx.Done():
		t.Fatal("old tick did not finish", ctx.Err())
	}
	staleErr := err
	after, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(staleErr, ErrStale) {
		t.Fatalf("same-execution stale first effect not fenced: err=%v state_rewound=%v extra_alias_writes=%d", staleErr, fingerprint(after) != fingerprint(current), n.aliasWrites-writes)
	}
	if fingerprint(after) != fingerprint(current) || preservedFixFacts(after) != facts || n.aliasWrites != writes || n.mutations != mutations {
		t.Fatal("stale tick rewound current Native progress, holds or made a native mutation")
	}
}

func TestControllerPrewritePlanFailuresKeepAppliedPredecessor(t *testing.T) {
	ctx := context.Background()
	f, st, fix, stacks, controllers := controllerHeldFailure(t, false)
	if w := postReviewedFix(t, f.c, st, fix); w.Code != 303 {
		t.Fatalf("C acceptance %d %s", w.Code, w.Body.String())
	}
	accepted, _ := f.store.Read(ctx)
	facts := preservedFixFacts(accepted)
	pointer, key, hash := accepted.Operation.Native["fix-controller-base"], accepted.Operation.Native["fix-base-key"], accepted.Operation.Native["fix-base-hash"]
	pins := map[string]string{}
	for k, v := range accepted.Operation.Native {
		if strings.HasPrefix(k, "controller/") || strings.HasPrefix(k, "execution-") {
			pins[k] = v
		}
	}
	stacks.readOnly = false
	for i := 0; i < 2; i++ {
		planning := f.until("plan", 16)
		stacks.planRelease = planning.Operation.Target.Compatibility.BundleID
		if i == 0 {
			// Inspect C's actual pair through the native adapter, retaining the
			// planning cursor to exercise a subsequent real revalidation failure.
			for j := 0; j < 2; j++ {
				if _, err := f.a.Plan(ctx, planning.Operation); err != nil {
					t.Fatal(err)
				}
			}
			if planning.Operation.PlanHash == "" || planning.Operation.PlanHash == hash {
				t.Fatal("C lacks its inspected unapplied plan")
			}
			if err := f.store.Save(ctx, planning, planning); err != nil {
				t.Fatal(err)
			}
			f.catalogStatus.Store(503)
		} else {
			stacks.history = "unexpected-history"
		}
		creates, inspections := stacks.creates, stacks.inspections
		failed := f.until("plan_failed", 2)
		if i == 1 && (!strings.Contains(failed.Operation.Failure, "original protected identity") || stacks.creates != creates || stacks.inspections != inspections) {
			t.Fatalf("D did not fail protected-history proof before change-set creation/inspection: failure=%q creates=%d want=%d inspections=%d want=%d", failed.Operation.Failure, stacks.creates, creates, stacks.inspections, inspections)
		}
		// C failed after inspection; D fails before inspection. Absence in the
		// latter case must stay absent rather than inherit C’s unapplied plan.
		want := i == 0
		if (failed.Operation.PlanHash != "") != want || (failed.Operation.Native["plan-inspected"] != "") != want {
			t.Fatalf("unexpected failed plan evidence at iteration %d: hash=%q inspected=%q", i, failed.Operation.PlanHash, failed.Operation.Native["plan-inspected"])
		}
		f.catalogStatus.Store(0)
		stacks.history = "original-history"
		f.native.executions[failed.Operation.Execution].Status = "FAILED"
		next := laterFixCatalog(t, f, failed)
		f.c = f.a.Controller(f.c.Machine)
		f.c.SFN = f.native
		f.w.Controller = f.c
		page := httptest.NewRecorder()
		HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
		if page.Code != 200 || !strings.Contains(page.Body.String(), "Choose this qualified fix") {
			t.Fatal("next fix unavailable on owner page")
		}
		if w := postReviewedFix(t, f.c, failed, next); w.Code != 303 {
			t.Fatalf("next fix acceptance %d %s", w.Code, w.Body.String())
		}
		later, _ := f.store.Read(ctx)
		if later.Operation.Native["fix-controller-base"] != pointer || later.Operation.Native["fix-base-key"] != key || later.Operation.Native["fix-base-hash"] != hash || preservedFixFacts(later) != facts || later.Operation.PlanHash != "" {
			t.Fatal("pre-write failure advanced applied authority or lost originals")
		}
		for k, v := range pins {
			if later.Operation.Native[k] != v {
				t.Fatal("lost original source/execution pin", k)
			}
		}
		input, err := operationInput(later.Operation)
		if err != nil || !strings.Contains(input, pins["execution-worker"]) || !strings.Contains(input, pins["execution-failure"]) {
			t.Fatal("new execution lost either A route", err)
		}
		var saved failedTarget
		row := fmt.Sprintf("failed-target/%s/%d/%d", failed.Operation.ID, failed.Operation.Attempt, failed.Revision)
		if err := f.store.get(ctx, row, &saved); err != nil || saved.Target.Compatibility.BundleID != failed.Operation.Target.Compatibility.BundleID || saved.Execution != failed.Operation.Execution || saved.Phase != "plan_failed" || saved.Failure != failed.Operation.Failure || saved.PlanHash != failed.Operation.PlanHash || saved.Progress["plan-inspected"] != failed.Operation.Native["plan-inspected"] {
			t.Fatal("failed row lost actual target/plan facts", err)
		}
		before := fingerprint(later)
		if _, err := f.w.Tick(ctx, Tick{Operation: failed.Operation.ID, Execution: failed.Operation.Execution}); err == nil || err.Error() != "lifecycle task does not own this operation attempt" {
			t.Fatalf("old execution was not rejected by the ownership fence: %v", err)
		}
		after, _ := f.store.Read(ctx)
		if fingerprint(after) != before || controllers.mutations != 0 || stacks.executions != 0 {
			t.Fatal("old execution or selection mutated release or opened holds")
		}
	}
}

func TestControllerPrewriteFixRefusesChangedBoundary(t *testing.T) {
	for _, scenario := range []string{"apply_failed", "missing originals", "missing all controllers", "target progress", "pending build", "pending latest", "failed latest", "controller drift"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f, st, fix, stacks, controllers := controllerHeldFailure(t, false)
			if w := postReviewedFix(t, f.c, st, fix); w.Code != 303 {
				t.Fatalf("C acceptance %d", w.Code)
			}
			f.cloud.failed, f.cloud.diagnostic = true, true
			failed := f.until("prepare_failed", 8)
			f.native.executions[failed.Operation.Execution].Status = "FAILED"
			next := laterFixCatalog(t, f, failed)
			f.c = f.a.Controller(f.c.Machine)
			f.c.SFN = f.native
			switch scenario {
			case "apply_failed":
				failed.Operation.Phase = "apply_failed"
			case "missing originals":
				delete(failed.Operation.Native, "controller/Failure/source")
			case "missing all controllers":
				for k := range failed.Operation.Native {
					if strings.HasPrefix(k, "controller/") {
						delete(failed.Operation.Native, k)
					}
				}
			case "target progress":
				failed.Operation.Native["controller/ControlHTTP/code-attempt"] = "uncertain"
			case "pending build":
				for k := range failed.Operation.Native {
					if strings.HasPrefix(k, "build-ended/") {
						delete(failed.Operation.Native, k)
					}
				}
			case "pending latest":
				controllers.scenario = "busy"
			case "failed latest":
				controllers.status = map[string]string{"ControlHTTP": "Failed"}
			case "controller drift":
				controllers.latest["ControlHTTP"] = "sha256:" + strings.Repeat("f", 64)
			}
			if err := f.store.Save(ctx, failed, failed); err != nil {
				t.Fatal(err)
			}
			failed, _ = f.store.Read(ctx)
			if w := postReviewedFix(t, f.c, failed, next); w.Code != 409 {
				t.Fatalf("refusal %d %s", w.Code, w.Body.String())
			}
			after, _ := f.store.Read(ctx)
			if fingerprint(after) != fingerprint(failed) || controllers.mutations != 0 || stacks.executions != 0 || after.AdmissionOpen || after.WritersOpen || !after.Operation.Hold || !after.Operation.Backup.Hold {
				t.Fatal("refusal mutated state or released holds")
			}
		})
	}
}
