package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Native termination coverage is qualified separately; this harness focuses on
// real Worker/Controller retry actions and AWS.Verify's complete check ordering.
type verificationTasks struct{ *AWS }

func (verificationTasks) Reconcile(context.Context, *Operation) (bool, error) { return true, nil }

func TestLateVerificationFailureRetriesEveryCheckAndRetainsAllFixtureLaunches(t *testing.T) {
	runLateVerificationRetry(t, false, false, false)
}
func TestChosenControllerFixFullVerificationRetriesAndReopens(t *testing.T) {
	runLateVerificationRetry(t, true, false, false)
}
func TestControllerPrewritePreparationFailureChoosesFixAndFullyReopens(t *testing.T) {
	runLateVerificationRetry(t, true, true, true)
}
func TestControllerPrewritePreparationFailureChangedImageChoosesFixAndFullyReopens(t *testing.T) {
	runLateVerificationRetry(t, true, true, false)
}
func runLateVerificationRetry(t *testing.T, controllerFix, prewriteFailure, unchangedControllerImage bool) {
	ctx := context.Background()
	store, api := localStore(t)
	appStore, _ := localStore(t)
	target := fixtureCandidate().Pinned()
	target.Worker = ObjectRef{Key: "worker", SHA256: target.Compatibility.WorkerSHA}
	source := SourceInventory{App: install.StackIdentity{ID: "app", Tags: []cfntypes.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: map[string]string{"ReleaseID": target.Compatibility.BundleID}, Resources: map[string]string{}}, Assets: install.StackIdentity{ID: "assets", Tags: []cfntypes.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}, Outputs: map[string]string{"ReleaseID": target.Compatibility.BundleID}, Resources: map[string]string{}}, Bucket: "history", Table: appStore.Table}
	var a *AWS
	var controllers *fixControllerCloud
	var chosen *preparationReviewFixture
	var originalBackup, originalSource, originalDurable string
	var originalFixtureKeys []string
	var originalFixtureARN string
	var mu sync.Mutex
	counts := map[string]int{}
	objects := map[string][]byte{}
	tasks := map[string]map[string]string{}
	executions := map[string]bool{}
	healthy := false
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:fixture"
	cluster := "arn:aws:ecs:us-east-1:111122223333:cluster/helpers"
	// AWS fakes retain real launch input and native identities; they never call a
	// cloud API. Helper dispatch/receipts and workflow manifests use real adapters.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assets/logo.svg" {
			mu.Lock()
			counts["health"]++
			ok := healthy
			mu.Unlock()
			if !ok {
				w.WriteHeader(503)
			}
			return
		}
		if controllers != nil && strings.Contains(r.URL.Path, "function:controller-") {
			controllers.ServeHTTP(w, r)
			return
		}
		if controllers != nil && strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
			if strings.Contains(string(raw), "/multi-agent-reviewer/lifecycle/outputs") {
				controllers.ServeHTTP(w, r)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/2015-03-31/functions/") {
			if strings.HasSuffix(r.URL.Path, "/invocations") {
				mu.Lock()
				counts["configuration"]++
				mu.Unlock()
				fmt.Fprint(w, `{}`)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/aliases/recovery") {
				fmt.Fprint(w, `{"FunctionVersion":"1","RevisionId":"recovery-revision"}`)
				return
			}
			mu.Lock()
			counts["controller"]++
			mu.Unlock()
			fmt.Fprintf(w, `{"Configuration":{"Version":"2"},"Code":{"ResolvedImageUri":"repo@%s"}}`, target.Compatibility.ControllerDigest)
			return
		}
		if r.URL.Query().Has("versions") { // No originals; additions still require the operation ledger.
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprint(w, `<ListVersionsResult><IsTruncated>false</IsTruncated>`)
			for key, body := range objects {
				fmt.Fprintf(w, `<Version><Key>%s</Key><VersionId>1</VersionId><LastModified>2026-10-01T00:00:00Z</LastModified><Size>%d</Size><ETag>etag</ETag></Version>`, key, len(body))
			}
			fmt.Fprint(w, `</ListVersionsResult>`)
			return
		}
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/history/") {
			mu.Lock()
			defer mu.Unlock()
			if body, ok := objects[strings.TrimPrefix(r.URL.Path, "/history/")]; ok {
				_, _ = w.Write(body)
				return
			}
			w.WriteHeader(404)
			fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var in map[string]json.RawMessage
		_ = json.Unmarshal(raw, &in)
		get := func(k string) string { var value string; _ = json.Unmarshal(in[k], &value); return value }
		action := r.Header.Get("X-Amz-Target")
		switch {
		case strings.HasSuffix(action, "GetParameter"):
			outputs := map[string]any{"fixtureStateMachineArn": machine, "bucket": "history", "lifecycleFixtureDefinitions": []string{"fixture:1"}, "lifecycleSQL": SQLTask{Cluster: cluster, Definition: "sql:1", Subnets: []string{"subnet-1"}, SecurityGroups: []string{"sg-1"}}, "lifecycleEFS": SQLTask{Cluster: cluster, Definition: "efs:1", Subnets: []string{"subnet-1"}, SecurityGroups: []string{"sg-1"}}}
			value, _ := json.Marshal(outputs)
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(value)}})
		case strings.HasSuffix(action, "RunTask"):
			var request ecs.RunTaskInput
			_ = json.Unmarshal(raw, &request)
			env := map[string]string{}
			for _, v := range request.Overrides.ContainerOverrides[0].Environment {
				env[aws.ToString(v.Name)] = aws.ToString(v.Value)
			}
			mode := env["MAR_SQL_MODE"]
			mu.Lock()
			counts[mode]++
			id := fmt.Sprintf("arn:aws:ecs:us-east-1:111122223333:task/helpers/%d", len(tasks)+1)
			tasks[id] = map[string]string{"definition": aws.ToString(request.TaskDefinition), "startedBy": aws.ToString(request.StartedBy), "group": aws.ToString(request.Group)}
			mu.Unlock()
			if _, e := a.Cache.Write(ctx, env["MAR_SQL_RECEIPT"], map[string]string{"mode": mode, "verified": "synthetic native helper receipt"}); e != nil {
				t.Error(e)
			}
			fmt.Fprintf(w, `{"tasks":[{"taskArn":%q}]}`, id)
		case strings.HasSuffix(action, "DescribeTasks"):
			var ids []string
			_ = json.Unmarshal(in["tasks"], &ids)
			mu.Lock()
			task := tasks[ids[0]]
			mu.Unlock()
			fmt.Fprintf(w, `{"tasks":[{"taskArn":%q,"clusterArn":%q,"taskDefinitionArn":%q,"startedBy":%q,"group":%q,"lastStatus":"STOPPED","containers":[{"name":"host","exitCode":0}]}]}`, ids[0], cluster, task["definition"], task["startedBy"], task["group"])
		case strings.HasSuffix(action, "StartBuild"):
			var request codebuild.StartBuildInput
			_ = json.Unmarshal(raw, &request)
			env := map[string]string{}
			for _, v := range request.EnvironmentVariablesOverride {
				env[aws.ToString(v.Name)] = aws.ToString(v.Value)
			}
			mu.Lock()
			counts["storage"]++
			mu.Unlock()
			if e := RunBuild(ctx, a, func(k string) string { return env[k] }); e != nil {
				t.Error(e)
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, `{"build":{"id":"storage-build"}}`)
		case strings.HasSuffix(action, "BatchGetBuilds"):
			fmt.Fprint(w, `{"builds":[{"id":"storage-build","buildComplete":true,"buildStatus":"SUCCEEDED"}]}`)
		case strings.HasSuffix(action, "DescribeExecution"):
			id := get("executionArn")
			mu.Lock()
			exists := executions[id]
			mu.Unlock()
			if id != "first" && !exists {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
				return
			}
			status := "FAILED"
			if exists {
				status = "SUCCEEDED"
			}
			fmt.Fprintf(w, `{"executionArn":%q,"status":%q}`, id, status)
		case strings.HasSuffix(action, "StartExecution"):
			var input hosted.ExecutionInput
			if get("stateMachineArn") == machine {
				if e := json.Unmarshal([]byte(get("input")), &input); e != nil {
					t.Error(e)
				}
				// Assert the immutable ledger and operation authority precede the launch.
				st, e := store.Read(ctx)
				if e != nil {
					t.Error(e)
				}
				runs, e := a.fixtureRuns(ctx, st.Operation)
				if e != nil || !containsRun(runs, input.RunID) {
					t.Errorf("launch lacks evidence: %v %v", runs, e)
				}
				mu.Lock()
				counts["fixture"]++
				executions[replaceMachine(machine)+":"+input.RunID] = true
				for key, body := range fixtureManifestObjects(t, input) {
					objects[key] = body
				}
				mu.Unlock()
			}
			if get("stateMachineArn") != machine {
				mu.Lock()
				counts["lifecycle-start"]++
				executions[replaceMachine(get("stateMachineArn"))+":"+get("name")] = true
				mu.Unlock()
			}
			fmt.Fprint(w, `{"executionArn":"started","startDate":1}`)
		default:
			// CloudFormation query protocol is used by the actual identity inspector.
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
			_ = r.ParseForm()
			action = r.Form.Get("Action")
			id := r.Form.Get("StackName")
			w.Header().Set("Content-Type", "text/xml")
			if action == "DescribeStacks" {
				fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>%s</StackId><StackName>%s</StackName><CreationTime>2026-10-01T00:00:00Z</CreationTime><StackStatus>UPDATE_COMPLETE</StackStatus><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Outputs><member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, id, id, target.Compatibility.BundleID, target.Compatibility.BundleID)
				return
			}
			if action == "ListStackResources" {
				fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`)
				return
			}
			t.Errorf("unexpected native request %s %s %s", r.Method, r.URL.Path, action)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a = &AWS{Config: cfg, Store: store, Cache: memoryRecovery(), Dynamo: api, CFN: cloudformation.NewFromConfig(cfg), Build: codebuild.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), S3: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true }), Project: "verify", ConfigurationFunction: "configuration"}
	before, _ := store.Read(ctx)
	after := before
	o := &Operation{ID: strings.Repeat("e", 64), Execution: "first", Source: before.Binding, Phase: "verify", Attempt: 1, ApplyStarted: true, Hold: true, PreviousAdmission: true, PreviousWriters: true, Target: target, Native: map[string]string{}, Backup: &Backup{ID: strings.Repeat("b", 64), Hold: true}}
	o.Source.Origin = server.URL
	o.Source.ManagementOrigin = server.URL
	o.Native["installed-controller-digest"] = target.Compatibility.ControllerDigest
	for i := 0; i < 6; i++ {
		prefix := fmt.Sprintf("controller/%d/", i)
		o.Native[prefix+"function"] = fmt.Sprint(i)
		o.Native[prefix+"installed"] = "2"
		o.Native[prefix+"source"] = "1"
	}
	seedBaseline := func() {
		o.Backup.InventoryKey = backupPrefix(o) + "inventory/0.json"
		preserved := map[string]any{o.Backup.InventoryKey: InventoryPage{Page: 0, Finished: true, Objects: []VersionProof{}, DynamoKey: backupPrefix(o) + "durable.json"}}
		if !controllerFix {
			preserved[sourceKey(o)] = source
		}
		for key, value := range preserved {
			if _, e := a.Cache.Write(ctx, key, value); e != nil {
				t.Fatal(e)
			}
		}
		items, e := a.durableDynamo(ctx, appStore.Table)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = a.Cache.Write(ctx, backupPrefix(o)+"durable.json", items); e != nil {
			t.Fatal(e)
		}
		if len(items) == 0 {
			t.Fatal("preservation test requires original durable configuration")
		}
		originalDurable = fingerprint(items)
	}
	if controllerFix {
		var st State
		var fix Candidate
		var stacks *partialFixCloud
		chosen, st, fix, stacks, controllers = controllerHeldFailure(t, unchangedControllerImage, source)
		store = chosen.store
		a.Store = store
		a.Cache = chosen.a.Cache
		a.CFN = chosen.a.CFN
		original, err := a.Cache.Read(ctx, sourceKey(st.Operation), 2<<20)
		if err != nil || json.Unmarshal(original, &source) != nil {
			t.Fatal("original inventory missing", err)
		}
		o = st.Operation
		o.Source.Origin = server.URL
		o.Source.ManagementOrigin = server.URL
		st.Binding = o.Source
		o.FixtureKeys = nil
		o.Backup.InventoryKey = backupPrefix(o) + "inventory/0.json"
		if err := store.Save(ctx, st, st); err != nil {
			t.Fatal(err)
		}
		// Create actual immutable B fixture history and an active cursor before C is chosen.
		for i := 0; i < 6; i++ {
			live, _ := store.Read(ctx)
			o = live.Operation
			done, key, err := a.fixture(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			fresh, _ := store.Read(ctx)
			fresh.Operation = o
			if done {
				o.Native["verified-fixture"] = key
			}
			if err := store.Save(ctx, fresh, fresh); err != nil {
				t.Fatal(err)
			}
			if done {
				break
			}
			if i == 5 {
				t.Fatal("B fixture did not finish")
			}
		}
		st, _ = store.Read(ctx)
		o = st.Operation
		originalFixtureARN = o.Native["fixture-execution"]
		originalFixtureKeys = append([]string(nil), o.FixtureKeys...)
		seedBaseline()
		originalBackup, originalSource = fingerprint(o.Backup), fingerprint(o.Source)
		if err := store.Record(ctx, nativeKey(originalFixtureARN), NativeReceipt{ARN: originalFixtureARN, Status: "SUCCEEDED"}, nil); err != nil {
			t.Fatal(err)
		}
		if w := postReviewedFix(t, chosen.c, st, fix); w.Code != 303 {
			t.Fatalf("C acceptance %d %s", w.Code, w.Body.String())
		}
		accepted, _ := store.Read(ctx)
		if accepted.Operation.Native["fixture-execution"] != "" || accepted.Operation.Native["verified-fixture"] != "" {
			t.Fatal("C retained B's active verification cursor")
		}
		if prewriteFailure {
			facts := preservedFixFacts(accepted)
			pointer, anchor := accepted.Operation.Native["fix-controller-base"], accepted.Operation.Native["fix-base-hash"]
			chosen.cloud.failed, chosen.cloud.diagnostic = true, true
			failed := chosen.until("prepare_failed", 8)
			if chosen.cloud.starts == 0 || controllers.mutations != 0 || stacks.executions != 0 {
				t.Fatal("C did not fail actual preparation before release writes")
			}
			chosen.native.executions[failed.Operation.Execution].Status = "FAILED"
			failedControllerDigest := fix.Compatibility.ControllerDigest
			if unchangedControllerImage {
				fix = laterFixCatalog(t, chosen, failed)
			} else {
				fix = laterFixCatalog(t, chosen, failed, "sha256:"+strings.Repeat("d", 64))
				if fix.Compatibility.ControllerDigest == failedControllerDigest {
					t.Fatal("changed-image D setup reused unactivated C digest")
				}
			}
			if same := controllers.digests["2"] == fix.Compatibility.ControllerDigest; same != unchangedControllerImage {
				t.Fatalf("B/D controller digest relation: same=%v want=%v B=%s D=%s", same, unchangedControllerImage, controllers.digests["2"], fix.Compatibility.ControllerDigest)
			}
			chosen.c = chosen.a.Controller(chosen.c.Machine)
			chosen.c.SFN = chosen.native
			chosen.w.Controller = chosen.c
			page := httptest.NewRecorder()
			HTTP{Controller: chosen.c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if page.Code != 200 || !strings.Contains(page.Body.String(), "Choose this qualified fix") {
				t.Fatalf("D unavailable on owner GET: %d %s", page.Code, page.Body.String())
			}
			if w := postReviewedFix(t, chosen.c, failed, fix); w.Code != 303 {
				t.Fatalf("D acceptance %d %s", w.Code, w.Body.String())
			}
			later, _ := store.Read(ctx)
			if preservedFixFacts(later) != facts || later.Operation.Native["fix-controller-base"] != pointer || later.Operation.Native["fix-base-hash"] != anchor {
				t.Fatal("D changed original protection or applied B authority")
			}
			chosen.cloud.failed, chosen.cloud.diagnostic = false, false
		}
		stacks.readOnly = false
		creates, inspections := stacks.creates, stacks.inspections
		chosen.until("plan", 16)
		stacks.planRelease = fix.Bundle.ID()
		chosen.until("apply", 3)
		if stacks.creates-creates != 2 || stacks.inspections-inspections != 2 || stacks.executions != 0 {
			t.Fatal("chosen target did not freshly inspect both plans before writes")
		}
		ready := chosen.until("verify", 80)
		o = ready.Operation
		target = o.Target
		if o.Native["fix-controller-base"] == "" {
			t.Fatal("test did not reach a real chosen controller fix")
		}
		raw, err := a.Cache.Read(ctx, sourceKey(o), 2<<20)
		if err != nil || json.Unmarshal(raw, &source) != nil {
			t.Fatal("lost original inventory", err)
		}
		before = ready
		after = ready
		// B's one launch is historical evidence; the chosen target must launch once on every checks attempt.
	}
	if !controllerFix {
		seedBaseline()
	}
	var e error
	after.Operation = o
	after.AdmissionOpen = false
	after.WritersOpen = false
	if e = store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	controller := Controller{Store: store, SFN: a.SFN, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:lifecycle"}
	if controllerFix {
		controller = chosen.c
	}
	worker := Worker{Controller: controller, Tasks: verificationTasks{a}}
	for attempt := 1; attempt <= 3; attempt++ {
		mu.Lock()
		healthy = attempt == 3
		mu.Unlock()
		for tick := 0; tick < 30; tick++ {
			st, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			result, e := worker.Tick(ctx, Tick{Operation: o.ID, Execution: st.Operation.Execution})
			if e != nil {
				t.Fatal(e)
			}
			if result.Done || result.Failed {
				break
			}
			if tick == 29 {
				t.Fatal("verify never completed")
			}
		}
		st, e := store.Read(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if len(st.Operation.FixtureKeys) != attempt+len(originalFixtureKeys) {
			t.Fatalf("prior fixture launch evidence lost; phase=%s native=%v counts=%v", st.Operation.Phase, st.Operation.Native, counts)
		}
		mu.Lock()
		for _, check := range []string{"verify", "efs-verify", "storage", "configuration", "fixture"} {
			expected := attempt
			if controllerFix && check == "fixture" {
				expected++
			}
			if counts[check] != expected {
				t.Errorf("%s was reused/skipped: %v", check, counts)
			}
		}
		mu.Unlock()
		if controllerFix {
			if fingerprint(st.Operation.Source) != originalSource || fingerprint(heldBackup(st.Operation.Backup)) != originalBackup {
				t.Fatal("chosen target verification changed original A protection before completion")
			}
			for _, key := range originalFixtureKeys {
				found := false
				for _, saved := range st.Operation.FixtureKeys {
					found = found || key == saved
				}
				if !found {
					t.Fatal("B immutable fixture evidence lost")
				}
			}
			if st.Operation.Native["fixture-execution"] == originalFixtureARN {
				t.Fatal("chosen target reused B fixture launch")
			}
		}
		if attempt < 3 {
			if st.Operation.Phase != "checks_failed" || st.AdmissionOpen || st.WritersOpen || !st.Operation.Hold || !st.Operation.Backup.Hold || st.Operation.VerificationKey != "" {
				t.Fatal("late failure reopened installation")
			}
			if controllerFix {
				chosen.native.executions[st.Operation.Execution].Status = "FAILED"
			}
			if e = controller.Action(ctx, st.Binding.OwnerID, st.Revision, "retry-checks"); e != nil {
				t.Fatal(e)
			}
			st, _ = store.Read(ctx)
			for key := range st.Operation.Native {
				if strings.HasPrefix(key, "verified-") {
					t.Fatal("owner retry retained a completed preservation check")
				}
			}
		} else if st.Operation.Phase != "complete" || !st.AdmissionOpen || !st.WritersOpen || st.Operation.Hold {
			t.Fatal("successful rechecks did not complete")
		}
	}
	if controllerFix {
		final, err := store.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if final.Operation.VerificationKey == "" || final.Binding.Installed != target.Compatibility.BundleID || final.Operation.Backup.Hold {
			t.Fatal("chosen target completed without final receipt/binding/hold release")
		}
		raw, err := a.Cache.Read(ctx, final.Operation.VerificationKey, 2<<20)
		var receipt map[string]any
		if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt["release"] != target.Compatibility.BundleID || receipt["credential_free_fixture"] != final.Operation.Native["verified-fixture"] {
			t.Fatal("chosen target receipt is not tied to fresh successful checks")
		}
		for name := range controllerModes {
			version := "3"
			if unchangedControllerImage {
				version = "2"
			}
			installedImage := controllers.digest(name, version)
			if controllers.active[name] != version || controllers.latest[name] != target.Compatibility.ControllerDigest || installedImage != target.Compatibility.ControllerDigest || controllers.probes[name+":"+version] != 1 {
				t.Fatalf("chosen controller %s not freshly qualified: active=%s want=%s latest=%s published=%s want=%s probes=%d want=1", name, controllers.active[name], version, controllers.latest[name], installedImage, target.Compatibility.ControllerDigest, controllers.probes[name+":"+version])
			}
		}
		items, err := a.durableDynamo(ctx, appStore.Table)
		if err != nil || fingerprint(items) != originalDurable {
			t.Fatal("chosen target altered original durable data", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !controllerFix && counts["controller"] != 6 || counts["health"] < 3 {
		t.Fatalf("late health/controller checks skipped: %v", counts)
	}
}
func containsRun(runs []string, run string) bool {
	for _, r := range runs {
		if r == run {
			return true
		}
	}
	return false
}

func heldBackup(b *Backup) *Backup {
	copy := *b
	copy.Hold = true
	return &copy
}
