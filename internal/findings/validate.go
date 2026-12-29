package findings

import (
	"bytes"
	"encoding/json"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// CanonicalResult is the trusted, validated normalized review.
type CanonicalResult struct {
	Review    Review
	Canonical []byte
}

func validateReview(review Review) error {
	if strings.TrimSpace(review.OverallMarkdown) == "" {
		return classified(reviewer.InvalidOutput, "output", "overall markdown is required")
	}
	if err := validateMarkdown(review.OverallMarkdown, "overall markdown"); err != nil {
		return err
	}
	if len(review.OverallMarkdown) > MaxOverallMarkdownBytes {
		return classified(reviewer.InvalidOutput, "output", "overall markdown exceeds the size limit")
	}
	switch review.Event {
	case EventComment:
	default:
		return classified(reviewer.InvalidOutput, "output", "review event is invalid")
	}
	if len(review.InlineComments) > MaxInlineComments {
		return classified(reviewer.InvalidOutput, "output", "inline comment count exceeds the limit")
	}
	for _, comment := range review.InlineComments {
		if err := validateLocated(comment.Body, comment.Path, comment.Line, comment.Side, "inline comment"); err != nil {
			return err
		}
	}
	return nil
}

func validateLocated(body, path string, line int, side Side, kind string) error {
	if strings.TrimSpace(body) == "" {
		return classified(reviewer.InvalidOutput, "output", kind+" body is required")
	}
	if err := validateMarkdown(body, kind+" body"); err != nil {
		return err
	}
	if len(body) > MaxInlineBodyBytes {
		return classified(reviewer.InvalidOutput, "output", kind+" body exceeds the size limit")
	}
	if !validRepositoryPath(path) {
		return classified(reviewer.InvalidOutput, "output", kind+" path is invalid")
	}
	if line < 1 || line > MaxLine {
		return classified(reviewer.InvalidOutput, "output", kind+" line is invalid")
	}
	switch side {
	case SideLeft, SideRight:
	default:
		return classified(reviewer.InvalidOutput, "output", kind+" side is invalid")
	}
	return nil
}

func validRepositoryPath(value string) bool {
	if value == "" || len(value) > MaxPathBytes || !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
		return false
	}
	if strings.HasPrefix(value, "/") || path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return false
	}
	return true
}

func validateMarkdown(value, field string) error {
	if !utf8.ValidString(value) {
		return classified(reviewer.InvalidOutput, "output", field+" is not valid UTF-8")
	}
	for _, r := range value {
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || (r >= 0x7f && r <= 0x9f) {
			return classified(reviewer.InvalidOutput, "output", field+" contains control characters")
		}
	}
	return nil
}

// RevalidateAttempt requires canonical bytes and permits only the attribution
// line accepted by a. An empty Attribution permits no attribution line.
func RevalidateAttempt(canonical []byte, a Attribution) (Review, error) {
	if reviewer.ContainsCredential(canonical) {
		return Review{}, classified(reviewer.CredentialDetected, "output", "normalized output contained a credential and was discarded")
	}
	var decoded Review
	if err := decodeExactlyOneJSON(canonical, &decoded); err != nil {
		if err == errTrailingJSON {
			return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output is not exactly one JSON document")
		}
		return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output is not JSON")
	}
	if err := validateReview(decoded); err != nil {
		return Review{}, err
	}
	if ContainsReservedText(decoded, a) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "consolidated output contains the publication marker sentinel")
	}
	encoded, err := encodeReview(decoded)
	if err != nil {
		return Review{}, err
	}
	if !bytes.Equal(encoded, canonical) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output is not canonical")
	}
	return decoded, nil
}

func encodeReview(review Review) ([]byte, error) {
	if review.InlineComments == nil {
		review.InlineComments = []InlineComment{}
	}
	raw, err := json.MarshalIndent(review, "", "  ")
	if err != nil {
		return nil, classified(reviewer.InvalidOutput, "output", "normalized output could not be encoded")
	}
	return append(raw, '\n'), nil
}

func classified(class reviewer.Classification, phase, message string) error {
	return &reviewer.Error{Provider: "normalizer", Classification: class, Phase: phase, Message: message}
}
