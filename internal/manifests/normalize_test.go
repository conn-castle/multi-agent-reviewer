package manifests

import (
	"bytes"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func validNormalization() NormalizationAttempt {
	sum := strings.Repeat("a", 64)
	return NormalizationAttempt{Agent: "codex",
		SchemaVersion: NormalizationAttemptSchema, RunID: "abcdefghijklmnop", ReviewerID: "claude-medium", Provider: reviewer.Claude,
		ProviderAttemptID: "claudeattempt001", ConsolidationAttemptID: "normattempt00001",
		Input: &NormalizationInput{
			RunManifest:     LinkedObject{Path: "run-manifest.json", SizeBytes: 10, SHA256: sum},
			ProviderAttempt: LinkedObject{Path: ReviewResultPath(reviewer.Claude, "claude-medium", "claudeattempt001"), SizeBytes: 10, SHA256: sum},
			Source:          LinkedObject{Path: ReviewResultPath(reviewer.Claude, "claude-medium", "claudeattempt001"), SizeBytes: 10, SHA256: sum},
		},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: "2026-09-22T12:00:00Z", CompletedAt: "2026-09-22T12:01:00Z", ElapsedMS: 60000,
		Instruction:         &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: sum, Version: findings.NormalizationInstructionVersion},
		NormalizationOutput: &RetainedObject{Path: NormalizationOutputName, SizeBytes: 4, SHA256: sum},
		CallLog:             &RetainedObject{Path: NormalizationCallLogName, SizeBytes: 4, SHA256: sum},
		ExecutionEvidence:   &reviewer.EvidenceReference{Path: NormalizeResultPath("claude-medium", "normattempt00001"), Complete: true},
	}
}

func TestNormalizationManifestRequiresCompleteVerifiedLinkage(t *testing.T) {
	encode := func(m NormalizationAttempt) []byte { raw, _ := json.Marshal(m); return raw }
	if _, err := readNormalizeManifestFixture(t, encode(validNormalization())); err != nil {
		t.Fatalf("valid success rejected: %v", err)
	}
	for _, tc := range []struct {
		name string
		mut  func(*NormalizationAttempt)
	}{
		{"success without normalization output", func(m *NormalizationAttempt) { m.NormalizationOutput = nil }},
		{"success without call log", func(m *NormalizationAttempt) { m.CallLog = nil }},
		{"success without evidence", func(m *NormalizationAttempt) { m.ExecutionEvidence = nil }},
		{"success without input", func(m *NormalizationAttempt) { m.Input = nil }},
		{"success without instruction", func(m *NormalizationAttempt) { m.Instruction = nil }},
		{"stale instruction version", func(m *NormalizationAttempt) { m.Instruction.Version = "source-extraction.v4" }},
		{"source from another attempt", func(m *NormalizationAttempt) {
			m.Input.Source.Path = ReviewResultPath(reviewer.Claude, "claude-medium", "otherattempt0001")
		}},
		{"empty source", func(m *NormalizationAttempt) { m.Input.Source.SizeBytes = 0 }},
		{"evidence in provider prefix", func(m *NormalizationAttempt) {
			m.ExecutionEvidence.Path = ReviewResultPath(reviewer.Claude, "claude-medium", "claudeattempt001")
		}},
		{"evidence of another reviewer", func(m *NormalizationAttempt) {
			m.ExecutionEvidence.Path = NormalizeResultPath("claude", "normattempt00001")
		}},
		{"invalid reviewer instance", func(m *NormalizationAttempt) { m.ReviewerID = "Claude Medium" }},
		{"failed output retained", func(m *NormalizationAttempt) { m.Outcome, m.Classification = "failed", string(reviewer.InvalidOutput) }},
		{"credential rejection without digest", func(m *NormalizationAttempt) {
			m.Outcome, m.Classification, m.NormalizationOutput = "failed", string(reviewer.CredentialDetected), nil
		}},
		{"model without reasoning", func(m *NormalizationAttempt) { m.Reasoning = "" }},
		{"orchestration without evidence", func(m *NormalizationAttempt) {
			m.Outcome, m.Classification, m.NormalizationOutput, m.RecordedBy = "failed", string(reviewer.LaunchFailed), nil, "orchestration"
		}},
		{"unknown field", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validNormalization()
			in, ev, instr := *m.Input, *m.ExecutionEvidence, *m.Instruction
			m.Input, m.ExecutionEvidence, m.Instruction = &in, &ev, &instr
			raw := encode(m)
			if tc.mut == nil {
				raw = []byte(strings.Replace(string(raw), "{", `{"finding_count":2,`, 1))
			} else {
				tc.mut(&m)
				raw = encode(m)
			}
			if _, err := readNormalizeManifestFixture(t, raw); err == nil {
				t.Fatal("invalid Normalize manifest accepted")
			}
		})
	}
	// A failure before verification carries no input or model but stays decodable.
	early := validNormalization()
	early.Input, early.Model, early.Reasoning, early.Instruction, early.NormalizationOutput, early.CallLog, early.ExecutionEvidence = nil, "", "", nil, nil, nil, nil
	early.Outcome, early.Classification = "failed", string(ClassificationArtifactTransfer)
	if _, err := readNormalizeManifestFixture(t, encode(early)); err != nil {
		t.Fatalf("early failure rejected: %v", err)
	}
}

