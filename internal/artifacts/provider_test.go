package artifacts_test

import (
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestAttemptPrefixAcceptsCanonicalProviders(t *testing.T) {
	const runID = "aaaaaaaaaaaaaaaa"
	const attemptID = "bbbbbbbbbbbbbbbb"
	for _, provider := range reviewsettings.Providers {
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
