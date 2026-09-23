package stage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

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
	extraction := compile(manifests.ExtractionAttemptSchema + ".schema.json")
	normalization := compile(manifests.NormalizationAttemptSchema + ".schema.json")
	warnings := compile(manifests.FidelityWarningsSchema + ".schema.json")
	launch := compile(manifests.ExtractionLaunchEvidenceSchema + ".schema.json")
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

	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse}, nativeFixture{reviewer.Grok, codexReview})
	a := reviewAgent
	a.warn = "entry-2"
	recorded := extract(t, store, ids[0], a)
	zero := extract(t, store, ids[1], a)
	failed := extract(t, store, ids[2], agent{fail: &reviewer.Error{Classification: reviewer.NativeFailed, Phase: "exit", Message: "normalizer exited"}})
	for _, r := range []ExtractionResult{recorded, zero, failed} {
		check(extraction, store.objects[store.key(r.ManifestPath)])
	}
	failedGrouping := group(t, store, ids, a)
	if failedGrouping.Manifest.Outcome != "failed" {
		t.Fatal("grouping succeeded without a recorded extraction")
	}
	check(normalization, store.objects[store.key(manifests.NormalizationAttemptPath(testNorm))])

	published := newMemStore()
	ids = seedRun(t, published, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, ""})
	extract(t, published, ids[0], a)
	if result := group(t, published, ids, a); result.Review == nil {
		t.Fatal(result.Err)
	}
	check(normalization, published.objects[published.key(manifests.NormalizationAttemptPath(testNorm))])
	check(warnings, published.objects[published.key(manifests.NormalizationWarningsPath(testNorm))])

	launched := newMemStore()
	ids = seedRun(t, launched, nativeFixture{reviewer.Codex, codexReview})
	r, err := RecordExtractionLaunchFailure(context.Background(), launched, fixedNow, ExtractionLaunchFailure{
		Identity: ExtractionIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm},
		Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
	})
	if err != nil {
		t.Fatal(err)
	}
	check(extraction, launched.objects[launched.key(r.ManifestPath)])
	check(launch, launched.objects[launched.key(r.Manifest.LaunchEvidence.Path)])
	if !strings.HasPrefix(r.Manifest.LaunchEvidence.Path, "extraction/codex/"+testNorm+"/") {
		t.Fatalf("launch evidence escaped the extraction prefix: %s", r.Manifest.LaunchEvidence.Path)
	}
}
