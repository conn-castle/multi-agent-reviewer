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
		Message:         "normalization document withheld for credential safety",
		DiscardedSHA256: testDiscardedSHA,
	}
}

// A credential rejection joined with other normalization failures still names
// every affected reviewer in the primary message while keeping the credential
// classification and discarded hash.
func TestCredentialAggregateNamesOtherNormalizationFailures(t *testing.T) {
	credential := &NormalizationLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         NormalizationInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	}
	missing := &NormalizationLoadError{
		ReviewerKey:    "grok-attempt0001",
		Reason:         NormalizationMissing,
		Classification: ClassificationArtifactTransfer,
		Err:            errors.New("normalization manifest is missing"),
	}
	err := normalizationAggregateFailure(errors.Join(credential, missing))
	var classified *reviewer.Error
	if !errors.As(err, &classified) {
		t.Fatalf("aggregate is not a classified failure: %v", err)
	}
	if classified.Classification != reviewer.CredentialDetected {
		t.Fatalf("classification=%q want credential_detected", classified.Classification)
	}
	if classified.Phase != "consolidate" {
		t.Fatalf("phase=%q want consolidate", classified.Phase)
	}
	if classified.DiscardedSHA256 != testDiscardedSHA {
		t.Fatalf("discarded hash=%q want the rejected source hash", classified.DiscardedSHA256)
	}
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "normalization document withheld for credential safety") {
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
	credential := &NormalizationLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         NormalizationInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	}
	err := normalizationAggregateFailure(credential)
	var classified *reviewer.Error
	if !errors.As(err, &classified) {
		t.Fatalf("aggregate is not a classified failure: %v", err)
	}
	if classified.Classification != reviewer.CredentialDetected || classified.Phase != "consolidate" || classified.DiscardedSHA256 != testDiscardedSHA {
		t.Fatalf("lost credential identity: %+v", classified)
	}
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "normalization document withheld for credential safety") {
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
	joined = append(joined, &NormalizationLoadError{
		ReviewerKey:    "codex-attempt0001",
		Reason:         NormalizationInvalid,
		Classification: reviewer.CredentialDetected,
		Err:            credentialRejection(),
	})
	for i := 0; i < 30; i++ {
		joined = append(joined, &NormalizationLoadError{
			ReviewerKey:    "reviewer-" + strings.Repeat("x", 40) + "-" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Reason:         NormalizationMissing,
			Classification: ClassificationArtifactTransfer,
			Err:            errors.New("missing"),
		})
	}
	err := normalizationAggregateFailure(errors.Join(joined...))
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
	err := normalizationAggregateFailure(errors.Join(
		&NormalizationLoadError{ReviewerKey: "codex-attempt0001", Reason: NormalizationMissing, Classification: ClassificationArtifactTransfer, Err: errors.New("missing")},
		&NormalizationLoadError{ReviewerKey: "grok-attempt0001", Reason: NormalizationTransfer, Classification: ClassificationArtifactTransfer, Err: errors.New("denied")},
	))
	message := reviewer.FailureMessage(err)
	if !strings.Contains(message, "codex-attempt0001") || !strings.Contains(message, "grok-attempt0001") {
		t.Fatalf("aggregate lost a reviewer: %q", message)
	}
}
