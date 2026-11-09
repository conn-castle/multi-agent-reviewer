package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
)

const routeMachine = "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"
const routeWorker = "arn:aws:lambda:us-east-1:111122223333:function:source-worker:7"
const routeFailure = "arn:aws:lambda:us-east-1:111122223333:function:source-failure:7"

func routeInput(id string, pinned bool) string {
	if !pinned {
		return fmt.Sprintf(`{"operation":%q}`, id)
	}
	return fmt.Sprintf(`{"failure":%q,"operation":%q,"worker":%q}`, routeFailure, id, routeWorker)
}

// Observe the public launch boundary after the real durable acceptance CAS.
type acceptedRouteExecutions struct {
	*nativeExecutions
	store  Store
	t      *testing.T
	pinned bool
}

func (n acceptedRouteExecutions) StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	st, err := n.store.Read(ctx)
	if err != nil {
		n.t.Fatal(err)
	}
	if st.Operation == nil || aws.ToString(in.Input) != routeInput(st.Operation.ID, n.pinned) || (n.pinned && (st.Operation.Native["execution-worker"] != routeWorker || st.Operation.Native["execution-failure"] != routeFailure)) {
		n.t.Fatal("launch preceded saved source routing or changed exact input")
	}
	return n.nativeExecutions.StartExecution(ctx, in, opts...)
}

func TestExecutionRoutingCapabilityAndSourceAcceptance(t *testing.T) {
	for _, scenario := range []string{"absent old permissions", "v1", "unknown", "weighted", "latest", "nonnumeric", "digest", "mode", "version", "foreign", "partition", "region", "qualified identity", "duplicate", "missing", "CAS", "empty resolver", "partial resolver"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, _ := localStore(t)
			st, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			st.Binding.ControllerDigest = "sha256:" + strings.Repeat("a", 64)
			if err := store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			st, _ = store.Read(ctx)
			var reads atomic.Int32
			var aliasVersion atomic.Int32
			aliasVersion.Store(7)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if scenario == "absent old permissions" {
					w.WriteHeader(403)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter" {
					worker, failure := strings.TrimSuffix(routeWorker, ":7"), strings.TrimSuffix(routeFailure, ":7")
					switch scenario {
					case "foreign":
						worker = strings.Replace(worker, "111122223333", "999999999999", 1)
					case "partition":
						worker = strings.Replace(worker, "arn:aws:", "arn:aws-cn:", 1)
					case "region":
						worker = strings.Replace(worker, "us-east-1", "us-west-2", 1)
					case "qualified identity":
						worker += ":active"
					case "duplicate":
						failure = worker
					case "missing":
						failure = ""
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(mustJSON(controllerOutputs{Controllers: map[string]string{"PhaseWorker": worker, "Failure": failure}}))}})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/aliases/active") {
					version := fmt.Sprint(aliasVersion.Load())
					if scenario == "latest" {
						version = "$LATEST"
					}
					if scenario == "nonnumeric" {
						version = "active"
					}
					response := map[string]any{"FunctionVersion": version}
					if scenario == "weighted" {
						response["RoutingConfig"] = map[string]any{"AdditionalVersionWeights": map[string]float64{"8": 0.1}}
					}
					_ = json.NewEncoder(w).Encode(response)
					return
				}
				mode := "lifecycle-worker"
				if strings.Contains(r.URL.Path, "source-failure") {
					mode = "lifecycle-failure"
				}
				digest, version := st.Binding.ControllerDigest, "7"
				if scenario == "mode" {
					mode = "lifecycle-replay"
				}
				if scenario == "digest" {
					digest = "sha256:" + strings.Repeat("b", 64)
				}
				if scenario == "version" {
					version = "8"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Code": map[string]string{"ResolvedImageUri": "repository@" + digest}, "Configuration": map[string]any{"Version": version, "Environment": map[string]any{"Variables": map[string]string{"MAR_HANDLER_MODE": mode}}}})
			}))
			defer server.Close()
			marker := "v1"
			if scenario == "absent old permissions" {
				marker = ""
			}
			if scenario == "unknown" {
				marker = "v2"
			}
			a := NewAWS(syntheticConfig(server.URL), func(key string) string {
				if key == "MAR_LIFECYCLE_EXECUTION_ROUTING" {
					return marker
				}
				return ""
			})
			a.Store = store
			c := a.Controller(routeMachine)
			c.CheckSource = func(context.Context, Binding) error { return nil }
			native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}, lost: scenario == "v1"}
			c.SFN = acceptedRouteExecutions{native, store, t, marker == "v1"}
			if scenario == "empty resolver" {
				c.ResolveExecution = func(context.Context, Binding) (string, string, error) { return "", "", nil }
			}
			if scenario == "partial resolver" {
				c.ResolveExecution = func(context.Context, Binding) (string, string, error) { return routeWorker, "", nil }
			}
			if scenario == "CAS" {
				c.Store.API = fixCASFailure{c.Store.API}
			}
			target, id := fixtureCandidate(), strings.Repeat("e", 64)
			err = c.Start(ctx, 1, Readiness(st, target), target, id)
			accepted := scenario == "v1" || scenario == "absent old permissions"
			saved, _ := store.Read(ctx)
			if !accepted {
				if scenario == "unknown" && reads.Load() != 0 {
					t.Fatal("invalid marker performed source reads")
				}
				if err == nil || saved.Operation != nil || native.starts != 0 {
					t.Fatalf("invalid acceptance had effects: %v %+v", err, saved.Operation)
				}
				return
			}
			if scenario == "v1" && err == nil {
				t.Fatal("lost start reported success")
			}
			if scenario == "absent old permissions" && (err != nil || reads.Load() != 0) {
				t.Fatalf("legacy gained read requirements: %v reads=%d", err, reads.Load())
			}
			if saved.Revision != st.Revision+1 {
				t.Fatal("routing was not saved in acceptance CAS")
			}
			before := reads.Load()
			aliasVersion.Store(8)
			// Changed aliases and an unavailable resolver cannot retarget a saved start.
			c.ResolveExecution = func(context.Context, Binding) (string, string, error) {
				t.Fatal("rediscovered source")
				return "", "", errors.New("unreachable")
			}
			if err := c.EnsureExecution(ctx, id); err != nil {
				t.Fatal(err)
			}
			if reads.Load() != before || native.starts != 1 || controllerStarted(*saved.Operation) {
				t.Fatal("reload changed route or implied controller activity")
			}
			tampered := `{"operation":"tampered"}`
			if scenario == "v1" {
				tampered = strings.Replace(routeInput(id, true), routeWorker, strings.TrimSuffix(routeWorker, ":7")+":8", 1)
			}
			native.executions[saved.Operation.Execution].Input = aws.String(tampered)
			beforeState, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			beforeStarts := native.starts
			if err := c.EnsureExecution(ctx, id); err == nil {
				t.Fatal("tampered whole input accepted")
			}
			afterState, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if fingerprint(afterState) != fingerprint(beforeState) || native.starts != beforeStarts {
				t.Fatal("rejected input changed operation or launched execution")
			}
		})
	}
}

