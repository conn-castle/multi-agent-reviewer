package reviewindex

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func normalizationDocumentVersion(instruction string) string {
	switch instruction {
	case "source-extraction.v5", "source-extraction.v6":
		return "source-extraction.v4"
	default:
		return findings.NormalizationSchemaVersion
	}
}

func validateFindingDocument(source findings.ProviderSource, body []byte, instruction string) (findings.FindingDocument, error) {
	doc, err := findings.ValidateNormalizationDocumentForInstruction(source, body, instruction)
	if err == nil || !oldNormalizeInstruction(instruction) {
		return doc, err
	}
	wireVersion := normalizationDocumentVersion(instruction)
	if wireVersion == findings.NormalizationSchemaVersion {
		// Instructions v7 and v8 use the v9 document and code-fidelity checks.
		return findings.ValidateNormalizationDocumentForInstruction(source, body, findings.NormalizationInstructionVersion)
	}
	// Document v4 had no code_sources member and accepted code in comments
	// without links.
	var raw struct {
		Selections []map[string]json.RawMessage `json:"selections"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return doc, err
	}
	for _, selection := range raw.Selections {
		if hasMember(selection, "code_sources") {
			return doc, errors.New("v4 extraction selection contains code_sources")
		}
	}
	return findings.ValidateNormalizationDocumentWithFindingCheck(source, body, wireVersion, validateOldFindingComment)
}

func validateOldFindingComment(finding findings.FindingSelection) error {
	comment := finding.Comment
	if strings.TrimSpace(comment) == "" || len(comment) > findings.MaxInlineBodyBytes-findings.PublicationReserveBytes ||
		!utf8.ValidString(comment) || strings.Contains(comment, findings.MarkerSentinel) ||
		reviewer.ContainsCredential([]byte(comment)) {
		return errors.New("invalid v4 extraction comment")
	}
	for _, r := range comment {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' || r >= 0x7f && r <= 0x9f {
			return errors.New("v4 extraction comment contains control characters")
		}
	}
	return nil
}
