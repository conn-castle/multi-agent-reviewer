package reviewindex

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func extractionDocumentVersion(instruction string) string {
	switch instruction {
	case "source-extraction.v5", "source-extraction.v6":
		return "source-extraction.v4"
	default:
		return normalize.ExtractionSchemaVersion
	}
}

func validateFindingDocument(source normalize.ProviderSource, body []byte, instruction string) (normalize.FindingDocument, error) {
	doc, err := normalize.ValidateExtractionDocumentForInstruction(source, body, instruction)
	if err == nil || !oldExtractionInstruction(instruction) {
		return doc, err
	}
	wireVersion := extractionDocumentVersion(instruction)
	if wireVersion == normalize.ExtractionSchemaVersion {
		// Instructions v7 and v8 use the v9 document and code-fidelity checks.
		return normalize.ValidateExtractionDocumentForInstruction(source, body, normalize.ExtractionInstructionVersion)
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
	return normalize.ValidateExtractionDocumentWithFindingCheck(source, body, wireVersion, validateOldFindingComment)
}

func validateOldFindingComment(finding normalize.FindingSelection) error {
	comment := finding.Comment
	if strings.TrimSpace(comment) == "" || len(comment) > normalize.MaxInlineBodyBytes-normalize.PublicationReserveBytes ||
		!utf8.ValidString(comment) || strings.Contains(comment, normalize.MarkerSentinel) ||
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