func TestNormalizationLaunchEvidenceLinkage(t *testing.T) {
	m := validNormalization()
	m.Outcome, m.Classification, m.RecordedBy = "failed", string(reviewer.LaunchFailed), "orchestration"
	m.Instruction, m.NormalizationOutput, m.CallLog, m.ExecutionEvidence = nil, nil, nil, nil
	m.LaunchEvidence = &LinkedObject{Path: NormalizePrefix(m.ReviewerKey(), m.ConsolidationAttemptID) + "/" + NormalizationLaunchEvidenceName, SizeBytes: 10, SHA256: strings.Repeat("b", 64)}
	raw, _ := json.Marshal(m)
	if _, err := readNormalizeManifestFixture(t, raw); err != nil {
		t.Fatalf("orchestration failure rejected: %v", err)
	}
	evidence := NormalizationLaunchEvidence{
		SchemaVersion: NormalizationLaunchEvidenceSchema, RecordedAt: "2026-09-22T12:00:00Z", RunID: m.RunID, ReviewerID: m.ReviewerID,
		Provider: m.Provider, ProviderAttemptID: m.ProviderAttemptID, ConsolidationAttemptID: m.ConsolidationAttemptID,
		ExecutionARN: "arn:aws:states:us-east-1:1:execution:x:y", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
	}
	raw, _ = json.Marshal(evidence)
	if err := VerifyNormalizationLaunchEvidence(raw, m); err != nil {
		t.Fatalf("linked evidence rejected: %v", err)
	}
	evidence.ReviewerID = "claude-high"
	raw, _ = json.Marshal(evidence)
	if err := VerifyNormalizationLaunchEvidence(raw, m); err == nil {
		t.Fatal("evidence of another reviewer instance accepted")
	}
	evidence.ReviewerID, evidence.CauseWithheld = m.ReviewerID, true
	raw, _ = json.Marshal(evidence)
	if err := VerifyNormalizationLaunchEvidence(raw, m); err == nil {
		t.Fatal("withheld cause with retained text accepted")
	}
}

func TestFidelityWarningsKeepVerifiableIdentities(t *testing.T) {
	doc := FidelityWarnings{SchemaVersion: FidelityWarningsSchema, RunID: "abcdefghijklmnop", ConsolidationAttemptID: "normattempt00001", Warnings: []FidelityWarningRecord{{
		FindingID: "claude-medium-entry-2", ReviewerID: "claude-medium", Provider: reviewer.Claude, ProviderAttemptID: "claudeattempt001",
		Normalization:       LinkedObject{Path: NormalizeResultPath("claude-medium", "normattempt00001"), SizeBytes: 10, SHA256: strings.Repeat("c", 64)},
		GroupRepresentative: "codex-entry-1", Selected: false, Reason: "drops the stated precondition",
	}}}
	raw, _ := json.Marshal(doc)
	if _, err := DecodeFidelityWarnings(raw); err != nil {
		t.Fatalf("valid warnings rejected: %v", err)
	}
	for name, mut := range map[string]func(*FidelityWarnings){
		"selected mismatch": func(d *FidelityWarnings) { d.Warnings[0].Selected = true },
		"empty reason":      func(d *FidelityWarnings) { d.Warnings[0].Reason = " " },
		"foreign normalization result": func(d *FidelityWarnings) {
			d.Warnings[0].Normalization.Path = NormalizeResultPath("codex", "normattempt00001")
		},
		"missing warnings":    func(d *FidelityWarnings) { d.Warnings = nil },
		"credential reason":   func(d *FidelityWarnings) { d.Warnings[0].Reason = "ghp_" + strings.Repeat("A", 36) },
		"missing group ident": func(d *FidelityWarnings) { d.Warnings[0].GroupRepresentative = "" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := doc
			bad.Warnings = append([]FidelityWarningRecord(nil), doc.Warnings...)
			mut(&bad)
			raw, _ := json.Marshal(bad)
			if _, err := DecodeFidelityWarnings(raw); err == nil {
				t.Fatal("invalid warnings accepted")
			}
		})
	}
}

