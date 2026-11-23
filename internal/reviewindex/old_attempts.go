package reviewindex

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	providerV1      = "provider-attempt-manifest.v1"
	providerV2      = "provider-attempt-manifest.v2"
	normalizationV5 = "normalization-attempt-manifest.v5"
	normalizationV6 = "normalization-attempt-manifest.v6"
)

func decodeProviderAttempt(body []byte, raw map[string]json.RawMessage) (manifests.ProviderAttempt, string) {
	if m, err := manifests.DecodeProviderAttempt(body); err == nil {
		return m, version(body, "schema_version", manifests.ProviderAttemptSchema)
	}
	v1 := version(body, "schema_version", providerV1) == ""
	if !v1 && version(body, "schema_version", providerV2) != "" {
		return manifests.ProviderAttempt{}, firstText(version(body, "schema_version", manifests.ProviderAttemptSchema), invalid)
	}
	var m manifests.ProviderAttempt
	if hasMember(raw, "reviewer_id", "reviewer_label", "review_intensity", "recorded_by", "launch_evidence") ||
		v1 && hasMember(raw, "failure", "execution_evidence") || manifests.DecodeJSON(body, &m) != nil ||
		!validOldProvider(m) {
		return m, invalid
	}
	if e := m.ExecutionEvidence; e != nil {
		want := strings.TrimSuffix(manifests.ProviderAttemptPath(m.Provider, m.ProviderAttemptID), "/manifest.json") + "/evidence/native/index.json"
		if e.Path != want || e.SizeBytes < 0 || e.SHA256 != "" && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1) ||
			e.Complete && (e.SHA256 == "" || e.Gap != "") || !e.Complete && e.Gap == "" ||
			!present(fields(raw["execution_evidence"]), "complete") || containsNUL(e.Gap) {
			return m, invalid
		}
	}
	return m, ""
}

func validOldProvider(m manifests.ProviderAttempt) bool {
	if !historicalNativeProvider(m.Provider) || !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) ||
		m.Input.RunManifestPath != "run-manifest.json" || m.Input.RunManifestSizeBytes < 1 || !artifacts.ValidSHA256(m.Input.RunManifestSHA256) ||
		strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.Reasoning) == "" || !safeFailure(m.Failure) ||
		!validAttempt(m.Outcome, m.Classification, m.StartedAt, m.CompletedAt, m.ElapsedMS) {
		return false
	}
	switch m.CheckoutIntegrity {
	case "", "clean", "mutated", "unknown":
	default:
		return false
	}
	if m.Outcome == "success" {
		return m.NativeOutput != nil && validRetained(m.NativeOutput, "native-output") && m.DiscardedNativeOutput == nil
	}
	return m.NativeOutput == nil && validDiscard(m.Classification, m.DiscardedNativeOutput)
}

func decodeExtractionAttempt(body []byte, raw map[string]json.RawMessage) (manifests.ExtractionAttempt, bool, string) {
	if m, err := manifests.DecodeExtractionAttempt(body); err == nil {
		return m, false, version(body, "schema_version", manifests.ExtractionAttemptSchema)
	}
	if reason := version(body, "schema_version", manifests.ExtractionAttemptSchema); reason != "" {
		return manifests.ExtractionAttempt{}, false, reason
	}
	var m manifests.ExtractionAttempt
	// Older writers recorded a model with every selection or instruction, and
	// an agent only alongside instruction v8. Anything else is the current shape.
	if manifests.DecodeJSON(body, &m) != nil || m.Model == "" {
		return m, false, invalid
	}
	withoutAgent := !hasMember(raw, "agent")
	if m.Instruction == nil {
		if !withoutAgent {
			return m, false, invalid
		}
	} else if !oldExtractionInstruction(m.Instruction.Version) ||
		!withoutAgent && (m.Instruction.Version != "source-extraction.v8" || !reviewsettings.Known(m.Agent)) {
		return m, false, invalid
	}
	if !validOldExtraction(m, raw) {
		return m, false, invalid
	}
	return m, withoutAgent, ""
}

