package manifests

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestDecodeNormalizationAttemptRejectsMalformedOptionalFailureMetadata(t *testing.T) {
	validSHA := strings.Repeat("a", 64)
	base := NormalizationAttempt{
		SchemaVersion:          NormalizationAttemptSchema,
		RunID:                  "abcdefghijklmnop",
		NormalizationAttemptID: "aggregatenorm000",
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "failed",
		Classification:         string(reviewer.InvalidOutput),
		StartedAt:              "2026-09-04T04:00:00Z",
		CompletedAt:            "2026-09-04T04:01:00Z",
		ElapsedMS:              1000,
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeNormalizationAttempt(append(raw, '\n')); err != nil {
		t.Fatalf("valid failed attempt rejected: %v", err)
	}
	legacy := base
	legacy.SchemaVersion = "normalization-attempt-manifest.v5"
	legacy.Instruction = &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "normalization-instruction.v5"}
	legacyRaw, _ := json.Marshal(legacy)
	if _, err := DecodeNormalizationAttempt(legacyRaw); err != nil {
		t.Fatalf("released v5 history became unreadable: %v", err)
	}
	legacy.SchemaVersion = "normalization-attempt-manifest.v4"
	legacyRaw, _ = json.Marshal(legacy)
	if _, err := DecodeNormalizationAttempt(legacyRaw); err == nil {
		t.Fatal("unsupported history silently accepted")
	}

	linked := LinkedObject{Path: "diff.patch", SizeBytes: 4, SHA256: validSHA}
	cases := []struct {
		name string
		mut  func(*NormalizationAttempt)
	}{
		{"invalid input path", func(m *NormalizationAttempt) {
			bad := linked
			bad.Path = "../secret"
			m.Input = &NormalizationInput{
				RunManifest: linked,
				Diff:        bad,
				Providers: []NormalizationProviderInput{{
					Provider:          reviewer.Codex,
					ProviderAttemptID: "codexattempt0001",
					AttemptManifest:   LinkedObject{Path: ProviderAttemptPath(reviewer.Codex, "codexattempt0001"), SizeBytes: 4, SHA256: validSHA},
				}},
			}
		}},
		{"invalid instruction version", func(m *NormalizationAttempt) {
			m.Instruction = &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "other"}
		}},
		{"invalid output schema path", func(m *NormalizationAttempt) {
			m.OutputSchema = &VersionedObject{Path: "schema.json", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v2"}
		}},
		{"invalid raw digest", func(m *NormalizationAttempt) {
			m.RawModelOutputSHA256 = "not-a-digest"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := base
			tc.mut(&manifest)
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeNormalizationAttempt(append(raw, '\n')); err == nil {
				t.Fatal("malformed optional metadata was accepted")
			}
		})
	}
}

func TestDecodeNormalizationAttemptAcceptsReleasedV6FailureMetadata(t *testing.T) {
	validSHA := strings.Repeat("b", 64)
	manifest := NormalizationAttempt{
		SchemaVersion:          "normalization-attempt-manifest.v6",
		RunID:                  "abcdefghijklmnop",
		NormalizationAttemptID: "aggregatenorm000",
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "failed",
		Classification:         string(reviewer.InvalidOutput),
		StartedAt:              "2026-09-04T04:00:00Z",
		CompletedAt:            "2026-09-04T04:01:00Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   validSHA,
		Instruction:            &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "normalization-instruction.v6"},
		OutputSchema:           &VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v3"},
		ModelInput:             &RetainedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
		Input: &NormalizationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 8, SHA256: validSHA},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 8, SHA256: validSHA},
			ModelInput:  &LinkedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
			Providers: []NormalizationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: "codexattempt0001",
				AttemptManifest:   LinkedObject{Path: ProviderAttemptPath(reviewer.Codex, "codexattempt0001"), SizeBytes: 8, SHA256: validSHA},
			}},
		},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeNormalizationAttempt(append(raw, '\n')); err != nil {
		t.Fatalf("released v6 failure metadata rejected: %v", err)
	}
	manifest.SchemaVersion = NormalizationAttemptSchema
	raw, _ = json.Marshal(manifest)
	if _, err := DecodeNormalizationAttempt(raw); err == nil {
		t.Fatal("v7 accepted the obsolete composed model input and aggregate instruction")
	}
}

