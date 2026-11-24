package cloudstage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func TestDeploymentReferenceRejectsTamperedSnapshotBeforeHydration(t *testing.T) {
	ctx := context.Background()
	store := &memStore{objects: map[string][]byte{}}
	snapshot := deployment.Snapshot{
		SchemaVersion: 1, ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
		Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
		Functions: map[string]deployment.Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
		Workflow:  deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	}
	ref, err := deployment.Retain(ctx, store, "mar-dev-bucket", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	// Valid configuration plus an unknown field must be rejected by the schema,
	// rather than silently dropping environment or secret values from provenance.
	snapshotBody, _ := json.Marshal(snapshot)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(snapshotBody, &document); err != nil {
		t.Fatal(err)
	}
	document["environment"] = json.RawMessage(`{"TOKEN":"must-not-be-retained"}`)
	withEnvironment, _ := json.Marshal(document)
	if _, err := deployment.Decode(withEnvironment); err == nil || !strings.Contains(err.Error(), "JSON is invalid") {
		t.Fatalf("unlisted deployment field accepted: %v", err)
	}
	input := PrepareRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Repository: "acme/widget", PullNumber: 7, ConsolidationAttemptID: "normalattempt001", Deployment: ref,
		Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "providerattempt1"}},
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := artifacts.RunKey(input.RunID, StoredInputPath)
	store.objects[key] = body
	size, sum := artifacts.HashBytes(body)
	inputRef := &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	loaded, err := loadStoredInput(ctx, store, input.RunID, input.Bucket, inputRef)
	if err != nil || loaded.Deployment == nil || *loaded.Deployment != *ref {
		t.Fatalf("deployment identity not hydrated: %+v %v", loaded.Deployment, err)
	}
	// Alter a valid runtime setting without changing the run's retained identity.
	snapshot.Workflow.ProviderConcurrency = 1
	tampered, _ := json.Marshal(snapshot)
	deploymentKey, _ := deployment.Key(*ref)
	store.objects[deploymentKey] = tampered
	if _, err := loadStoredInput(ctx, store, input.RunID, input.Bucket, inputRef); err == nil || !strings.Contains(err.Error(), "deployment snapshot could not be verified") {
		t.Fatalf("accepted tampered deployment: %v", err)
	}
	delete(store.objects, deploymentKey)
	if _, err := loadStoredInput(ctx, store, input.RunID, input.Bucket, inputRef); err == nil {
		t.Fatal("accepted missing deployment")
	}
}
