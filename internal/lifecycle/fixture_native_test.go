package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestNativeAcceptanceFixtureStartsRealWorkflowAndRequiresItsCommittedManifests(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "verify", Attempt: 1, Hold: true, Native: map[string]string{}}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:FixtureMachine4389872B-local"
	var mu sync.Mutex
	var input hosted.ExecutionInput
	starts := 0
	status := ""
	committed := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		target := r.Header.Get("X-Amz-Target")
		if strings.HasSuffix(target, "GetParameter") {
			// HostedOutputs emits GitHub IDs as strings in the deployed SSM document.
			value := fmt.Sprintf(`{"fixtureStateMachineArn":%q,"bucket":"fixture-bucket","lifecycleFixtureDefinitions":["fixture:1"],"githubAppId":"123456","githubInstallationId":"789012"}`, machine)
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": value}})
			return
		}
		if strings.HasSuffix(target, "DescribeExecution") {
			if status == "" {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist","message":"synthetic missing"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
			return
		}
		if strings.HasSuffix(target, "StartExecution") {
			var in struct {
				Input           string
				Name            string
				StateMachineArn string
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.StateMachineArn != machine || json.Unmarshal([]byte(in.Input), &input) != nil {
				t.Error("wrong fixture workflow/input")
			}
			starts++
			status = "RUNNING"
			fmt.Fprint(w, `{"executionArn":"fixture","startDate":1}`)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/fixture-bucket/")
		if body, ok := committed[key]; ok {
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(404)
		fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: store, Cache: memoryRecovery(), SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), S3: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })}
	o := after.Operation
	if _, e := a.Cache.Write(ctx, sourceKey(o), SourceInventory{Bucket: "fixture-bucket"}); e != nil {
		t.Fatal(e)
	}
	if done, _, e := a.fixture(ctx, o); e != nil || done {
		t.Fatalf("fixture launch: %v %v", done, e)
	}
	saved, _ := store.Read(ctx)
	if ok, e := store.Barrier().FixtureParent(ctx, saved.Operation.Native["fixture-execution"]); e != nil || !ok {
		t.Fatalf("fixture lacks retained operation authority: %v %v", ok, e)
	}
	fixtureARN := "arn:aws:ecs:us-east-1:111122223333:task/cluster/fixture"
	task := observedNativeTask{task: et.Task{TaskArn: aws.String(fixtureARN), TaskDefinitionArn: aws.String("fixture:1"), Group: aws.String(saved.Operation.Native["fixture-execution"]), LastStatus: aws.String("RUNNING")}}
	if e := store.Barrier().AuthorizeTask(ctx, task, saved.Operation.Native["fixture-execution"], "", fixtureARN); e != nil {
		t.Fatalf("owned fixture task denied: %v", e)
	}
	task.task.TaskDefinitionArn = aws.String("live-provider:1")
	if e := store.Barrier().AuthorizeTask(ctx, task, saved.Operation.Native["fixture-execution"], "", fixtureARN); e == nil {
		t.Fatal("fixture authority allowed an ordinary paid-provider task")
	}
	mu.Lock()
	status = "SUCCEEDED"
	mu.Unlock()
	if done, _, e := a.fixture(ctx, o); e == nil || done {
		t.Fatal("workflow success manufactured a fixture receipt without manifests")
	}
	// Commit valid synthetic outputs through the real S3 SDK/read/verifier boundary.
	mu.Lock()
	for key, raw := range fixtureManifestObjects(t, input) {
		committed[key] = raw
	}
	mu.Unlock()
	if done, key, e := a.fixture(ctx, o); e != nil || !done || key == "" {
		t.Fatalf("committed fixture not verified: %v %s %v", done, key, e)
	}
	if starts != 1 {
		t.Fatalf("fixture launched %d executions", starts)
	}
	if store.Barrier().VerifyParent(ctx, "unrelated") == nil {
		t.Fatal("unrelated execution gained fixture authority")
	}
}

func fixtureManifestObjects(t *testing.T, input hosted.ExecutionInput) map[string][]byte {
	t.Helper()
	committed := map[string][]byte{}
	hash := strings.Repeat("a", 64)
	norm := manifests.NormalizationAttempt{Agent: "codex", SchemaVersion: manifests.NormalizationAttemptSchema, RunID: input.RunID, NormalizationAttemptID: input.NormalizationAttemptID, Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: "success", Classification: "success", StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000}
	norm.Input = &manifests.NormalizationInput{RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 10, SHA256: hash}, Diff: manifests.LinkedObject{Path: "diff.patch", SizeBytes: 10, SHA256: hash}}
	for _, work := range input.Providers {
		outcome, class := "success", "success"
		if work.ProductOutcome == "native_failed" {
			outcome, class = "failed", "native_failed"
		}
		m := manifests.ProviderAttempt{SchemaVersion: manifests.ProviderAttemptSchema, RunID: input.RunID, ReviewerID: work.ReviewerID, ProviderAttemptID: work.ProviderAttemptID, Provider: work.Provider, Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: hash, RunManifestSizeBytes: 10}, Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: outcome, Classification: class, StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000}
		if outcome == "success" {
			m.NativeOutput = &manifests.RetainedObject{Path: "native-output", SizeBytes: 10, SHA256: hash}
		}
		raw, _ := json.Marshal(m)
		if _, e := manifests.DecodeProviderAttempt(raw); e != nil {
			t.Fatal(e)
		}
		path, _ := artifacts.RunKey(input.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID))
		committed[path] = raw
		entry := manifests.NormalizationProviderInput{ReviewerID: work.ReviewerID, Provider: work.Provider, ProviderAttemptID: work.ProviderAttemptID, AttemptManifest: manifests.LinkedObject{Path: manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID), SizeBytes: 10, SHA256: hash}}
		if outcome == "success" {
			entry.NativeOutput = &manifests.LinkedObject{Path: manifests.ProviderOutputPath(work.Provider, work.ProviderAttemptID), SizeBytes: 10, SHA256: hash}
			entry.Extraction = &manifests.LinkedObject{Path: manifests.ExtractionAttemptPath(work.ReviewerKey(), input.NormalizationAttemptID), SizeBytes: 10, SHA256: hash}
		}
		norm.Input.Providers = append(norm.Input.Providers, entry)
	}
	_, version, _ := normalize.InstructionFor(normalize.OpGroup)
	norm.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: 10, SHA256: hash, Version: version}
	norm.OutputSchema = &manifests.VersionedObject{Path: normalize.SchemaObjectName, SizeBytes: 10, SHA256: hash, Version: normalize.SchemaVersion}
	norm.NormalizedOutput = &manifests.RetainedObject{Path: normalize.OutputFileName, SizeBytes: 10, SHA256: hash}
	norm.CallLog = &manifests.RetainedObject{Path: normalize.CallLogFileName, SizeBytes: 10, SHA256: hash}
	norm.Warnings = &manifests.RetainedObject{Path: manifests.NormalizationWarningsName, SizeBytes: 10, SHA256: hash}
	raw, _ := json.Marshal(norm)
	if _, e := manifests.DecodeNormalizationAttempt(raw); e != nil {
		t.Fatal(e)
	}
	key, _ := artifacts.NormalizationKey(input.RunID, input.NormalizationAttemptID, "manifest.json")
	committed[key] = raw
	return committed
}
