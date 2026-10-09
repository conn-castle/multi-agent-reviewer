package reviewsettings

import (
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

func TestAttemptPrefixAcceptsCanonicalProviders(t *testing.T) {
	const runID = "aaaaaaaaaaaaaaaa"
	const attemptID = "bbbbbbbbbbbbbbbb"
	for _, provider := range Providers {
		t.Run(provider, func(t *testing.T) {
			if _, err := artifacts.AttemptPrefix(runID, provider, attemptID); err != nil {
				t.Fatalf("canonical provider rejected: %v", err)
			}
		})
	}
	if _, err := artifacts.AttemptPrefix(runID, "unknown", attemptID); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestAntigravityEffortConflictRejectedWithoutInvalidatingStoredHistory(t *testing.T) {
	bad := Selection{Model: "gemini-3.8-flash-low", Reasoning: "high"}
	if err := bad.ValidateForProvider("antigravity"); err == nil {
		t.Fatal("accepted native CLI model/effort conflict")
	}
	if err := bad.Validate(); err != nil {
		t.Fatal("existing serialized selection became unreadable")
	}
	for _, s := range []Selection{{Model: "gemini-3.8-flash-high", Reasoning: "high"}, {Model: "gemini-3.8-flash-low", Reasoning: "low"}, {Model: "future-model", Reasoning: "high"}} {
		if err := s.ValidateForProvider("antigravity"); err != nil {
			t.Fatalf("rejected compatible or unknown future model: %v", err)
		}
	}
}