func oldExtractionInstruction(version string) bool {
	switch version {
	case "source-extraction.v5", "source-extraction.v6", "source-extraction.v7", "source-extraction.v8":
		return true
	}
	return false
}

func validOldExtraction(m manifests.ExtractionAttempt, raw map[string]json.RawMessage) bool {
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) || !artifacts.ValidID(m.NormalizationAttemptID) ||
		!manifests.ValidReviewerKey(m.Provider, m.ReviewerID) ||
		!validAttempt(m.Outcome, m.Classification, m.StartedAt, m.CompletedAt, m.ElapsedMS) || !safeFailure(m.Failure) ||
		m.Reasoning == "" || strings.TrimSpace(m.Model) != m.Model || strings.TrimSpace(m.Reasoning) != m.Reasoning {
		return false
	}
	if in := m.Input; in != nil && (!validPin(in.RunManifest, "run-manifest.json", 1) ||
		!validPin(in.ProviderAttempt, manifests.ProviderAttemptPath(m.Provider, m.ProviderAttemptID), 1) ||
		!validPin(in.Source, manifests.ProviderOutputPath(m.Provider, m.ProviderAttemptID), 1)) {
		return false
	}
	if (m.RecordedBy == "") != (m.LaunchEvidence == nil) {
		return false
	}
	if m.RecordedBy != "" {
		if m.RecordedBy != "orchestration" || m.Outcome != "failed" || (m.Classification != string(reviewer.LaunchFailed) && m.Classification != string(reviewer.TimedOut)) ||
			m.Instruction != nil || m.ExtractionOutput != nil || m.CallLog != nil || m.ExecutionEvidence != nil || m.DiscardedExtraction != nil ||
			m.LaunchEvidence.SizeBytes > artifacts.MaxManifestBytes || !validPin(*m.LaunchEvidence,
			manifests.ExtractionPath(m.ReviewerKey(), m.NormalizationAttemptID, manifests.ExtractionLaunchEvidenceName), 1) {
			return false
		}
	}
	if m.Instruction != nil && !validVersioned(m.Instruction, manifests.ExtractionInstructionName, m.Instruction.Version) ||
		!validRetained(m.CallLog, manifests.ExtractionCallLogName) || !validRetained(m.ExtractionOutput, manifests.ExtractionOutputName) {
		return false
	}
	if e := m.ExecutionEvidence; e != nil {
		prefix := manifests.ExtractionPath(m.ReviewerKey(), m.NormalizationAttemptID, "evidence/")
		if artifacts.ValidRelativePath(e.Path) != nil || !strings.HasPrefix(e.Path, prefix) || !strings.HasSuffix(e.Path, "/index.json") ||
			!present(fields(raw["execution_evidence"]), "complete") || containsNUL(e.Gap) || e.SizeBytes < 0 ||
			e.SHA256 != "" && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1) ||
			e.Complete && (e.SHA256 == "" || e.Gap != "") || !e.Complete && e.Gap == "" {
			return false
		}
	}
	if m.Outcome == "success" {
		return m.Input != nil && m.Instruction != nil && m.CallLog != nil && m.ExecutionEvidence != nil &&
			m.ExtractionOutput != nil && m.DiscardedExtraction == nil
	}
	return m.ExtractionOutput == nil && validDiscard(m.Classification, m.DiscardedExtraction)
}

// Aggregate normalization v5 and v6 wrote the composed model input twice:
// beside the result and inside the consumed-input descriptor.
type aggregateNormalization struct {
	manifests.NormalizationAttempt
	ModelInput  *manifests.RetainedObject `json:"model_input,omitempty"`
	DraftOutput *manifests.RetainedObject `json:"draft_output,omitempty"`
	Input       *struct {
		manifests.NormalizationInput
		ModelInput manifests.LinkedObject `json:"model_input"`
	} `json:"input,omitempty"`
}

