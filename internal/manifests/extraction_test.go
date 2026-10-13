package manifests

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func validExtraction() ExtractionAttempt {
	sum := strings.Repeat("a", 64)
	return ExtractionAttempt{
		SchemaVersion: ExtractionAttemptSchema, RunID: "abcdefghijklmnop", ReviewerID: "claude-medium", Provider: reviewer.Claude,
		ProviderAttemptID: "claudeattempt001", NormalizationAttemptID: "normattempt00001",
		Input: &ExtractionInput{
			RunManifest:     LinkedObject{Path: "run-manifest.json", SizeBytes: 10, SHA256: sum},
			ProviderAttempt: LinkedObject{Path: ProviderAttemptPath(reviewer.Claude, "claudeattempt001"), SizeBytes: 10, SHA256: sum},
			Source:          LinkedObject{Path: ProviderOutputPath(reviewer.Claude, "claudeattempt001"), SizeBytes: 10, SHA256: sum},
		},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: "2026-09-22T12:00:00Z", CompletedAt: "2026-09-22T12:01:00Z", ElapsedMS: 60000,
		Instruction:       &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: sum, Version: normalize.ExtractionInstructionVersion},
		ExtractionOutput:  &RetainedObject{Path: ExtractionOutputName, SizeBytes: 4, SHA256: sum},
		CallLog:           &RetainedObject{Path: ExtractionCallLogName, SizeBytes: 4, SHA256: sum},
		ExecutionEvidence: &reviewer.EvidenceReference{Path: "extraction/claude-medium/normattempt00001/evidence/call-01/index.json", SizeBytes: 4, SHA256: sum, Complete: true},
	}
}

func TestExtractionManifestRequiresCompleteVerifiedLinkage(t *testing.T) {
	encode := func(m ExtractionAttempt) []byte { raw, _ := json.Marshal(m); return raw }
	if _, err := DecodeExtractionAttempt(encode(validExtraction())); err != nil {
		t.Fatalf("valid success rejected: %v", err)
	}
	for _, version := range []string{"source-extraction.v6", "source-extraction.v7", "source-extraction.v8"} {
		retained := validExtraction()
		retained.Instruction.Version = version
		if _, err := DecodeExtractionAttempt(encode(retained)); err != nil {
			t.Fatalf("retained %s instruction rejected: %v", version, err)
		}
	}
	for _, tc := range []struct {
		name string
		mut  func(*ExtractionAttempt)
	}{
		{"success without extraction output", func(m *ExtractionAttempt) { m.ExtractionOutput = nil }},
		{"success without call log", func(m *ExtractionAttempt) { m.CallLog = nil }},
		{"success without evidence", func(m *ExtractionAttempt) { m.ExecutionEvidence = nil }},
		{"success without input", func(m *ExtractionAttempt) { m.Input = nil }},
		{"success without instruction", func(m *ExtractionAttempt) { m.Instruction = nil }},
		{"stale instruction version", func(m *ExtractionAttempt) { m.Instruction.Version = "source-extraction.v4" }},
		{"source from another attempt", func(m *ExtractionAttempt) {
			m.Input.Source.Path = ProviderOutputPath(reviewer.Claude, "otherattempt0001")
		}},
		{"empty source", func(m *ExtractionAttempt) { m.Input.Source.SizeBytes = 0 }},
		{"evidence in provider prefix", func(m *ExtractionAttempt) {
			m.ExecutionEvidence.Path = "providers/claude/review/claudeattempt001/evidence/native/index.json"
		}},
		{"evidence of another reviewer", func(m *ExtractionAttempt) {
			m.ExecutionEvidence.Path = "extraction/claude/normattempt00001/evidence/call-01/index.json"
		}},
		{"invalid reviewer instance", func(m *ExtractionAttempt) { m.ReviewerID = "Claude Medium" }},
		{"failed output retained", func(m *ExtractionAttempt) { m.Outcome, m.Classification = "failed", string(reviewer.InvalidOutput) }},
		{"credential rejection without digest", func(m *ExtractionAttempt) {
			m.Outcome, m.Classification, m.ExtractionOutput = "failed", string(reviewer.CredentialDetected), nil
		}},
		{"model without reasoning", func(m *ExtractionAttempt) { m.Reasoning = "" }},
		{"orchestration without evidence", func(m *ExtractionAttempt) {
			m.Outcome, m.Classification, m.ExtractionOutput, m.RecordedBy = "failed", string(reviewer.LaunchFailed), nil, "orchestration"
		}},
		{"unknown field", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validExtraction()
			in, ev, instr := *m.Input, *m.ExecutionEvidence, *m.Instruction
			m.Input, m.ExecutionEvidence, m.Instruction = &in, &ev, &instr
			raw := encode(m)
			if tc.mut == nil {
				raw = []byte(strings.Replace(string(raw), "{", `{"finding_count":2,`, 1))
			} else {
				tc.mut(&m)
				raw = encode(m)
			}
			if _, err := DecodeExtractionAttempt(raw); err == nil {
				t.Fatal("invalid extraction manifest accepted")
			}
		})
	}
	// A failure before verification carries no input or model but stays decodable.
	early := validExtraction()
	early.Input, early.Model, early.Reasoning, early.Instruction, early.ExtractionOutput, early.CallLog, early.ExecutionEvidence = nil, "", "", nil, nil, nil, nil
	early.Outcome, early.Classification = "failed", string(ClassificationArtifactTransfer)
	if _, err := DecodeExtractionAttempt(encode(early)); err != nil {
		t.Fatalf("early failure rejected: %v", err)
	}
}

