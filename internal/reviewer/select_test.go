package reviewer

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSelectIDsReportsSpecificFailuresWithoutRepeatingInput(t *testing.T) {
	if got, err := SelectIDs(nil); err != nil || !slices.Equal(got, []string{Codex, Claude, Antigravity, Grok}) {
		t.Fatalf("default selection = %v, %v", got, err)
	}
	if got, err := SelectIDs([]string{" grok ", "codex"}); err != nil || !slices.Equal(got, []string{"grok", "codex"}) {
		t.Fatalf("explicit selection = %v, %v", got, err)
	}
	for name, tc := range map[string]struct {
		requested []string
		want      string
	}{
		"empty":     {[]string{"codex", " "}, "provider selection contains an empty value"},
		"unknown":   {[]string{"codex", "raw-provider-text"}, "provider selection names an unknown provider; use codex, claude, antigravity, grok, muse"},
		"duplicate": {[]string{"claude", "claude"}, "provider claude was selected more than once"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := SelectIDs(tc.requested)
			if got := FailureMessage(err); got != tc.want {
				t.Fatalf("FailureMessage = %q, want %q", got, tc.want)
			}
			if strings.Contains(err.Error(), "raw-provider-text") {
				t.Fatalf("raw input repeated: %v", err)
			}
		})
	}
}

func TestLookupUnknownProviderNeverRepeatsInput(t *testing.T) {
	_, err := Lookup("raw-provider-text", Config{})
	var classified *Error
	if !errors.As(err, &classified) || classified.Classification != InvalidRequest || classified.Reason != "provider_unknown" || classified.Provider != "" {
		t.Fatalf("err=%#v", err)
	}
	if got := FailureMessage(err); got != "reviewer select: invalid_request: unknown provider; use codex, claude, antigravity, grok, muse" {
		t.Fatalf("FailureMessage = %q", got)
	}
	if strings.Contains(err.Error(), "raw-provider-text") {
		t.Fatalf("raw input repeated: %v", err)
	}
}
