package normalize

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestSourceBoundsAndIdentityAreCheckedBeforeAnyModelCall(t *testing.T) {
	body := bytes.Repeat([]byte("a"), NativeBodyLimitBytes+1)
	n := &coreAgent{}
	if _, err := RunExtraction(context.Background(), n, coreWork(t), ProviderSource{Provider: reviewer.Grok, Classification: string(reviewer.Success), Body: body}); err == nil || !strings.Contains(err.Error(), "native review exceeds the size limit") {
		t.Fatalf("oversized review: %v", err)
	}
	available := ProviderSource{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("No issues.\n")}
	big := coreWork(t)
	big.Diff = bytes.Repeat([]byte("d"), DiffLimitBytes+1)
	if _, err := RunGrouping(context.Background(), n, big, []ProviderSource{available}, nil); err == nil || !strings.Contains(err.Error(), "reviewed diff exceeds the size limit") {
		t.Fatalf("oversized diff: %v", err)
	}
	for name, sources := range map[string][]ProviderSource{
		"no reviewers":           nil,
		"duplicate reviewer":     {available, available},
		"unknown provider":       {{Provider: "other", Body: []byte("x")}},
		"unexplained missing":    {available, {Provider: reviewer.Claude}},
		"missing marked success": {available, {Provider: reviewer.Claude, Classification: string(reviewer.Success)}},
	} {
		if _, err := RunGrouping(context.Background(), n, coreWork(t), sources, nil); reviewer.Classify(err) != reviewer.InvalidRequest {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(n.calls) != 0 {
		t.Fatalf("invalid sources reached the model: %v", n.calls)
	}
}

func TestDisplayNameUsesConfiguredLabelAndEscapesMarkdown(t *testing.T) {
	defaultLabel := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "reviewer-00000000-0000-4000-8000-000000000001", Label: "claude", Reasoning: "high", ReviewIntensity: "medium"}.DisplayName()
	if defaultLabel != "Claude · opus · high reasoning · medium review" {
		t.Fatalf("default UI label exposed opaque ID: %s", defaultLabel)
	}
	htmlLabel := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "opus-high", Label: "<b>high</b> &amp;"}.DisplayName()
	if !strings.Contains(htmlLabel, `\<b\>high\</b\> \&amp;`) {
		t.Fatalf("label can be interpreted as HTML or an entity: %s", htmlLabel)
	}
	plain := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "reviewer-00000000-0000-4000-8000-000000000001", Label: "Opus comparison", Reasoning: "high", ReviewIntensity: "medium"}
	got := plain.DisplayName()
	if !strings.Contains(got, "Opus comparison") || strings.Contains(got, plain.ReviewerID) {
		t.Fatalf("display=%q", got)
	}
	if !strings.Contains(got, "high reasoning") || !strings.Contains(got, "medium review") {
		t.Fatalf("display=%q", got)
	}
	escaped := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "opus-high", Label: "Opus *high* [primary]"}.DisplayName()
	if !strings.Contains(escaped, `Opus \*high\* \[primary\]`) || strings.Contains(escaped, "Opus *high*") {
		t.Fatalf("escaped=%q", escaped)
	}
	fallback := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "opus-low"}.DisplayName()
	if !strings.Contains(fallback, "opus-low") {
		t.Fatalf("fallback=%q", fallback)
	}
	legacy := ProviderSource{Provider: reviewer.Claude, Model: "opus"}.DisplayName()
	if legacy != "Claude · opus" {
		t.Fatalf("legacy=%q", legacy)
	}
	hostedLegacy := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "claude", Label: "claude", Reasoning: "high", ReviewIntensity: "medium"}.DisplayName()
	if hostedLegacy != "Claude · opus · high reasoning · medium review" || strings.Contains(hostedLegacy, " · claude · ") {
		t.Fatalf("hosted legacy=%q", hostedLegacy)
	}
}
