package stage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Every durable document the stage writes must satisfy its published schema,
// so downstream readers in other languages see the same contract.
func TestCommittedDocumentsMatchPublishedSchemas(t *testing.T) {
	compile := func(name string) *jsonschema.Schema {
		t.Helper()
		path, err := filepath.Abs(filepath.Join("..", "..", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		schema, err := jsonschema.NewCompiler().Compile(path)
		if err != nil {
			t.Fatal(err)
		}
		return schema
	}
	normalization := compile(manifests.NormalizationAttemptSchema + ".schema.json")
	consolidation := compile(manifests.ConsolidationAttemptSchema + ".schema.json")
	warnings := compile(manifests.FidelityWarningsSchema + ".schema.json")
	launch := compile(manifests.NormalizationLaunchEvidenceSchema + ".schema.json")
	check := func(schema *jsonschema.Schema, raw []byte) {
		t.Helper()
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); err != nil {
			t.Fatalf("%s violates its schema: %v", raw, err)
		}
	}

	manifestJSON := func(store *memStore, path string) json.RawMessage {
		t.Helper()
		var result map[string]json.RawMessage
		const limit = manifests.MaxFindingsResultBytes
		if err := agentoutput.DecodeGzipJSON(store.objects[store.key(path)], limit, limit, &result); err != nil {
			t.Fatal(err)
		}
		return result["manifest"]
	}
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse}, nativeFixture{reviewer.Grok, codexReview})
	a := reviewAgent
	a.warn = "entry-2"
	recorded := normalize(t, store, ids[0], a)
	zero := normalize(t, store, ids[1], a)
	failed := normalize(t, store, ids[2], agent{fail: &reviewer.Error{Classification: reviewer.NativeFailed, Phase: "exit", Message: "normalizer exited"}})
	for _, r := range []NormalizationResult{recorded, zero, failed} {
		check(normalization, manifestJSON(store, r.ManifestPath))
	}
	failedConsolidation := group(t, store, ids, a)
	if failedConsolidation.Manifest.Outcome != "failed" {
		t.Fatal("Consolidate succeeded without a recorded Normalize")
	}
	check(consolidation, manifestJSON(store, manifests.ConsolidateResultPath(testNorm)))

	published := newMemStore()
	ids = seedRun(t, published, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, ""})
	normalize(t, published, ids[0], a)
	if result := group(t, published, ids, a); result.Review == nil {
		t.Fatal(result.Err)
	}
	check(consolidation, manifestJSON(published, manifests.ConsolidateResultPath(testNorm)))
	check(warnings, storedConsolidateResult(t, published).Warnings)

	launched := newMemStore()
	ids = seedRun(t, launched, nativeFixture{reviewer.Codex, codexReview})
	r, err := RecordNormalizationLaunchFailure(context.Background(), launched, fixedNow, NormalizationLaunchFailure{
		Identity: NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm},
		Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
	})
	if err != nil {
		t.Fatal(err)
	}
	check(normalization, manifestJSON(launched, r.ManifestPath))
	check(launch, launched.objects[launched.key(r.Manifest.LaunchEvidence.Path)])
	if !strings.HasPrefix(r.Manifest.LaunchEvidence.Path, "normalize/codex/"+testNorm+"/") {
		t.Fatalf("launch evidence escaped the Normalize prefix: %s", r.Manifest.LaunchEvidence.Path)
	}
}