func TestDecodeProviderAttemptRejectsNegativeUnverifiedEvidenceSize(t *testing.T) {
	base := ProviderAttempt{
		SchemaVersion:     ProviderAttemptSchema,
		RunID:             "abcdefghijklmnop",
		Provider:          reviewer.Codex,
		ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    strings.Repeat("a", 64),
			RunManifestSizeBytes: 1,
		},
		Model:          "gpt-5.6-luna",
		Reasoning:      "low",
		Outcome:        "failed",
		Classification: string(reviewer.InvalidOutput),
		StartedAt:      "2026-09-04T04:00:00Z",
		CompletedAt:    "2026-09-04T04:01:00Z",
		ElapsedMS:      1000,
		ExecutionEvidence: &reviewer.EvidenceReference{
			Path:     strings.TrimSuffix(ProviderAttemptPath(reviewer.Codex, "codexattempt0001"), "manifest.json") + "evidence/native/index.json",
			Complete: false,
			Gap:      "capture incomplete",
		},
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProviderAttempt(append(raw, '\n')); err != nil {
		t.Fatalf("incomplete evidence without a digest rejected: %v", err)
	}
	negative := base
	ev := *base.ExecutionEvidence
	ev.SizeBytes = -1
	negative.ExecutionEvidence = &ev
	raw, err = json.Marshal(negative)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProviderAttempt(append(raw, '\n')); err == nil {
		t.Fatal("negative unverified evidence size was accepted")
	}
}

func TestDecodeProviderAttemptUnicodeLabel(t *testing.T) {
	m := ProviderAttempt{
		SchemaVersion: ProviderAttemptSchema, RunID: "abcdefghijklmnop", Provider: reviewer.Codex, ReviewerID: "codex", ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.NativeFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
	}
	for _, char := range []string{"é", "🧪"} {
		for _, count := range []int{100, 101} {
			m.ReviewerLabel = strings.Repeat(char, count)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeProviderAttempt(raw)
			if count == 100 && (err != nil || got.ReviewerLabel != m.ReviewerLabel) {
				t.Fatalf("valid Unicode label did not round trip: %v", err)
			}
			if count == 101 && err == nil {
				t.Fatal("accepted overlong Unicode label")
			}
		}
	}
}

func TestDecodeProviderAttemptPreservesV1V2Readability(t *testing.T) {
	base := ProviderAttempt{
		SchemaVersion: "provider-attempt-manifest.v2", RunID: "abcdefghijklmnop", Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.NativeFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
	}
	for _, schema := range []string{"provider-attempt-manifest.v1", "provider-attempt-manifest.v2"} {
		m := base
		m.SchemaVersion = schema
		raw, _ := json.Marshal(m)
		if _, err := DecodeProviderAttempt(raw); err != nil {
			t.Fatalf("released %s history became unreadable: %v", schema, err)
		}
		m.RecordedBy = "orchestration"
		m.LaunchEvidence = &LinkedObject{Path: "providers/codex/review/codexattempt0001/evidence/launch/0.json", SizeBytes: 1, SHA256: strings.Repeat("b", 64)}
		raw, _ = json.Marshal(m)
		if _, err := DecodeProviderAttempt(raw); err == nil {
			t.Fatalf("%s accepted launch provenance fields", schema)
		}
	}
}

func TestProviderLaunchEvidencePathAndLinkageAreExact(t *testing.T) {
	manifest := ProviderAttempt{
		SchemaVersion: ProviderAttemptSchema, RunID: "abcdefghijklmnop", Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.LaunchFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
		RecordedBy: "orchestration", LaunchEvidence: &LinkedObject{Path: "providers/codex/review/codexattempt0001/evidence/launch/2.json", SizeBytes: 1, SHA256: strings.Repeat("b", 64)},
	}
	for _, bad := range []string{
		"providers/codex/review/codexattempt0001/evidence/launch/../2.json",
		"providers/codex/review/codexattempt0001/evidence/launch/2.json/extra.json",
		"providers/codex/review/codexattempt0001/evidence/launch/02.json",
		"providers/codex/review/codexattempt0001/evidence/launch/3.json",
	} {
		m := manifest
		copy := *manifest.LaunchEvidence
		copy.Path = bad
		m.LaunchEvidence = &copy
		raw, _ := json.Marshal(m)
		if _, err := DecodeProviderAttempt(raw); err == nil {
			t.Fatalf("unsafe launch path was accepted: %s", bad)
		}
	}
	valid := validLaunchEvidence(t, manifest)
	if err := VerifyProviderLaunchEvidence(valid, manifest); err != nil {
		t.Fatalf("valid evidence linkage rejected: %v", err)
	}
	truncated := []byte(`{"schema_version":"provider-launch-evidence.v1","run_id":"abcdefghijklmnop","provider":"codex","provider_attempt_id":"codexattempt0001","launch_attempt":2}`)
	if err := VerifyProviderLaunchEvidence(truncated, manifest); err == nil {
		t.Fatal("truncated launch evidence was accepted")
	}
	wrong := bytes.Replace(valid, []byte("abcdefghijklmnop"), []byte("wrongrunidentity0"), 1)
	if err := VerifyProviderLaunchEvidence(wrong, manifest); err == nil {
		t.Fatal("wrong-run launch evidence linkage was accepted")
	}
}

