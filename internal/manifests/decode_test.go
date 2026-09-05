package manifests

import (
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
			m.OutputSchema = &VersionedObject{Path: "schema.json", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v1"}
		}},
		{"invalid raw digest", func(m *NormalizationAttempt) {
			m.RawModelOutputSHA256 = "not-a-digest"
		}},
		{"negative accepted count", func(m *NormalizationAttempt) {
			n := -1
			m.AcceptedInlineCount = &n
		}},
		{"negative relocated count", func(m *NormalizationAttempt) {
			n := -1
			m.RelocatedInlineCount = &n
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
	zero := 0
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
		AcceptedInlineCount:    &zero,
		RelocatedInlineCount:   &zero,
		Instruction:            &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "normalization-instruction.v2"},
		OutputSchema:           &VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v1"},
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