func decodeNormalizationAttempt(body []byte, raw map[string]json.RawMessage) (manifests.NormalizationAttempt, *aggregateNormalization, string) {
	if m, err := manifests.DecodeNormalizationAttempt(body); err == nil {
		return m, nil, version(body, "schema_version", manifests.NormalizationAttemptSchema)
	}

	v5 := version(body, "schema_version", normalizationV5) == ""
	v6 := version(body, "schema_version", normalizationV6) == ""
	if v5 || v6 {
		var old aggregateNormalization
		if manifests.DecodeJSON(body, &old) != nil || hasMember(raw, "agent", "warnings") || v5 && hasMember(raw, "failure") {
			return old.NormalizationAttempt, nil, invalid
		}
		m := old.NormalizationAttempt
		if old.Input != nil {
			m.Input = &old.Input.NormalizationInput
			var providers []map[string]json.RawMessage
			if json.Unmarshal(fields(raw["input"])["providers"], &providers) != nil {
				return m, nil, invalid
			}
			for _, item := range providers {
				if hasMember(item, "extraction") || v5 && hasMember(item, "reviewer_id") {
					return m, nil, invalid
				}
			}
		}
		instruction := "normalization-instruction.v6"
		if v5 {
			instruction = "normalization-instruction.v5"
		}
		if !validOldNormalization(m, instruction, &old) {
			return m, nil, invalid
		}
		return m, &old, ""
	}

	if reason := version(body, "schema_version", manifests.NormalizationAttemptSchema); reason != "" {
		return manifests.NormalizationAttempt{}, nil, reason
	}
	var m manifests.NormalizationAttempt
	if manifests.DecodeJSON(body, &m) != nil {
		return m, nil, invalid
	}
	if m.Instruction == nil {
		if hasMember(raw, "agent") || m.Model == "" {
			return m, nil, invalid
		}
	} else {
		switch m.Instruction.Version {
		case "duplicate-selection.v4", "duplicate-selection.v5":
			if hasMember(raw, "agent") {
				return m, nil, invalid
			}
		case "duplicate-selection.v7":
			if !reviewsettings.Known(m.Agent) {
				return m, nil, invalid
			}
		default:
			return m, nil, invalid
		}
	}
	var instruction string
	if m.Instruction != nil {
		instruction = m.Instruction.Version
	}
	if !validOldNormalization(m, instruction, nil) {
		return m, nil, invalid
	}
	return m, nil, ""
}

func oldGroupingInstruction(m *manifests.NormalizationAttempt) *manifests.VersionedObject {
	if m.SchemaVersion != manifests.NormalizationAttemptSchema || m.Instruction == nil ||
		m.Instruction.Version == normalize.GroupingInstructionVersion {
		return nil
	}
	return m.Instruction
}

func validOldNormalization(m manifests.NormalizationAttempt, instruction string, aggregate *aggregateNormalization) bool {
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.NormalizationAttemptID) ||
		strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.Reasoning) == "" || !safeFailure(m.Failure) ||
		!validAttempt(m.Outcome, m.Classification, m.StartedAt, m.CompletedAt, m.ElapsedMS) ||
		!validVersioned(m.Instruction, "instruction", instruction) ||
		!validVersioned(m.OutputSchema, normalize.SchemaObjectName, normalize.SchemaVersion) ||
		!validRetained(m.CallLog, normalize.CallLogFileName) || !validRetained(m.Warnings, manifests.NormalizationWarningsName) ||
		!validRetained(m.NormalizedOutput, normalize.OutputFileName) ||
		m.RawModelOutputSHA256 != "" && !artifacts.ValidSHA256(m.RawModelOutputSHA256) {
		return false
	}
	if m.Input != nil && !validOldNormalizationInput(m, aggregate == nil) {
		return false
	}
	if aggregate != nil {
		if !validRetained(aggregate.ModelInput, normalize.ModelInputFileName) || !validRetained(aggregate.DraftOutput, "draft-output") ||
			aggregate.Input != nil && !validPin(aggregate.Input.ModelInput, normalize.ModelInputFileName, 1) {
			return false
		}
	}
	if m.Outcome == "failed" {
		return m.NormalizedOutput == nil && validDiscard(m.Classification, m.DiscardedNormalizedOutput)
	}
	if m.Input == nil || m.NormalizedOutput == nil || m.CallLog == nil || m.Instruction == nil || m.OutputSchema == nil ||
		m.DiscardedNormalizedOutput != nil {
		return false
	}
	if aggregate == nil {
		return m.Warnings != nil
	}
	return aggregate.ModelInput != nil && m.RawModelOutputSHA256 != "" &&
		(m.SchemaVersion != normalizationV5 || aggregate.DraftOutput != nil)
}

