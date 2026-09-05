package normalize

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

// Canonicalize decodes model JSON, validates the contract, and reserializes it
// without changing comment locations or moving comments into the overall body.
func Canonicalize(raw []byte) (CanonicalResult, error) {
	var decoded Review
	if err := decodeExactlyOneJSON(raw, &decoded); err != nil {
		return CanonicalResult{}, err
	}
	if err := validateReview(decoded); err != nil {
		return CanonicalResult{}, err
	}
	result := decoded
	if result.InlineComments == nil {
		result.InlineComments = []InlineComment{}
	}
	if ContainsMarkerSentinel(result) {
		return CanonicalResult{}, classified(reviewer.InvalidOutput, "output", "normalized output contains the publication marker sentinel")
	}
	canonical, err := encodeReview(result)
	if err != nil {
		return CanonicalResult{}, err
	}
	if reviewer.ContainsCredential(canonical) {
		zero(canonical)
		return CanonicalResult{}, classified(reviewer.CredentialDetected, "output", "normalized output contained a credential and was discarded")
	}
	return CanonicalResult{
		Review:    result,
		Canonical: canonical,
	}, nil
}

func decodeExactlyOneJSON(data []byte, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return classified(reviewer.InvalidOutput, "output", "normalized output is not JSON")
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return classified(reviewer.InvalidOutput, "output", "normalized output is not exactly one JSON document")
	default:
		return classified(reviewer.InvalidOutput, "output", "normalized output is not exactly one JSON document")
	}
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
	case EventApprove, EventRequestChanges, EventComment:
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
	if review.FileComments == nil {
		return classified(reviewer.InvalidOutput, "output", "file comments are required")
	}
	if len(review.FileComments) > MaxFileComments {
		return classified(reviewer.InvalidOutput, "output", "file comment count exceeds the limit")
	}
	for _, comment := range review.FileComments {
		if err := validateLocated(comment.Body, comment.Path, comment.Line, comment.Side, "file comment"); err != nil {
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

// ContainsMarkerSentinel reports whether review text includes the fixed marker prefix.
func ContainsMarkerSentinel(review Review) bool {
	if strings.Contains(review.OverallMarkdown, MarkerSentinel) {
		return true
	}
	for _, comment := range review.InlineComments {
		if strings.Contains(comment.Body, MarkerSentinel) {
			return true
		}
	}
	for _, comment := range review.FileComments {
		if strings.Contains(comment.Body, MarkerSentinel) {
			return true
		}
	}
	return false
}

// Revalidate validates a stored review and requires canonical bytes without
// changing the requested comment locations.
func Revalidate(canonical []byte) (Review, error) {
	if reviewer.ContainsCredential(canonical) {
		return Review{}, classified(reviewer.CredentialDetected, "output", "normalized output contained a credential and was discarded")
	}
	var decoded Review
	if err := decodeExactlyOneJSON(canonical, &decoded); err != nil {
		return Review{}, err
	}
	if err := validateReview(decoded); err != nil {
		return Review{}, err
	}
	if ContainsMarkerSentinel(decoded) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output contains the publication marker sentinel")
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
	if review.FileComments == nil {
		review.FileComments = []FileComment{}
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
