package reviewstatus

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

// releasedNormalized writes a successful aggregate normalization record as
// released v5/v6 deployments committed it: extraction ran inside that one
// task, so no per-reviewer extraction records or Extract states exist.
func (h *harness) releasedNormalized(schema string) {
	sha := strings.Repeat("a", 64)
	retained := func(path string) *manifests.RetainedObject {
		return &manifests.RetainedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	linked := func(path string) manifests.LinkedObject {
		return manifests.LinkedObject{Path: path, SizeBytes: 1, SHA256: sha}
	}
	instruction := "normalization-instruction.v6"
	if schema == "normalization-attempt-manifest.v5" {
		instruction = "normalization-instruction.v5"
	}
	modelInput := linked(normalize.ModelInputFileName)
	m := manifests.NormalizationAttempt{SchemaVersion: schema, RunID: runID, NormalizationAttemptID: normID, Model: "test", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:01:00Z", ElapsedMS: 60000,
		NormalizedOutput: retained(normalize.OutputFileName), ModelInput: retained(normalize.ModelInputFileName), CallLog: retained(normalize.CallLogFileName), RawModelOutputSHA256: sha,
		Instruction:  &manifests.VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: sha, Version: instruction},
		OutputSchema: &manifests.VersionedObject{Path: normalize.SchemaObjectName, SizeBytes: 1, SHA256: sha, Version: "normalized-review.v3"},
		Input: &manifests.NormalizationInput{RunManifest: linked("run-manifest.json"), Diff: linked("diff.patch"), ModelInput: &modelInput, Providers: []manifests.NormalizationProviderInput{
			{Provider: "codex", ProviderAttemptID: h.input.Providers[0].ProviderAttemptID, AttemptManifest: linked(manifests.ProviderAttemptPath("codex", h.input.Providers[0].ProviderAttemptID))}}}}
	if schema == "normalization-attempt-manifest.v5" {
		m.DraftOutput = retained(normalize.DraftOutputFileName)
	}
	if _, err := manifests.DecodeNormalizationAttempt(mustJSON(h.t, m)); err != nil {
		h.t.Fatalf("fixture is not a valid released %s record: %v", schema, err)
	}
	h.put(manifests.NormalizationAttemptPath(normID), m)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	h := &harness{objects: map[string][]byte{}}
	h.put("x", v)
	return h.objects["x"]
}

func finishedRun(h *harness) {
	h.prepared()
	h.provider(0, "success")
	h.provider(1, "success")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
}

func TestReleasedAggregateRunsAreNotHeldToPerReviewerExtraction(t *testing.T) {
	for _, schema := range []string{"normalization-attempt-manifest.v5", "normalization-attempt-manifest.v6"} {
		t.Run(schema, func(t *testing.T) {
			h := newHarness(t)
			finishedRun(h)
			h.releasedNormalized(schema)
			c := h.report(t)
			if c.Conclusion != "success" || strings.Contains(c.Output.Summary, "extraction:") || !strings.Contains(c.Output.Summary, "**Publication and history:** finished successfully") {
				t.Fatalf("released run re-reported as failed:\n%+v", c)
			}
		})
	}
}

func TestCurrentRunsStillRequireExtraction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*harness)
	}{
		{"v7 success without extraction", func(h *harness) { h.normalized("success") }},
		{"no normalization record", func(*harness) {}},
		// Only a verified released record exempts extraction; an invalid
		// record claiming to be released does not.
		{"corrupt record labelled v6", func(h *harness) {
			h.objects[manifests.NormalizationAttemptPath(normID)] = []byte(`{"schema_version":"normalization-attempt-manifest.v6"}`)
		}},
		{"released record of another attempt", func(h *harness) {
			h.releasedNormalized("normalization-attempt-manifest.v6")
			raw := h.objects[manifests.NormalizationAttemptPath(normID)]
			h.objects[manifests.NormalizationAttemptPath(normID)] = []byte(strings.Replace(string(raw), runID, "otherrun00000001", 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			finishedRun(h)
			tc.setup(h)
			c := h.report(t)
			if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**codex extraction:** failed to record a completion outcome") {
				t.Fatalf("missing extraction was hidden:\n%+v", c)
			}
		})
	}
}