func validOldNormalizationInput(m manifests.NormalizationAttempt, grouping bool) bool {
	in := m.Input
	if !validPin(in.RunManifest, "run-manifest.json", 0) || !validPin(in.Diff, "diff.patch", 0) || len(in.Providers) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range in.Providers {
		key := item.ReviewerKey()
		if !manifests.ValidReviewerKey(item.Provider, item.ReviewerID) || !artifacts.ValidID(item.ProviderAttemptID) || seen[key] ||
			!grouping && !historicalNativeProvider(item.Provider) ||
			!validPin(item.AttemptManifest, manifests.ProviderAttemptPath(item.Provider, item.ProviderAttemptID), 0) ||
			item.NativeOutput != nil && !validPin(*item.NativeOutput, manifests.ProviderOutputPath(item.Provider, item.ProviderAttemptID), 1) {
			return false
		}
		seen[key] = true
		if item.Extraction != nil && (item.NativeOutput == nil ||
			!validPin(*item.Extraction, manifests.ExtractionAttemptPath(key, m.NormalizationAttemptID), 1)) ||
			grouping && m.Outcome == "success" && item.NativeOutput != nil && item.Extraction == nil {
			return false
		}
	}
	return true
}

// Writers of the older attempt shapes knew only these native providers.
func historicalNativeProvider(provider string) bool {
	switch provider {
	case reviewer.Codex, reviewer.Claude, reviewer.Antigravity, reviewer.Grok:
		return true
	}
	return false
}

func validAttempt(outcome, classification, started, completed string, elapsed int64) bool {
	start, startErr := time.Parse(time.RFC3339, started)
	end, endErr := time.Parse(time.RFC3339, completed)
	return startErr == nil && endErr == nil && !end.Before(start) && elapsed >= 0 &&
		manifests.ValidateAttemptOutcome(outcome, classification) == nil
}

// safeFailure is the live decoders' failure-detail check.
func safeFailure(detail string) bool {
	return len(detail) <= 2048 && reviewer.SafeDiagnostic([]byte(detail)) && !reviewer.ContainsCredential([]byte(detail))
}

func validPin(obj manifests.LinkedObject, want string, minSize int64) bool {
	return obj.Path == want && obj.SizeBytes >= minSize && artifacts.ValidSHA256(obj.SHA256)
}

func validRetained(obj *manifests.RetainedObject, want string) bool {
	return obj == nil || obj.Path == want && obj.SizeBytes > 0 && artifacts.ValidSHA256(obj.SHA256)
}

func validVersioned(obj *manifests.VersionedObject, path, version string) bool {
	return obj == nil || obj.Path == path && obj.Version == version && obj.SizeBytes > 0 && artifacts.ValidSHA256(obj.SHA256)
}

func validDiscard(classification string, obj *manifests.DiscardedObject) bool {
	if classification == string(reviewer.CredentialDetected) {
		return obj != nil && obj.Reason == classification && artifacts.ValidSHA256(obj.SHA256)
	}
	return obj == nil
}