func TestExtractionLaunchEvidenceLinkage(t *testing.T) {
	m := validExtraction()
	m.Outcome, m.Classification, m.RecordedBy = "failed", string(reviewer.LaunchFailed), "orchestration"
	m.Instruction, m.ExtractionOutput, m.CallLog, m.ExecutionEvidence = nil, nil, nil, nil
	m.LaunchEvidence = &LinkedObject{Path: ExtractionPath(m.ReviewerKey(), m.NormalizationAttemptID, ExtractionLaunchEvidenceName), SizeBytes: 10, SHA256: strings.Repeat("b", 64)}
	raw, _ := json.Marshal(m)
	if _, err := DecodeExtractionAttempt(raw); err != nil {
		t.Fatalf("orchestration failure rejected: %v", err)
	}
	evidence := ExtractionLaunchEvidence{
		SchemaVersion: ExtractionLaunchEvidenceSchema, RecordedAt: "2026-09-22T12:00:00Z", RunID: m.RunID, ReviewerID: m.ReviewerID,
		Provider: m.Provider, ProviderAttemptID: m.ProviderAttemptID, NormalizationAttemptID: m.NormalizationAttemptID,
		ExecutionARN: "arn:aws:states:us-east-1:1:execution:x:y", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
	}
	raw, _ = json.Marshal(evidence)
	if err := VerifyExtractionLaunchEvidence(raw, m); err != nil {
		t.Fatalf("linked evidence rejected: %v", err)
	}
	evidence.ReviewerID = "claude-high"
	raw, _ = json.Marshal(evidence)
	if err := VerifyExtractionLaunchEvidence(raw, m); err == nil {
		t.Fatal("evidence of another reviewer instance accepted")
	}
	evidence.ReviewerID, evidence.CauseWithheld = m.ReviewerID, true
	raw, _ = json.Marshal(evidence)
	if err := VerifyExtractionLaunchEvidence(raw, m); err == nil {
		t.Fatal("withheld cause with retained text accepted")
	}
}

