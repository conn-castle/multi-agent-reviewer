package manifests

import (
	"bytes"
	"encoding/json"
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
				ModelInput:  LinkedObject{Path: "model-input", SizeBytes: 4, SHA256: validSHA},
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

func TestDecodeNormalizationAttemptAcceptsValidOptionalFailureMetadata(t *testing.T) {
	validSHA := strings.Repeat("b", 64)
	manifest := NormalizationAttempt{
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
		RawModelOutputSHA256:   validSHA,
		Instruction:            &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "normalization-instruction.v6"},
		OutputSchema:           &VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v3"},
		ModelInput:             &RetainedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
		Input: &NormalizationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 8, SHA256: validSHA},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 8, SHA256: validSHA},
			ModelInput:  LinkedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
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
		t.Fatalf("valid optional failure metadata rejected: %v", err)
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
	valid := []byte(`{"schema_version":"provider-launch-evidence.v1","run_id":"abcdefghijklmnop","provider":"codex","provider_attempt_id":"codexattempt0001","launch_attempt":2}`)
	if err := VerifyProviderLaunchEvidence(valid, manifest); err != nil {
		t.Fatalf("valid evidence linkage rejected: %v", err)
	}
	wrong := bytes.Replace(valid, []byte("abcdefghijklmnop"), []byte("wrongrunidentity0"), 1)
	if err := VerifyProviderLaunchEvidence(wrong, manifest); err == nil {
		t.Fatal("wrong-run launch evidence linkage was accepted")
	}
}
