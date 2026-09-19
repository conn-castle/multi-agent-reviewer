package normalize

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Versioned prompt-byte fixtures. Intentional wording changes update the
// instruction version and fixture together; historical run bytes stay retained.
func TestStandaloneInstructionsPreserveReleasedPromptBytes(t *testing.T) {
	for _, tc := range []struct {
		op           Operation
		version, sha string
	}{
		{OpExtract, "source-extraction.v4", "94c05c7599b1923887a23c97262dd2895a6d62d9868c6049d52bfd5169aac84b"},
		{OpGroup, "duplicate-selection.v3", "a85e38bf3ce67a8bebed11ca48a8d3a0f4c3a3ad2a874b1cbd793c2c5e72e500"},
	} {
		t.Run(string(tc.op), func(t *testing.T) {
			instruction, version, err := InstructionFor(tc.op)
			if err != nil || version != tc.version || fmt.Sprintf("%x", sha256.Sum256([]byte(instruction))) != tc.sha {
				t.Fatalf("instruction bytes/version changed: version=%s err=%v", version, err)
			}
		})
	}
}

func TestStandaloneCorrectionInstructionPreservesAssembledBytes(t *testing.T) {
	if strings.Count(correctionInstruction, "{{validation_failure}}") != 1 {
		t.Fatal("correction instruction must contain exactly one validation data placeholder")
	}
	err := classified(reviewer.InvalidOutput, "extract", "source selection 1: line outside retained source")
	prompt := correctionPrompt(err)
	// Captured from the original assembly before moving instructions out of Go.
	if got := fmt.Sprintf("%x", sha256.Sum256(prompt)); got != "e5d8fb14d9197ef865d535193fe0a2f54e9dfa95acc02328d43ce3bd89ea8a53" {
		t.Fatalf("correction prompt bytes changed: %s", got)
	}
	if strings.Count(string(prompt), reviewer.FailureMessage(err)) != 1 || strings.Contains(string(prompt), "{{validation_failure}}") {
		t.Fatal("validation data was not substituted exactly once")
	}
}