func TestConsolidationV7LinksNormalizationsOfSuccessfulSources(t *testing.T) {
	sum := strings.Repeat("d", 64)
	m := ConsolidationAttempt{Agent: "codex",
		SchemaVersion: ConsolidationAttemptSchema, RunID: "abcdefghijklmnop", ConsolidationAttemptID: "normattempt00001",
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: "2026-09-22T12:00:00Z", CompletedAt: "2026-09-22T12:01:00Z", ElapsedMS: 1,
		Instruction:        &VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: sum, Version: findings.ConsolidationInstructionVersion},
		OutputSchema:       &VersionedObject{Path: "output-schema", SizeBytes: 1, SHA256: sum, Version: findings.SchemaVersion},
		ConsolidatedOutput: &RetainedObject{Path: "normalized-output", SizeBytes: 1, SHA256: sum},
		CallLog:            &RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: sum},
		Warnings:           &RetainedObject{Path: "warnings", SizeBytes: 1, SHA256: sum},
		Input: &ConsolidationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 1, SHA256: sum},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 1, SHA256: sum},
			Providers: []ConsolidationProviderInput{{
				ReviewerID: "claude-medium", Provider: reviewer.Claude, ProviderAttemptID: "claudeattempt001",
				AttemptManifest: LinkedObject{Path: ReviewResultPath(reviewer.Claude, "claude-medium", "claudeattempt001"), SizeBytes: 1, SHA256: sum},
				NativeOutput:    &LinkedObject{Path: ReviewResultPath(reviewer.Claude, "claude-medium", "claudeattempt001"), SizeBytes: 1, SHA256: sum},
				Normalization:   &LinkedObject{Path: NormalizeResultPath("claude-medium", "normattempt00001"), SizeBytes: 1, SHA256: sum},
			}},
		},
	}
	raw, _ := json.Marshal(m)
	if _, err := readConsolidationManifestFixture(t, raw); err != nil {
		t.Fatalf("valid v7 rejected: %v", err)
	}
	for name, mut := range map[string]func(*ConsolidationAttempt){
		"successful source without normalization": func(m *ConsolidationAttempt) { m.Input.Providers[0].Normalization = nil },
		"normalization of another attempt": func(m *ConsolidationAttempt) {
			m.Input.Providers[0].Normalization.Path = NormalizeResultPath("claude-medium", "othernorm0000001")
		},
		"success without warnings": func(m *ConsolidationAttempt) { m.Warnings = nil },

		"aggregate instruction":       func(m *ConsolidationAttempt) { m.Instruction.Version = "normalization-instruction.v6" },
		"failed source normalization": func(m *ConsolidationAttempt) { m.Input.Providers[0].NativeOutput = nil },
		"failed with warnings kept": func(m *ConsolidationAttempt) {
			m.Outcome, m.Classification, m.ConsolidatedOutput = "failed", "invalid_output", nil
			m.Warnings = &RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: sum}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var bad ConsolidationAttempt
			raw, _ := json.Marshal(m)
			_ = json.Unmarshal(raw, &bad)
			mut(&bad)
			raw, _ = json.Marshal(bad)
			if _, err := readConsolidationManifestFixture(t, raw); err == nil {
				t.Fatal("invalid v7 manifest accepted")
			}
		})
	}
}

func readNormalizeManifestFixture(t *testing.T, raw []byte) (NormalizationAttempt, error) {
	t.Helper()
	return ReadNormalizeManifest(bytes.NewReader(testevidence.ManifestPrefix(t, NormalizeResultSchema, json.RawMessage(raw))))
}
