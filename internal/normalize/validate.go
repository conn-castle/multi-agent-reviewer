package normalize

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const relocatedHeading = "## Comments that could not be placed on the diff"

const relocatedIntro = "These inline comments used locations that are not part of the reviewed diff. They are included here instead of being dropped."

// CanonicalResult is the trusted, location-validated normalized review.
type CanonicalResult struct {
	Review               Review
	Canonical            []byte
	AcceptedInlineCount  int
	RelocatedInlineCount int
}

// Canonicalize decodes raw model JSON, validates the contract, relocates
// comments whose locations are not in the reviewed diff, and reserializes the
// trusted result. diff must already have been size-bounded by the caller.
func Canonicalize(raw, diff []byte) (CanonicalResult, error) {
	var decoded Review
	if err := decodeExactlyOneJSON(raw, &decoded); err != nil {
		return CanonicalResult{}, err
	}
	if err := validateReview(decoded); err != nil {
		return CanonicalResult{}, err
	}
	locations, err := ParseDiffLocations(diff)
	if err != nil {
		return CanonicalResult{}, err
	}
	valid, invalid := partitionInline(decoded.InlineComments, locations)
	overall := decoded.OverallMarkdown
	if len(invalid) > 0 {
		overall = appendRelocated(overall, invalid)
		if len(overall) > MaxCanonicalOverallBytes {
			return CanonicalResult{}, classified(reviewer.InvalidOutput, "output", "normalized output exceeds the size limit")
		}
	}
	if valid == nil {
		valid = []InlineComment{}
	}
	result := Review{
		OverallMarkdown: overall,
		Event:           decoded.Event,
		InlineComments:  valid,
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
		Review:               result,
		Canonical:            canonical,
		AcceptedInlineCount:  len(valid),
		RelocatedInlineCount: len(invalid),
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
		if err := validateInline(comment); err != nil {
			return err
		}
	}
	return nil
}

func validateInline(comment InlineComment) error {
	if strings.TrimSpace(comment.Body) == "" {
		return classified(reviewer.InvalidOutput, "output", "inline comment body is required")
	}
	if err := validateMarkdown(comment.Body, "inline comment body"); err != nil {
		return err
	}
	if len(comment.Body) > MaxInlineBodyBytes {
		return classified(reviewer.InvalidOutput, "output", "inline comment body exceeds the size limit")
	}
	if !validRepositoryPath(comment.Path) {
		return classified(reviewer.InvalidOutput, "output", "inline comment path is invalid")
	}
	if comment.Line < 1 || comment.Line > MaxLine {
		return classified(reviewer.InvalidOutput, "output", "inline comment line is invalid")
	}
	switch comment.Side {
	case SideLeft, SideRight:
	default:
		return classified(reviewer.InvalidOutput, "output", "inline comment side is invalid")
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

func partitionInline(comments []InlineComment, locations map[Location]struct{}) (valid, invalid []InlineComment) {
	for _, comment := range comments {
		loc := Location{Path: comment.Path, Side: comment.Side, Line: comment.Line}
		if _, ok := locations[loc]; ok {
			valid = append(valid, comment)
			continue
		}
		invalid = append(invalid, comment)
	}
	return valid, invalid
}

func appendRelocated(overall string, invalid []InlineComment) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(overall, "\n"))
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString(relocatedHeading)
	b.WriteByte('\n')
	b.WriteString(relocatedIntro)
	b.WriteByte('\n')
	for _, comment := range invalid {
		b.WriteString("\n### ")
		b.WriteString(strconv.Quote(comment.Path))
		b.WriteString(" line ")
		b.WriteString(strconv.Itoa(comment.Line))
		b.WriteString(" (")
		b.WriteString(string(comment.Side))
		b.WriteString(")\n\n")
		b.WriteString(comment.Body)
		b.WriteByte('\n')
	}
	return b.String()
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
	return false
}

// Revalidate strictly decodes a stored canonical review, requires every inline
// location to remain valid without relocation, re-encodes, and requires
// byte-for-byte equality with the stored artifact.
func Revalidate(canonical, diff []byte) (Review, error) {
	if reviewer.ContainsCredential(canonical) {
		return Review{}, classified(reviewer.CredentialDetected, "output", "normalized output contained a credential and was discarded")
	}
	var decoded Review
	if err := decodeExactlyOneJSON(canonical, &decoded); err != nil {
		return Review{}, err
	}
	if err := validateCanonicalReview(decoded); err != nil {
		return Review{}, err
	}
	if ContainsMarkerSentinel(decoded) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output contains the publication marker sentinel")
	}
	locations, err := ParseDiffLocations(diff)
	if err != nil {
		return Review{}, err
	}
	for _, comment := range decoded.InlineComments {
		loc := Location{Path: comment.Path, Side: comment.Side, Line: comment.Line}
		if _, ok := locations[loc]; !ok {
			return Review{}, classified(reviewer.InvalidOutput, "output", "normalized inline location is not on the reviewed diff")
		}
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

func validateCanonicalReview(review Review) error {
	if strings.TrimSpace(review.OverallMarkdown) == "" {
		return classified(reviewer.InvalidOutput, "output", "overall markdown is required")
	}
	if err := validateMarkdown(review.OverallMarkdown, "overall markdown"); err != nil {
		return err
	}
	if len(review.OverallMarkdown) > MaxCanonicalOverallBytes {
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
		if err := validateInline(comment); err != nil {
			return err
		}
	}
	return nil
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
