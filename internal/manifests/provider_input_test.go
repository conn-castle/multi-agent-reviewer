package manifests

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestProviderInputIdentityMatchesSchemaAndStrictDecoder(t *testing.T) {
	path, err := filepath.Abs("../../schemas/provider-attempt-manifest.v3.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.NewCompiler().Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ProviderAttempt)
		valid  bool
	}{
		{"failed before input", func(m *ProviderAttempt) {}, true},
		{"failed with verified input", func(m *ProviderAttempt) {
			m.Input.RunManifestSHA256 = strings.Repeat("a", 64)
			m.Input.RunManifestSizeBytes = 12
		}, true},
		{"digest without size", func(m *ProviderAttempt) { m.Input.RunManifestSHA256 = strings.Repeat("a", 64) }, false},
		{"size without digest", func(m *ProviderAttempt) { m.Input.RunManifestSizeBytes = 12 }, false},
		{"negative size", func(m *ProviderAttempt) { m.Input.RunManifestSizeBytes = -1 }, false},
		{"missing path", func(m *ProviderAttempt) { m.Input.RunManifestPath = "" }, false},
		{"wrong path", func(m *ProviderAttempt) { m.Input.RunManifestPath = "other.json" }, false},
		{"orchestration without verified input", func(m *ProviderAttempt) {
			m.RecordedBy, m.Classification = "orchestration", "launch_failed"
			m.LaunchEvidence = &LinkedObject{Path: "review/codex/codex/codexattempt0001/evidence/launch/1.json", SizeBytes: 12, SHA256: strings.Repeat("b", 64)}
		}, false},
		{"success without input", func(m *ProviderAttempt) {
			m.Outcome, m.Classification = "success", "success"
			m.NativeOutput = &RetainedObject{SHA256: strings.Repeat("b", 64), SizeBytes: 12}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ProviderAttempt{CheckoutIntegrity: "unknown", SchemaVersion: ProviderAttemptSchema, RunID: "abcdefghijklmnop", Provider: "codex", ProviderAttemptID: "codexattempt0001", Input: InputIdentity{RunManifestPath: "run-manifest.json"}, Model: "model", Reasoning: "high", Outcome: "failed", Classification: "artifact_transfer_failed", StartedAt: "2026-09-18T12:00:00Z", CompletedAt: "2026-09-18T12:00:01Z", ElapsedMS: 1000}
			tc.change(&m)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			_, decodeErr := readProviderManifestFixture(t, raw)
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				t.Fatal(err)
			}
			schemaErr := schema.Validate(value)
			if (decodeErr == nil) != tc.valid || (schemaErr == nil) != tc.valid {
				t.Fatalf("valid=%v decoder=%v schema=%v", tc.valid, decodeErr, schemaErr)
			}
		})
	}
}