func TestExecutionRoutingRejectsInvalidSavedPairsBeforeNativeLaunch(t *testing.T) {
	for _, pair := range [][2]string{{routeWorker, ""}, {"", routeFailure}, {routeWorker, routeWorker}, {strings.TrimSuffix(routeWorker, ":7") + ":active", routeFailure}, {strings.Replace(routeWorker, "111122223333", "999999999999", 1), routeFailure}, {strings.Replace(routeWorker, "arn:aws:", "arn:aws-cn:", 1), routeFailure}} {
		t.Run(pair[0]+pair[1], func(t *testing.T) {
			store, c, st, native := startPreparation(t)
			st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = pair[0], pair[1]
			if err := store.Save(context.Background(), st, st); err != nil {
				t.Fatal(err)
			}
			if err := c.EnsureExecution(context.Background(), st.Operation.ID); err == nil {
				t.Fatal("invalid saved pair accepted")
			}
			if native.starts != 1 {
				t.Fatal("invalid pair launched")
			}
		})
	}
}

func TestExecutionRoutingSurvivesRetryCancelAndForwardFixReceipts(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		for _, action := range []string{"retry-prepare", "retry-backup", "retry-plan", "resume", "retry-checks", "cancel", "accept-fix", "tampered receipt"} {
			t.Run(fmt.Sprint(pinned)+action, func(t *testing.T) {
				ctx := context.Background()
				f, st, fix := heldFailure(t)
				switch action {
				case "retry-prepare":
					st.Operation.Phase = "prepare_failed"
				case "retry-backup":
					st.Operation.Phase = "backup_failed"
				case "resume":
					st.Operation.Phase, st.Operation.ApplyStarted = "apply_failed", true
				case "retry-checks":
					st.Operation.Phase, st.Operation.ApplyStarted = "checks_failed", true
				}
				if pinned {
					st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = routeWorker, routeFailure
				}
				input := routeInput(st.Operation.ID, pinned)
				if err := f.store.Save(ctx, st, st); err != nil {
					t.Fatal(err)
				}
				st, _ = f.store.Read(ctx)
				before := preservedFixFacts(st)
				receiptInput := input
				if action == "tampered receipt" {
					receiptInput = strings.Replace(input, st.Operation.ID, "foreign", 1)
					if pinned {
						receiptInput = strings.Replace(input, routeFailure, strings.TrimSuffix(routeFailure, ":7")+":8", 1)
					}
				}
				if err := f.a.retainNative(ctx, NativeReceipt{ARN: st.Operation.Execution, Status: "FAILED", Input: receiptInput, CoverageVersion: 1}); err != nil {
					t.Fatal(err)
				}
				delete(f.native.executions, st.Operation.Execution)
				f.c.ResolveExecution = func(context.Context, Binding) (string, string, error) {
					t.Fatal("successor rediscovered aliases")
					return "", "", nil
				}
				beforeStarts := f.native.starts
				var err error
				if action == "accept-fix" || action == "tampered receipt" {
					err = f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix))
				} else {
					err = f.c.Action(ctx, 1, st.Revision, action)
				}
				after, _ := f.store.Read(ctx)
				if action == "tampered receipt" {
					if err == nil || fingerprint(after) != fingerprint(st) || f.native.starts != beforeStarts {
						t.Fatal("tampered receipt changed operation or launched execution")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				launched := f.native.executions[after.Operation.Execution]
				if after.Operation.Attempt != st.Operation.Attempt+1 || launched == nil || aws.ToString(launched.Input) != input || preservedFixFacts(after) != before || controllerStarted(*after.Operation) {
					t.Fatal("successor changed original routing, backup or gates")
				}
				// A delayed predecessor cannot own failure handling for its successor.
				if err := f.a.Failure(ctx, Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); !errors.Is(err, ErrStale) {
					t.Fatalf("old failure owned successor: %v", err)
				}
			})
		}
	}
}

