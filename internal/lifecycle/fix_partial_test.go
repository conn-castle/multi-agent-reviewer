package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// The SDK endpoint models actual partial release state and rejects every HTTP
// mutation. Plans are created and inspected only by the worker-facing client.
type partialFixCloud struct {
	missingStack                                       string
	changedStack                                       string
	releases                                           map[string]string
	status, revision, repository, history, planRelease string
	creates, inspections, executions, forbidden        int
	readOnly                                           bool
	executed                                           map[string]bool
}

func (n *partialFixCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.Header().Set("Content-Type", "text/xml")
	id, action := r.Form.Get("StackName"), r.Form.Get("Action")
	if n.readOnly && action != "DescribeStacks" && action != "ListStackResources" && action != "GetTemplate" {
		n.forbidden++
		w.WriteHeader(403)
		return
	}
	switch action {
	case "DescribeStacks":
		if id == n.missingStack {
			fmt.Fprint(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks/></DescribeStacksResult></DescribeStacksResponse>`)
			return
		}
		// Only the partially updated assets stack acquired a new revision.
		revision := n.revision
		if id != n.changedStack {
			revision = ""
		}
		fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>%s</StackId><StackName>%s</StackName><CreationTime>2026-10-01T00:00:00Z</CreationTime>%s<StackStatus>%s</StackStatus><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>history-bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member></Parameters><Outputs><member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member><member><OutputKey>Bucket</OutputKey><OutputValue>history-bucket</OutputValue></member><member><OutputKey>RepositoryName</OutputKey><OutputValue>images</OutputValue></member><member><OutputKey>RepositoryUri</OutputKey><OutputValue>%s</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, id, id, revision, n.status, n.releases[id], n.releases[id], n.repository)
	case "ListStackResources":
		fmt.Fprintf(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><LogicalResourceId>History</LogicalResourceId><ResourceType>AWS::DynamoDB::Table</ResourceType><PhysicalResourceId>%s</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`, n.history)
	case "GetTemplate":
		fmt.Fprint(w, `<GetTemplateResponse><GetTemplateResult><TemplateBody>{"Resources":{}}</TemplateBody></GetTemplateResult></GetTemplateResponse>`)
	case "CreateChangeSet":
		n.creates++
		fmt.Fprint(w, `<CreateChangeSetResponse><CreateChangeSetResult/></CreateChangeSetResponse>`)
	case "DescribeChangeSet":
		n.inspections++
		name := strings.TrimPrefix(r.Form.Get("ChangeSetName"), "native-")
		execution := "AVAILABLE"
		if n.executed["native-"+name] {
			execution = "EXECUTE_COMPLETE"
		}
		fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><StackId>%s</StackId><ChangeSetId>native-%s</ChangeSetId><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Status>CREATE_COMPLETE</Status><ExecutionStatus>%s</ExecutionStatus><Changes><member><ResourceChange><Action>Modify</Action><LogicalResourceId>Task</LogicalResourceId><ResourceType>AWS::ECS::TaskDefinition</ResourceType><Replacement>True</Replacement></ResourceChange></member></Changes></DescribeChangeSetResult></DescribeChangeSetResponse>`, id, name, n.planRelease, execution)
	case "ExecuteChangeSet":
		n.executions++
		if n.executed == nil {
			n.executed = map[string]bool{}
		}
		n.executed[r.Form.Get("ChangeSetName")] = true
		n.releases[id] = n.planRelease
		fmt.Fprint(w, `<ExecuteChangeSetResponse><ExecuteChangeSetResult/></ExecuteChangeSetResponse>`)
	default:
		n.forbidden++
		w.WriteHeader(403)
	}
}

func partialHeldFailure(t *testing.T, preservation ...SourceInventory) (*preparationReviewFixture, State, Candidate, *partialFixCloud, install.GuardedPlan) {
	t.Helper()
	f, st, fix := heldFailure(t)
	ctx := context.Background()
	o := st.Operation
	n := &partialFixCloud{releases: map[string]string{o.Source.AssetsStack: o.Source.Installed, o.Source.AppStack: o.Source.Installed}, status: "UPDATE_COMPLETE", repository: "111122223333.dkr.ecr.us-east-1.amazonaws.com/images", history: "original-history", planRelease: fixtureCandidate().Bundle.ID()}
	server := httptest.NewServer(n)
	t.Cleanup(server.Close)
	f.a.CFN = cloudformation.NewFromConfig(syntheticConfig(server.URL))
	assets, err := install.InspectIdentity(ctx, f.a.CFN, o.Source.AssetsStack)
	if err != nil {
		t.Fatal(err)
	}
	app, err := install.InspectIdentity(ctx, f.a.CFN, o.Source.AppStack)
	if err != nil {
		t.Fatal(err)
	}
	p, err := install.PrepareGuarded(ctx, f.a.CFN, fixtureCandidate().Bundle, strings.Repeat("a", 64), assets, app, "https://cache.test/assets", "https://cache.test/app")
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := install.InspectGuarded(ctx, f.a.CFN, &p); err != nil || !ready {
		t.Fatalf("old plan: %v", err)
	}
	key, err := f.a.Cache.Write(ctx, "operations/"+o.ID+"/accepted-B.json", p)
	if err != nil {
		t.Fatal(err)
	}
	inventory := SourceInventory{Assets: assets, App: app}
	if len(preservation) != 0 {
		inventory.Bucket, inventory.Table = preservation[0].Bucket, preservation[0].Table
	}
	if _, err = f.a.Cache.Write(ctx, sourceKey(o), inventory); err != nil {
		t.Fatal(err)
	}
	o.PlanHash, o.Phase, o.ApplyStarted = p.Hash, "apply_failed", true
	o.Source.ControllerDigest = "sha256:" + strings.Repeat("1", 64)
	st.Binding.ControllerDigest = o.Source.ControllerDigest
	o.Native["plan-inspected"], o.Native["assets-complete"] = key, "true"
	n.releases[o.Source.AssetsStack] = o.Target.Compatibility.BundleID
	n.changedStack = o.Source.AssetsStack
	n.revision = "<LastUpdatedTime>2026-10-02T00:00:00Z</LastUpdatedTime>"
	n.readOnly = true
	if err = f.store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	st, err = f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, _, _ := fixHTTPAuthority(t, f, st, false)
	f.c, f.w.Controller = c, c
	return f, st, fix, n, p
}

func TestPartialForwardFixHTTPProofAndPreservedAuthority(t *testing.T) {
	for _, scenario := range []string{"partial assets", "both B", "original A", "rollback", "busy", "recovery", "foreign", "drift", "repository drift", "missing stack", "source revision drift", "missing inventory", "missing anchor", "tampered anchor", "unconfirmed native", "controller marker", "installed controller", "checks failed"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix, n, old := partialHeldFailure(t)
			o := st.Operation
			allowed := scenario == "partial assets" || scenario == "both B" || scenario == "original A" || scenario == "rollback"
			switch scenario {
			case "both B":
				n.releases[o.Source.AppStack] = old.Release
			case "original A":
				n.releases[o.Source.AssetsStack] = o.Source.Installed
				n.revision = ""
			case "rollback":
				n.releases[o.Source.AssetsStack] = o.Source.Installed
				n.status = "UPDATE_ROLLBACK_COMPLETE"
			case "busy":
				n.status = "UPDATE_IN_PROGRESS"
			case "recovery":
				n.status = "UPDATE_ROLLBACK_FAILED"
			case "foreign":
				n.releases[o.Source.AssetsStack] = strings.Repeat("f", 64)
			case "drift":
				n.history = "replacement-history"
			case "repository drift":
				n.repository += "-foreign"
			case "missing stack":
				n.missingStack = o.Source.AppStack
			case "source revision drift":
				n.releases[o.Source.AssetsStack] = o.Source.Installed
			case "missing inventory":
				o.Native["source-inventory"] = "missing-original-inventory"
			case "unconfirmed native":
				delete(o.Native, "build-ended/prepare-trusted/1/1")
			case "missing anchor":
				o.PlanHash = ""
				delete(o.Native, "plan-inspected")
			case "tampered anchor":
				old.AppTemplate += "/tampered"
				key, err := f.a.Cache.Write(context.Background(), "tampered-plan", old)
				if err != nil {
					t.Fatal(err)
				}
				o.Native["plan-inspected"] = key
			case "controller marker":
				o.Native["controller/ControlHTTP/source"] = "1"
			case "installed controller":
				o.Native["installed-controller-digest"] = o.Source.ControllerDigest
			case "checks failed":
				o.Phase = "checks_failed"
			}
			if err := f.store.Save(context.Background(), st, st); err != nil {
				t.Fatal(err)
			}
			st, _ = f.store.Read(context.Background())
			c, denied, _ := fixHTTPAuthority(t, f, st, false)
			facts, creates := preservedFixFacts(st), n.creates
			w := postReviewedFix(t, c, st, fix)
			want := 409
			if allowed {
				want = 303
			}
			if w.Code != want || denied.Load() != 0 || n.forbidden != 0 || n.creates != creates {
				t.Fatalf("code=%d want=%d denied=%d native=%d body=%s", w.Code, want, denied.Load(), n.forbidden, w.Body.String())
			}
			if scenario == "unconfirmed native" && (!strings.Contains(w.Body.String(), "retry this release") || strings.Contains(w.Body.String(), "cancel safely")) {
				t.Fatal("post-mutation native refusal gave invalid recovery guidance")
			}
			after, _ := f.store.Read(context.Background())
			if !allowed {
				if fingerprint(after) != fingerprint(st) {
					t.Fatal("refusal mutated control")
				}
				return
			}
			if !after.Operation.ApplyStarted || preservedFixFacts(after) != facts || after.Operation.Native["fix-base-hash"] != st.Operation.PlanHash || after.Operation.Native["fix-base-key"] != st.Operation.Native["plan-inspected"] || after.Operation.Native["assets-complete"] != "" || after.Operation.Native["image-index"] != "" || after.Operation.PlanHash != "" {
				t.Fatal("acceptance lost held authority or reused target cursors")
			}
			if err := c.Action(context.Background(), 1, after.Revision, "cancel"); err == nil {
				t.Fatal("post-mutation cancellation allowed")
			}
		})
	}
}

func TestPartialForwardFixPreparationAndGuardedPlans(t *testing.T) {
	f, st, fix, n, old := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	accepted, _ := f.store.Read(ctx)
	oldHelper := map[string]string{"MAR_OPERATION_ID": st.Operation.ID, "MAR_BUILD_MODE": "prepare-trusted", "MAR_BUILD_KEY": "prepare-trusted/1/1", "MAR_EXECUTION": st.Operation.Execution, "MAR_ATTEMPT": "1", "MAR_WORKER_SHA256": st.Operation.Target.Compatibility.WorkerSHA, "CODEBUILD_BUILD_ID": "terminal-B-build"}
	if err := RunBuild(ctx, f.a, func(k string) string { return oldHelper[k] }); !errors.Is(err, ErrStale) {
		t.Fatalf("old B helper accepted after mutation: %v", err)
	}
	if err := f.a.CheckSource(ctx, st.Binding); err == nil {
		t.Fatal("ordinary source check accepted changed B")
	}
	// AWS.Prepare and the worker handoff both use real source SDK reads.
	configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
	f.w.Controller.CheckHeldSource = f.a.Controller(f.c.Machine).CheckHeldSource
	n.readOnly = false
	facts := preservedFixFacts(accepted)
	f.cloud.complete = false
	f.tick()
	f.tick()
	for id, vars := range f.cloud.jobs {
		vars["CODEBUILD_BUILD_ID"] = id
		builder := *f.a
		builder.Lambda = nil
		builder.SSM = nil
		err := RunBuild(ctx, &builder, func(k string) string { return vars[k] })
		if err == nil || !strings.Contains(err.Error(), "ThrottlingException") {
			t.Fatalf("C helper did not reach preserved private repository: %v", err)
		}
	}
	f.cloud.complete = true
	planned := f.until("plan", 14)
	if !planned.Operation.ApplyStarted || preservedFixFacts(planned) != facts {
		t.Fatal("preparation replaced original backup or gates")
	}
	n.planRelease = fix.Bundle.ID()
	creates, inspections := n.creates, n.inspections
	f.tick()
	ready := f.until("apply", 2)
	if n.creates-creates != 2 || n.inspections-inspections != 2 || n.executions != 0 || ready.Operation.PlanHash == old.Hash || ready.Operation.Native["assets-complete"] != "" {
		t.Fatal("new pair not fully inspected before execution")
	}
	var p install.GuardedPlan
	raw, err := f.a.Cache.Read(ctx, ready.Operation.Native["plan-inspected"], 2<<20)
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Assets.Release != old.Release || p.Assets.Revision == old.Assets.Revision {
		t.Fatal("C planned against A instead of current B")
	}
	f.withdrawn.Store(true)
	starts := f.cloud.starts
	f.tick()
	failed, _ := f.store.Read(ctx)
	if failed.Operation.Phase != "apply_failed" || f.cloud.starts != starts || n.executions != 0 || !failed.Operation.ApplyStarted {
		t.Fatal("withdrawn C crossed first release boundary")
	}
	// Once this target commits its first owned release build, later withdrawal
	// cannot strand an ordinary same-target continuation.
	f.withdrawn.Store(false)
	f.native.executions[failed.Operation.Execution] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(failed.Operation.Execution), Status: sfntypes.ExecutionStatusFailed, Input: aws.String(string(mustJSON(map[string]string{"operation": failed.Operation.ID})))}
	f.w.Controller = f.a.Controller(f.c.Machine)
	f.w.Controller.SFN = f.native
	if err := f.w.Controller.Action(ctx, 1, failed.Revision, "resume"); err != nil {
		t.Fatal(err)
	}
	started := f.tick()
	if started.Operation.Native["held-fix"] != "" || f.cloud.starts != starts+1 || !started.Operation.ApplyStarted {
		t.Fatal("C did not consume its withdrawal boundary with owned release registration")
	}
	f.withdrawn.Store(true)
	continued := f.tick()
	if continued.Operation.Phase != "apply" || !continued.Operation.ApplyStarted {
		t.Fatal("later withdrawal stranded same-target continuation")
	}
}

func TestPartialForwardFixMissingHeldAuthorityCannotLaunch(t *testing.T) {
	f, st, fix, n, _ := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	accepted, _ := f.store.Read(ctx)
	o := accepted.Operation
	delete(o.Native, "fix-base-hash")
	before := n.creates
	for _, phase := range []string{"prepare", "plan", "apply"} {
		o.Phase = phase
		var err error
		switch phase {
		case "prepare":
			_, err = f.a.Prepare(ctx, o)
		case "plan":
			_, err = f.a.Plan(ctx, o)
		case "apply":
			_, err = f.a.Apply(ctx, o)
		}
		if !errors.Is(err, ErrStale) {
			t.Fatalf("%s accepted missing authority: %v", phase, err)
		}
	}
	if n.creates != before || f.cloud.starts != 0 {
		t.Fatal("invalid held authority launched native work")
	}
}

// Publish a distinct qualified D through the real catalog verification path.
func laterFixCatalog(t *testing.T, f *preparationReviewFixture, st State, controllerDigest ...string) Candidate {
	t.Helper()
	if len(controllerDigest) > 1 {
		t.Fatal("laterFixCatalog accepts at most one controller digest")
	}
	documents := map[string][]byte{}
	var doc CatalogDocument
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/catalog" {
			_ = json.NewEncoder(w).Encode(doc)
			return
		}
		if raw, ok := documents[r.URL.Path]; ok {
			_, _ = w.Write(raw)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	object := func(path string, raw []byte) ObjectRef {
		documents[path] = raw
		return ObjectRef{URL: server.URL + path, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Bytes: int64(len(raw))}
	}
	d := fixtureCandidate()
	if len(controllerDigest) != 0 {
		repository, _, _ := strings.Cut(d.Bundle.Images["management"], "@")
		d.Bundle.Images["management"] = repository + "@" + controllerDigest[0]
		d.Compatibility.ControllerDigest = controllerDigest[0]
	}
	worker := object("/worker", []byte("synthetic later worker after "+st.Operation.Target.Compatibility.BundleID))
	d.Bundle.NativeWorkerSHA, d.Compatibility.WorkerSHA = worker.SHA256, worker.SHA256
	d.Compatibility.BundleID = d.Bundle.ID()
	release := object("/release", mustJSON(d.Bundle))
	d.Compatibility.ReleaseSHA = release.SHA256
	for i := range d.Compatibility.Restore {
		q := &d.Compatibility.Restore[i]
		artifact := object("/fixture/"+q.Component, []byte("synthetic D fixture"))
		proof := EvidenceManifest{Protocol: Protocol, Component: q.Component, BundleID: d.Bundle.ID(), ReleaseSHA: release.SHA256, WorkerSHA: worker.SHA256, SourceSchema: "schema1", RealAWS: true, AllVersions: true, FixtureReads: true, Completed: q.QualifiedAt, Artifacts: []ObjectRef{artifact}}
		ref := object("/proof/"+q.Component, mustJSON(proof))
		q.EvidenceURL, q.EvidenceSHA, q.EvidenceBytes = ref.URL, ref.SHA256, ref.Bytes
	}
	side := object("/sidecar", mustJSON(d.Compatibility))
	doc = CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{{Version: d.Bundle.Version, BundleID: d.Bundle.ID(), Release: release, Worker: worker, Sidecar: side}, {BundleID: st.Operation.Target.Compatibility.BundleID}}}
	f.a.Catalog = Catalog{HTTP: server.Client(), URL: server.URL + "/catalog", Cache: f.a.Cache}
	loaded, err := f.a.Catalog.Latest(context.Background(), st.Operation.Source)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

func TestPartialForwardFixFailedPreparationAndPlanKeepAcceptedAnchor(t *testing.T) {
	for _, stage := range []string{"prepare_failed", "plan_failed"} {
		t.Run(stage, func(t *testing.T) {
			f, st, fix, n, old := partialHeldFailure(t)
			ctx := context.Background()
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			accepted, _ := f.store.Read(ctx)
			configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
			// Make the first new phase fail through its actual native boundary.
			f.w.Controller = f.a.Controller(f.c.Machine)
			f.w.Controller.SFN = f.native
			if stage == "prepare_failed" {
				f.cloud.failed, f.cloud.diagnostic = true, true
			} else {
				f.until("plan", 14)
				n.history = "unexpected-history"
			}
			failed := f.until(stage, 4)
			// Restore the drift that prevented C from planning; the original
			// accepted B plan remains the authority for the next owner choice.
			if stage == "plan_failed" {
				n.history = "original-history"
			}
			if !failed.Operation.ApplyStarted || failed.Operation.Native["fix-base-hash"] != old.Hash || failed.Operation.PlanHash != "" || preservedFixFacts(failed) != preservedFixFacts(accepted) {
				t.Fatal("failed C replaced last accepted B authority")
			}
			// Same-target retry keeps the identical held authority.
			f.native.executions[failed.Operation.Execution] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(failed.Operation.Execution), Status: sfntypes.ExecutionStatusFailed, Input: aws.String(string(mustJSON(map[string]string{"operation": failed.Operation.ID})))}
			action := "retry-prepare"
			if stage == "plan_failed" {
				action = "retry-plan"
			}
			if err := f.w.Controller.Action(ctx, 1, failed.Revision, action); err != nil {
				t.Fatal(err)
			}
			retry, _ := f.store.Read(ctx)
			if !retry.Operation.canPrepare() || retry.Operation.Native["fix-base-hash"] != old.Hash {
				t.Fatal("same-target retry lost held authority")
			}
			// Retain a terminal receipt for the retried failure, then choose D.
			retry.Operation.Phase = stage
			if err := f.store.Save(ctx, retry, retry); err != nil {
				t.Fatal(err)
			}
			retry, _ = f.store.Read(ctx)
			d := laterFixCatalog(t, f, retry)
			c, denied, _ := fixHTTPAuthority(t, f, retry, false)
			w := postReviewedFix(t, c, retry, d)
			if w.Code != 303 || denied.Load() != 0 {
				t.Fatalf("later D refused: %d %s", w.Code, w.Body.String())
			}
			later, _ := f.store.Read(ctx)
			if later.Operation.Native["fix-base-hash"] != old.Hash || later.Operation.Native["fix-base-key"] != st.Operation.Native["plan-inspected"] || later.Operation.Target.Compatibility.BundleID != d.Bundle.ID() || !later.Operation.ApplyStarted || preservedFixFacts(later) != preservedFixFacts(accepted) {
				t.Fatal("D used nonexistent C plan or changed original recovery authority")
			}
		})
	}
}

func TestPartialForwardFixControllerProofRejectsChangedCodeAndMode(t *testing.T) {
	for _, scenario := range []string{"code", "mode", "weighted alias"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix, _, _ := partialHeldFailure(t)
			digest, mode := st.Operation.Source.ControllerDigest, ""
			if scenario == "code" {
				digest = "sha256:" + strings.Repeat("2", 64)
			} else if scenario == "mode" {
				mode = "unexpected-handler"
			}
			configurePartialControllerReads(t, f.a, digest, mode, scenario == "weighted alias")
			c := f.a.Controller(f.c.Machine)
			c.SFN = f.native
			if err := c.AcceptFix(context.Background(), 1, st.Revision, Readiness(st, fix)); err == nil {
				t.Fatal("changed active controller accepted")
			}
			after, _ := f.store.Read(context.Background())
			if fingerprint(after) != fingerprint(st) {
				t.Fatal("controller refusal mutated target")
			}
		})
	}
}

func configurePartialControllerReads(t *testing.T, a *AWS, digest, badMode string, weighted ...bool) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter" {
			controls := controllerOutputs{Controllers: map[string]string{}}
			for name := range controllerModes {
				controls.Controllers[name] = "controller-" + name
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(mustJSON(controls))}})
			return
		}
		name := strings.Split(strings.TrimPrefix(r.URL.Path, "/2015-03-31/functions/controller-"), "/")[0]
		mode, known := controllerModes[name]
		if !known || r.Method != "GET" {
			t.Errorf("forbidden controller call %s %s", r.Method, r.URL)
			w.WriteHeader(403)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/aliases/active") {
			if len(weighted) > 0 && weighted[0] {
				fmt.Fprint(w, `{"FunctionVersion":"1","RoutingConfig":{"AdditionalVersionWeights":{"2":0.1}}}`)
				return
			}
			fmt.Fprint(w, `{"FunctionVersion":"1"}`)
			return
		}
		if r.URL.Query().Get("Qualifier") == "2" {
			digest = "sha256:" + strings.Repeat("2", 64)
		}
		if badMode != "" {
			mode = badMode
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Code": map[string]string{"ResolvedImageUri": "repository@" + digest}, "Configuration": map[string]any{"Version": "1", "Environment": map[string]any{"Variables": map[string]string{"MAR_HANDLER_MODE": mode}}}})
	}))
	t.Cleanup(server.Close)
	cfg := syntheticConfig(server.URL)
	a.SSM = ssm.NewFromConfig(cfg)
	a.Lambda = lambda.NewFromConfig(cfg)
	return &reads
}

func TestPartialForwardFixWithdrawnUnappliedPlanKeepsAppliedAnchor(t *testing.T) {
	f, st, fix, n, old := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	accepted, _ := f.store.Read(ctx)
	configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
	f.w.Controller = f.a.Controller(f.c.Machine)
	f.w.Controller.SFN = f.native
	n.readOnly = false
	f.until("plan", 14)
	n.planRelease = fix.Bundle.ID()
	f.until("apply", 3)
	f.withdrawn.Store(true)
	failed := f.until("apply_failed", 2)
	if failed.Operation.PlanHash == "" || failed.Operation.PlanHash == old.Hash || n.executions != 0 {
		t.Fatal("C must have an inspected plan but no release execution")
	}
	d := laterFixCatalog(t, f, failed)
	c, denied, _ := fixHTTPAuthority(t, f, failed, false)
	w := postReviewedFix(t, c, failed, d)
	if w.Code != 303 || denied.Load() != 0 {
		t.Fatalf("D refused: %d %s", w.Code, w.Body.String())
	}
	later, _ := f.store.Read(ctx)
	if later.Operation.Native["fix-base-hash"] != old.Hash || later.Operation.Native["fix-base-key"] != st.Operation.Native["plan-inspected"] || preservedFixFacts(later) != preservedFixFacts(accepted) {
		t.Fatal("unapplied C displaced the actually applied B anchor or original recovery facts")
	}
	f.until("plan", 14)
	n.planRelease = d.Bundle.ID()
	ready := f.until("apply", 3)
	var p install.GuardedPlan
	raw, err := f.a.Cache.Read(ctx, ready.Operation.Native["plan-inspected"], 2<<20)
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Release != d.Bundle.ID() || p.Assets.Release != old.Release || n.executions != 0 {
		t.Fatal("D did not plan against actual partial B")
	}
}

func TestPartialForwardFixPollingDefersControllerProofUntilHandoff(t *testing.T) {
	f, st, fix, _, _ := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	reads := configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
	f.w.Controller = f.a.Controller(f.c.Machine)
	f.w.Controller.SFN = f.native
	f.cloud.complete = false
	f.tick()
	if reads.Load() != 0 {
		t.Fatal("caching the worker repeated the controller proof before the build-launch tick")
	}
	f.tick()
	before := reads.Load()
	f.tick()
	if reads.Load() != before {
		t.Fatal("polling an owned pending preparation build repeated controller proof")
	}
	// Drift during preparation must still be rejected at the worker handoff.
	configurePartialControllerReads(t, f.a, "sha256:"+strings.Repeat("2", 64), "")
	f.cloud.complete = true
	failed := f.until("prepare_failed", 14)
	if !strings.Contains(failed.Operation.Failure, "active controller differs") {
		t.Fatalf("handoff did not freshly reject controller drift: %s", failed.Operation.Failure)
	}
}

func TestPartialForwardFixRetryChecksSourceBeforeFirstBuild(t *testing.T) {
	for _, drift := range []string{"controller", "protected stack"} {
		t.Run(drift, func(t *testing.T) {
			f, st, fix, n, _ := partialHeldFailure(t)
			ctx := context.Background()
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
			f.w.Controller = f.a.Controller(f.c.Machine)
			f.w.Controller.SFN = f.native
			f.cloud.failed, f.cloud.diagnostic = true, true
			failed := f.until("prepare_failed", 4)
			f.native.executions[failed.Operation.Execution] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(failed.Operation.Execution), Status: sfntypes.ExecutionStatusFailed, Input: aws.String(string(mustJSON(map[string]string{"operation": failed.Operation.ID})))}
			if err := f.w.Controller.Action(ctx, 1, failed.Revision, "retry-prepare"); err != nil {
				t.Fatal(err)
			}
			retry, _ := f.store.Read(ctx)
			if retry.Operation.Native["prepare-index"] != "0" || !retry.Operation.ApplyStarted {
				t.Fatal("owner retry did not retain the partial-apply first-index state")
			}
			if drift == "controller" {
				configurePartialControllerReads(t, f.a, "sha256:"+strings.Repeat("2", 64), "")
			} else {
				n.history = "foreign-history"
			}
			f.cloud.failed, f.cloud.complete = false, false
			starts, facts := f.cloud.starts, preservedFixFacts(retry)
			var after State
			for tick := 0; tick < 4; tick++ {
				after = f.tick()
				if f.cloud.starts != starts {
					t.Fatal("owner retry launched a new preparation build after source drift")
				}
				if after.Operation.Phase == "prepare_failed" {
					break
				}
			}
			if after.Operation.Phase != "prepare_failed" || after.Operation.Failure == "" || preservedFixFacts(after) != facts {
				t.Fatal("source refusal failed to retain the held operation and actionable failure")
			}
		})
	}
}

func TestPartialForwardFixInvalidAuthorityShowsBlockedGuidance(t *testing.T) {
	for _, invalid := range []string{"backup", "anchor"} {
		t.Run(invalid, func(t *testing.T) {
			f, st, fix, _, _ := partialHeldFailure(t)
			ctx := context.Background()
			if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
				t.Fatal(err)
			}
			accepted, _ := f.store.Read(ctx)
			if invalid == "backup" {
				accepted.Operation.Backup.Complete = false
			} else {
				delete(accepted.Operation.Native, "fix-base-hash")
			}
			if err := f.store.Save(ctx, accepted, accepted); err != nil {
				t.Fatal(err)
			}
			starts, facts := f.cloud.starts, preservedFixFacts(accepted)
			failed := f.until("prepare_failed", 1)
			page := httptest.NewRecorder()
			HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			body := page.Body.String()
			if page.Code != 200 || !strings.Contains(body, "separately authorized recovery") || strings.Contains(body, "/actions/retry-prepare") || strings.Contains(body, "/actions/cancel") || strings.Contains(body, "Choose this qualified fix") {
				t.Fatalf("invalid authority offered an unsupported action or no recovery guidance: %s", body)
			}
			if !strings.Contains(failed.Operation.Failure, "accepted-plan evidence") || f.cloud.starts != starts || failed.Operation.canPrepare() || preservedFixFacts(failed) != facts {
				t.Fatal("authority refusal lost original evidence or claimed preparation could continue")
			}
			if err := f.c.Action(ctx, 1, failed.Revision, "cancel"); err == nil {
				t.Fatal("invalid proof allowed cancellation after release changes")
			}
			retryController, denied, predecessorReads := fixHTTPAuthority(t, f, failed, false)
			err := retryController.Action(ctx, 1, failed.Revision, "retry-prepare")
			after, read := f.store.Read(ctx)
			if read != nil {
				t.Fatal(read)
			}
			t.Logf("owner retry error=%v; before phase=%s attempt=%d failure=%q execution=%s; after phase=%s attempt=%d failure=%q execution=%s; predecessor reads=%d forbidden calls=%d", err, failed.Operation.Phase, failed.Operation.Attempt, failed.Operation.Failure, failed.Operation.Execution, after.Operation.Phase, after.Operation.Attempt, after.Operation.Failure, after.Operation.Execution, predecessorReads.Load(), denied.Load())
			if preservedFixFacts(after) != facts || denied.Load() != 0 {
				t.Fatal("owner retry changed original recovery facts or used a forbidden API")
			}
			if fingerprint(after) != fingerprint(failed) {
				t.Error("unsupported retry changed control, advanced the attempt or cleared the failure")
			}
			if err == nil || !strings.Contains(err.Error(), "preparation authority") {
				t.Errorf("invalid held authority lacked an explicit refusal for a stale owner retry: %v", err)
			}
		})
	}
}

func TestPartialForwardFixWorkerRecordsNativeRecoveryFailure(t *testing.T) {
	f, st, fix, n, _ := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
	f.w.Controller = f.a.Controller(f.c.Machine)
	f.w.Controller.SFN = f.native
	n.status = "UPDATE_ROLLBACK_FAILED"
	starts := f.cloud.starts
	failed := f.until("prepare_failed", 2)
	if !failed.Operation.RecoveryRequired || f.cloud.starts != starts || failed.AdmissionOpen || failed.WritersOpen || !failed.Operation.Backup.Hold {
		t.Fatal("worker did not retain its native recovery failure and original holds")
	}
	page := httptest.NewRecorder()
	HTTP{Controller: f.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
	body := page.Body.String()
	for _, want := range []string{"Couldn’t prepare the selected fix. Reviews remain paused", "UPDATE_ROLLBACK_FAILED", "Preserve all live data and recovery copies", "separately authorized recovery"} {
		if !strings.Contains(body, want) {
			t.Fatalf("native recovery page omitted %q", want)
		}
	}
	for _, wrong := range []string{"evidence can be verified", "retrying preparation", "retry preparation or cancel", "/actions/retry-prepare", "/actions/cancel"} {
		if strings.Contains(body, wrong) {
			t.Fatalf("native recovery page offered misleading guidance or action: %q", wrong)
		}
	}
	after, _ := f.store.Read(ctx)
	if fingerprint(after) != fingerprint(failed) {
		t.Fatal("rendering recovery guidance changed the operation")
	}
}

func TestPartialForwardFixOpenGateFailureKeepsRetryGuidance(t *testing.T) {
	f, st, fix, _, _ := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	accepted, _ := f.store.Read(ctx)
	accepted.AdmissionOpen = true
	if err := f.store.Save(ctx, accepted, accepted); err != nil {
		t.Fatal(err)
	}
	failed := f.until("prepare_failed", 1)
	if !failed.Operation.heldFix() || !strings.Contains(failed.Operation.Failure, "retrying preparation") || strings.Contains(failed.Operation.Failure, "separately authorized recovery") || f.cloud.starts != 0 {
		t.Fatal("gate-only refusal contradicted valid held-evidence retry authority")
	}
}

func TestPartialForwardFixMalformedPreparationIndexFailsBeforeBuild(t *testing.T) {
	f, st, fix, _, _ := partialHeldFailure(t)
	ctx := context.Background()
	if err := f.c.AcceptFix(ctx, 1, st.Revision, Readiness(st, fix)); err != nil {
		t.Fatal(err)
	}
	configurePartialControllerReads(t, f.a, st.Operation.Source.ControllerDigest, "")
	accepted, _ := f.store.Read(ctx)
	accepted.Operation.Native["prepare-index"] = "malformed"
	if err := f.store.Save(ctx, accepted, accepted); err != nil {
		t.Fatal(err)
	}
	failed := f.until("prepare_failed", 2)
	if !strings.Contains(failed.Operation.Failure, "preparation index") || f.cloud.starts != 0 {
		t.Fatal("invalid cursor was guessed as zero or started preparation")
	}
}
