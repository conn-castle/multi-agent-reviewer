package stage

import (
	"errors"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

var testDiscardedSHA = strings.Repeat("ab", 32)

func credentialRejection() *reviewer.Error {
	return &reviewer.Error{
		Provider:        "codex",
		Classification:  reviewer.CredentialDetected,
		Phase:           "output",
		Message:         "extraction document withheld for credential safety",
		DiscardedSHA256: testDiscardedSHA,
	}
}

// A credential rejection joined with other extraction failures still names
// every affected reviewer in the primary message while keeping the credential
// classification and discarded hash.
func TestCredentialAggregateNamesOtherExtractionFailures(t *testing.T) {
	credential := &ExtractionLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         ExtractionInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	}
	missing := &ExtractionLoadError{
		ReviewerKey:    "grok-attempt0001",
		Reason:         ExtractionMissing,
		Classification: ClassificationArtifactTransfer,
		Err:            errors.New("extraction manifest is missing"),
	}
	err := extractionAggregateFailure(errors.Join(credential, missing))
	var classified *reviewer.Error
	if !errors.As(err, &classified) {
		t.Fatalf("aggregate is not a classified failure: %v", err)
	}
	if classified.Classification != reviewer.CredentialDetected {
		t.Fatalf("classification=%q want credential_detected", classified.Classification)
	}
	if classified.Phase != "group" {
		t.Fatalf("phase=%q want group", classified.Phase)
	}
	if classified.DiscardedSHA256 != testDiscardedSHA {
		t.Fatalf("discarded hash=%q want the rejected source hash", classified.DiscardedSHA256)
	}
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "extraction document withheld for credential safety") {
		t.Fatalf("primary lost the credential message: %q", message)
	}
	if !strings.Contains(message, "grok-attempt0001") {
		t.Fatalf("primary omits the other failed reviewer: %q", message)
	}
	if !strings.Contains(message, "codex-attempt0001") {
		t.Fatalf("primary omits the credential reviewer: %q", message)
	}
}

// A lone credential rejection names its reviewer while keeping the
// credential classification and discarded hash.
func TestCredentialAggregateAloneNamesReviewer(t *testing.T) {
	credential := &ExtractionLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         ExtractionInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	}
	err := extractionAggregateFailure(credential)
	var classified *reviewer.Error
	if !errors.As(err, &classified) {
		t.Fatalf("aggregate is not a classified failure: %v", err)
	}
	if classified.Classification != reviewer.CredentialDetected || classified.Phase != "group" || classified.DiscardedSHA256 != testDiscardedSHA {
		t.Fatalf("lost credential identity: %+v", classified)
	}
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "extraction document withheld for credential safety") {
		t.Fatalf("primary lost the credential message: %q", message)
	}
	if !strings.Contains(message, "codex-attempt0001") {
		t.Fatalf("primary omits the credential reviewer: %q", message)
	}
}

// Many joined failures stop at the envelope reserve, so the rendered message
// (with its provider/phase/classification envelope) stays within the manifest
// diagnostic limit instead of falling back to the generic failure.
func TestCredentialAggregateReservesEnvelopeRoom(t *testing.T) {
	var joined []error
	joined = append(joined, &ExtractionLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         ExtractionInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	})
	for i := 0; i < 30; i++ {
		joined = append(joined, &ExtractionLoadError{
			ReviewerKey:    "reviewer-" + strings.Repeat("x", 40) + "-" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Reason:         ExtractionMissing,
			Classification: ClassificationArtifactTransfer,
			Err:            errors.New("missing"),
		})
	}
	err := extractionAggregateFailure(errors.Join(joined...))
	message := reviewer.FailureMessage(err)
	if len(message) > manifestDiagnosticLimit {
		t.Fatalf("message exceeds the diagnostic limit: %d bytes", len(message))
	}
	if !strings.Contains(message, "credential_detected") {
		t.Fatalf("credential notice crowded out: %q", message)
	}
}

// The non-credential aggregate policy is unchanged by the credential branch.
func TestNonCredentialAggregateIsUnchanged(t *testing.T) {
	err := extractionAggregateFailure(errors.Join(
		&ExtractionLoadError{ReviewerKey: "codex-attempt0001", Reason: ExtractionMissing, Classification: ClassificationArtifactTransfer, Err: errors.New("missing")},
		&ExtractionLoadError{ReviewerKey: "grok-attempt0001", Reason: ExtractionTransfer, Classification: ClassificationArtifactTransfer, Err: errors.New("denied")},
	))
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "codex-attempt0001") || !strings.Contains(message, "grok-attempt0001") {
		t.Fatalf("aggregate lost a reviewer: %q", message)
	}
}
