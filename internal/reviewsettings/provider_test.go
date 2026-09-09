package reviewsettings

import "testing"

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