func TestExecutionRoutingActionRejectsChangedPredecessorBeforeMutation(t *testing.T) {
	for action, phase := range map[string]string{"cancel": "prepare_failed", "retry-prepare": "prepare_failed", "retry-backup": "backup_failed", "retry-plan": "plan_failed", "resume": "apply_failed", "retry-checks": "checks_failed"} {
		for _, retained := range []bool{false, true} {
			for _, changed := range []string{"worker", "failure", "ARN"} {
				if retained && changed == "ARN" {
					continue // Retained receipts are read by their exact execution key.
				}
				t.Run(fmt.Sprintf("%s/retained=%t/%s", action, retained, changed), func(t *testing.T) {
					ctx := context.Background()
					store, c, st, native := startPreparation(t)
					st.Operation.Phase = phase
					st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = routeWorker, routeFailure
					if err := store.Save(ctx, st, st); err != nil {
						t.Fatal(err)
					}
					before, err := store.Read(ctx)
					if err != nil {
						t.Fatal(err)
					}
					d := native.executions[before.Operation.Execution]
					d.Status, d.Input = "FAILED", aws.String(routeInput(before.Operation.ID, true))
					switch changed {
					case "worker":
						d.Input = aws.String(strings.Replace(aws.ToString(d.Input), routeWorker, strings.TrimSuffix(routeWorker, ":7")+":8", 1))
					case "failure":
						d.Input = aws.String(strings.Replace(aws.ToString(d.Input), routeFailure, strings.TrimSuffix(routeFailure, ":7")+":8", 1))
					case "ARN":
						d.ExecutionArn = aws.String(before.Operation.Execution + "-foreign")
					}
					if retained {
						if err := (&AWS{Store: store}).retainNative(ctx, NativeReceipt{ARN: before.Operation.Execution, Status: "FAILED", Input: aws.ToString(d.Input), CoverageVersion: 1}); err != nil {
							t.Fatal(err)
						}
						delete(native.executions, before.Operation.Execution)
					}
					starts := native.starts
					if err := c.Action(ctx, 1, before.Revision, action); err == nil || !strings.Contains(err.Error(), "execution identity differs") {
						t.Fatalf("changed predecessor accepted: %v", err)
					}
					after, err := store.Read(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if fingerprint(after) != fingerprint(before) || native.starts != starts {
						t.Fatal("rejected predecessor changed durable state or launched a successor")
					}
				})
			}
		}
	}
}

func TestExecutionRoutingActionRejectsMalformedSavedPairBeforeMutation(t *testing.T) {
	for action, phase := range map[string]string{"cancel": "prepare_failed", "cancel-intent": "prepare", "retry-prepare": "prepare_failed", "retry-backup": "backup_failed", "retry-plan": "plan_failed", "resume": "apply_failed", "retry-checks": "checks_failed"} {
		for _, malformed := range []string{"partial", "empty", "alias"} {
			t.Run(action+"/"+malformed, func(t *testing.T) {
				ctx := context.Background()
				store, c, st, native := startPreparation(t)
				st.Operation.Phase = phase
				st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = routeWorker, routeFailure
				switch malformed {
				case "partial":
					delete(st.Operation.Native, "execution-failure")
				case "empty":
					st.Operation.Native["execution-worker"] = ""
				case "alias":
					st.Operation.Native["execution-failure"] = strings.TrimSuffix(routeFailure, ":7") + ":active"
				}
				if err := store.Save(ctx, st, st); err != nil {
					t.Fatal(err)
				}
				before, err := store.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				native.executions[before.Operation.Execution].Status = "FAILED"
				starts := native.starts
				requested := action
				if action == "cancel-intent" {
					requested, c.SFN = "cancel", nil
				}
				if err := c.Action(ctx, 1, before.Revision, requested); err == nil || !strings.Contains(err.Error(), "execution routing") {
					t.Fatalf("malformed saved routing accepted: %v", err)
				}
				after, err := store.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if fingerprint(after) != fingerprint(before) || native.starts != starts {
					t.Fatal("malformed routing changed durable state or launched a successor")
				}
			})
		}
	}
}

func TestExecutionRoutingCancelBeforeLaunchRemainsIntentOnly(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprint(pinned), func(t *testing.T) {
			ctx := context.Background()
			store, c, st, native := startPreparation(t)
			if pinned {
				st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = routeWorker, routeFailure
			}
			if err := store.Save(ctx, st, st); err != nil {
				t.Fatal(err)
			}
			before, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			delete(native.executions, before.Operation.Execution)
			c.SFN = nil // Intent-only cancellation must not describe or launch.
			if err := c.Action(ctx, 1, before.Revision, "cancel"); err != nil {
				t.Fatal(err)
			}
			after, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !after.Operation.Cancel || after.Operation.Attempt != before.Operation.Attempt || after.Operation.Execution != before.Operation.Execution || native.starts != 1 {
				t.Fatal("cancellation changed attempt or launched native work")
			}
		})
	}
}