func TestFidelityWarningsKeepVerifiableIdentities(t *testing.T) {
	doc := FidelityWarnings{SchemaVersion: FidelityWarningsSchema, RunID: "abcdefghijklmnop", NormalizationAttemptID: "normattempt00001", Warnings: []FidelityWarningRecord{{
		FindingID: "claude-medium-entry-2", ReviewerID: "claude-medium", Provider: reviewer.Claude, ProviderAttemptID: "claudeattempt001",
		Extraction:          LinkedObject{Path: ExtractionAttemptPath("claude-medium", "normattempt00001"), SizeBytes: 10, SHA256: strings.Repeat("c", 64)},
		GroupRepresentative: "codex-entry-1", Selected: false, Reason: "drops the stated precondition",
	}}}
	raw, _ := json.Marshal(doc)
	if _, err := DecodeFidelityWarnings(raw); err != nil {
		t.Fatalf("valid warnings rejected: %v", err)
	}
	for name, mut := range map[string]func(*FidelityWarnings){
		"selected mismatch": func(d *FidelityWarnings) { d.Warnings[0].Selected = true },
		"empty reason":      func(d *FidelityWarnings) { d.Warnings[0].Reason = " " },
		"foreign extraction": func(d *FidelityWarnings) {
			d.Warnings[0].Extraction.Path = ExtractionAttemptPath("codex", "normattempt00001")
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

func TestNormalizationV7LinksExtractionsOfSuccessfulSources(t *testing.T) {
	sum := strings.Repeat("d", 64)
	m := NormalizationAttempt{
		SchemaVersion: NormalizationAttemptSchema, RunID: "abcdefghijklmnop", NormalizationAttemptID: "normattempt00001",
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: "2026-09-22T12:00:00Z", CompletedAt: "2026-09-22T12:01:00Z", ElapsedMS: 1,
		Instruction:      &VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: sum, Version: normalize.GroupingInstructionVersion},
		OutputSchema:     &VersionedObject{Path: "output-schema", SizeBytes: 1, SHA256: sum, Version: normalize.SchemaVersion},
		NormalizedOutput: &RetainedObject{Path: "normalized-output", SizeBytes: 1, SHA256: sum},
		CallLog:          &RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: sum},
		Warnings:         &RetainedObject{Path: "warnings", SizeBytes: 1, SHA256: sum},
		Input: &NormalizationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 1, SHA256: sum},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 1, SHA256: sum},
			Providers: []NormalizationProviderInput{{
				ReviewerID: "claude-medium", Provider: reviewer.Claude, ProviderAttemptID: "claudeattempt001",
				AttemptManifest: LinkedObject{Path: ProviderAttemptPath(reviewer.Claude, "claudeattempt001"), SizeBytes: 1, SHA256: sum},
				NativeOutput:    &LinkedObject{Path: ProviderOutputPath(reviewer.Claude, "claudeattempt001"), SizeBytes: 1, SHA256: sum},
				Extraction:      &LinkedObject{Path: ExtractionAttemptPath("claude-medium", "normattempt00001"), SizeBytes: 1, SHA256: sum},
			}},
		},
	}
	raw, _ := json.Marshal(m)
	if _, err := DecodeNormalizationAttempt(raw); err != nil {
		t.Fatalf("valid v7 rejected: %v", err)
	}
	for _, version := range []string{"duplicate-selection.v4", "duplicate-selection.v5", "duplicate-selection.v6", "duplicate-selection.v7"} {
		retained := m
		instruction := *m.Instruction
		instruction.Version = version
		retained.Instruction = &instruction
		raw, _ = json.Marshal(retained)
		if _, err := DecodeNormalizationAttempt(raw); err != nil {
			t.Fatalf("retained %s grouping instruction rejected: %v", version, err)
		}
	}
	for name, mut := range map[string]func(*NormalizationAttempt){
		"successful source without extraction": func(m *NormalizationAttempt) { m.Input.Providers[0].Extraction = nil },
		"extraction of another attempt": func(m *NormalizationAttempt) {
			m.Input.Providers[0].Extraction.Path = ExtractionAttemptPath("claude-medium", "othernorm0000001")
		},
		"success without warnings": func(m *NormalizationAttempt) { m.Warnings = nil },
		"obsolete composed input": func(m *NormalizationAttempt) {
			m.ModelInput = &RetainedObject{Path: "model-input", SizeBytes: 1, SHA256: sum}
		},
		"aggregate instruction":    func(m *NormalizationAttempt) { m.Instruction.Version = "normalization-instruction.v6" },
		"failed source extraction": func(m *NormalizationAttempt) { m.Input.Providers[0].NativeOutput = nil },
		"failed with warnings kept": func(m *NormalizationAttempt) {
			m.Outcome, m.Classification, m.NormalizedOutput = "failed", "invalid_output", nil
			m.Warnings = &RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: sum}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var bad NormalizationAttempt
			raw, _ := json.Marshal(m)
			_ = json.Unmarshal(raw, &bad)
			mut(&bad)
			raw, _ = json.Marshal(bad)
			if _, err := DecodeNormalizationAttempt(raw); err == nil {
				t.Fatal("invalid v7 manifest accepted")
			}
		})
	}
}