func TestLaunchAttemptBoundsMatchSharedContract(t *testing.T) {
	if MaxLaunchAttempt != 2 {
		t.Fatalf("MaxLaunchAttempt=%d want 2", MaxLaunchAttempt)
	}
	for _, name := range []string{"provider-launch-evidence.v1.schema.json", "provider-reconciliation-failure.v1.schema.json", "provider-reconciliation-failure.v2.schema.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties struct {
				LaunchAttempt struct {
					Minimum *int `json:"minimum"`
					Maximum *int `json:"maximum"`
				} `json:"launch_attempt"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		if schema.Properties.LaunchAttempt.Minimum == nil || *schema.Properties.LaunchAttempt.Minimum != 0 || schema.Properties.LaunchAttempt.Maximum == nil || *schema.Properties.LaunchAttempt.Maximum != MaxLaunchAttempt {
			t.Fatalf("%s launch_attempt bounds drifted from MaxLaunchAttempt", name)
		}
	}
}

func validLaunchEvidence(t *testing.T, manifest ProviderAttempt) []byte {
	t.Helper()
	digest := "sha256:" + strings.Repeat("d", 64)
	image := "123456789012.dkr.ecr.us-east-1.amazonaws.com/mar-images@" + digest
	raw, err := json.Marshal(map[string]any{
		"schema_version": LaunchEvidenceSchema, "recorded_at": "2026-09-12T04:00:00Z",
		"run_id": manifest.RunID, "provider": manifest.Provider, "provider_attempt_id": manifest.ProviderAttemptID,
		"launch_attempt": 2, "execution_arn": "arn:aws:states:us-east-1:123456789012:execution:review:run",
		"error": "States.TaskFailed", "original_request_id": "unavailable",
		"expected_cluster":         "arn:aws:ecs:us-east-1:123456789012:cluster/cluster",
		"expected_task_definition": "arn:aws:ecs:us-east-1:123456789012:task-definition/codex:1",
		"expected_execution_role":  "arn:aws:iam::123456789012:role/task-execution",
		"expected_image":           image,
		"task": map[string]any{
			"task_arn":            "arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id",
			"task_definition_arn": "arn:aws:ecs:us-east-1:123456789012:task-definition/codex:1",
			"cluster_arn":         "arn:aws:ecs:us-east-1:123456789012:cluster/cluster",
			"created_at":          "2026-09-12T03:46:09Z", "started_at": "unavailable",
			"stopped_at": "2026-09-12T03:46:42Z", "stop_code": "TaskFailedToStart",
			"stopped_reason": "CannotPullContainerError", "container_image": image,
			"container_last_status": "STOPPED", "container_started_at": "unavailable",
			"container_exit_code": nil, "container_reason": "CannotPullContainerError",
		},
		"ecr_probe": map[string]any{
			"at": "2026-09-12T04:00:00Z", "identity": "unavailable", "latency_ms": 1,
			"status": "found", "request_id": "request-1", "digest": digest,
		},
		"retryable": true, "retry_reason": "pre-start image pull failed and current image state does not prove deterministic absence",
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// provider-reconciliation-failure.v2 is v1 plus a required MAR-authored detail
// and an optional reviewer_id; every other field keeps its v1 definition, so
// readers of either version share one field contract.
func TestReconciliationFailureV2ExtendsV1(t *testing.T) {
	type schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	load := func(name string) schema {
		raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var s schema
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	v1, v2 := load("provider-reconciliation-failure.v1.schema.json"), load("provider-reconciliation-failure.v2.schema.json")
	compact := func(raw json.RawMessage) string {
		var b bytes.Buffer
		if err := json.Compact(&b, raw); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for name, def := range v1.Properties {
		if name == "schema_version" {
			continue
		}
		if name == "provider" {
			var property map[string]any
			if err := json.Unmarshal(def, &property); err != nil {
				t.Fatal(err)
			}
			property["enum"] = append(property["enum"].([]any), "muse")
			def, _ = json.Marshal(property)
		}
		if name == "path" {
			def = bytes.ReplaceAll(def, []byte("|grok)"), []byte("|grok|muse)"))
		}
		if got, ok := v2.Properties[name]; !ok || compact(got) != compact(def) {
			t.Fatalf("v2 %s differs from v1", name)
		}
	}
	if len(v2.Properties) != len(v1.Properties)+2 || v2.Properties["detail"] == nil || v2.Properties["reviewer_id"] == nil {
		t.Fatalf("v2 properties must be v1 plus detail and reviewer_id: %d vs %d", len(v2.Properties), len(v1.Properties))
	}
	want := map[string]bool{"detail": true}
	for _, name := range v1.Required {
		want[name] = true
	}
	got := map[string]bool{}
	for _, name := range v2.Required {
		got[name] = true
	}
	if len(got) != len(want) || len(v2.Required) != len(want) {
		t.Fatalf("v2 required=%v must be v1 required plus detail", v2.Required)
	}
	for name := range want {
		if !got[name] {
			t.Fatalf("v2 does not require %s", name)
		}
	}
}