func TestPinnedReplayReconcilesWithoutLambdaSourceReads(t *testing.T) {
	ctx := context.Background()
	store, _, st, _ := startPreparation(t)
	st.AdmissionOpen, st.WritersOpen = false, false
	st.Operation.Hold = true
	st.Operation.Native["execution-worker"], st.Operation.Native["execution-failure"] = routeWorker, routeFailure
	if err := store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	var launched atomic.Bool
	var denied atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		switch {
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".DescribeExecution"):
			if !launched.Load() {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": st.Operation.Execution, "status": "FAILED", "input": routeInput(st.Operation.ID, true), "startDate": 1})
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".StartExecution"):
			var in struct{ Input string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Input != routeInput(st.Operation.ID, true) {
				t.Error("replay retargeted input")
			}
			launched.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": st.Operation.Execution, "startDate": 1})
		default:
			denied.Add(1)
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	a := NewAWS(syntheticConfig(server.URL), func(string) string { return "" })
	a.Store = store
	if err := a.Replay(ctx, routeMachine); err != nil {
		t.Fatal(err)
	}
	if err := a.Replay(ctx, routeMachine); err != nil {
		t.Fatal(err)
	}
	after, _ := store.Read(ctx)
	if !launched.Load() || denied.Load() != 0 || after.Operation.Phase != "prepare_failed" || after.Operation.Native["execution-worker"] != routeWorker || after.AdmissionOpen || after.WritersOpen || !after.Operation.Hold {
		t.Fatal("replay required source permissions or reopened gates")
	}
}
