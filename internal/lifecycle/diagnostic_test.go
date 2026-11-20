package lifecycle

import (
	"errors"
	"fmt"
	"testing"
)

// The lifecycle's own list of independent failures stays readable part by
// part, while any other error that wraps several errors keeps the rule for
// unrecognised errors: its own text, which may carry raw provider output, is
// not shown.
func TestSafeDiagnosticShowsEachJoinedFailure(t *testing.T) {
	first, second := errors.New("could not stop task A"), errors.New("could not stop task B")
	if got := SafeDiagnostic(joinFailures(first, nil, second)); got != "could not stop task A; could not stop task B" {
		t.Fatalf("joined: %q", got)
	}
	if joinFailures(nil, nil) != nil {
		t.Fatal("no failure must be no error")
	}
	for name, wrapped := range map[string]error{
		"*fmt.wrapErrors":   fmt.Errorf("raw provider text: %w; %w", first, second),
		"*errors.joinError": errors.Join(errors.New("raw provider text"), first),
	} {
		if got := SafeDiagnostic(wrapped); got != "dependency failure ("+name+")" {
			t.Fatalf("%s: %q", name, got)
		}
	}
}
