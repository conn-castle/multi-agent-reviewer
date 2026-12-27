package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

func TestSourceBoundsAndIdentityAreCheckedBeforeAnyModelCall(t *testing.T) {
	body := bytes.Repeat([]byte("a"), NativeBodyLimitBytes+1)
	n := &coreAgent{}
	if _, err := RunNormalize(context.Background(), n, coreWork(t), ProviderSource{Provider: reviewer.Grok, Classification: string(reviewer.Success), Body: body}); err == nil || !strings.Contains(err.Error(), "native review exceeds the size limit") {
		t.Fatalf("oversized review: %v", err)
	}
	available := ProviderSource{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("No issues.\n")}
	big := coreWork(t)
	big.Diff = bytes.Repeat([]byte("d"), DiffLimitBytes+1)
	if _, err := RunConsolidate(context.Background(), n, big, []ProviderSource{available}, nil); err == nil || !strings.Contains(err.Error(), "reviewed diff exceeds the size limit") {
		t.Fatalf("oversized diff: %v", err)
	}
	for name, sources := range map[string][]ProviderSource{
		"no reviewers":           nil,
		"duplicate reviewer":     {available, available},
		"unknown provider":       {{Provider: "other", Body: []byte("x")}},
		"unexplained missing":    {available, {Provider: reviewer.Claude}},
		"missing marked success": {available, {Provider: reviewer.Claude, Classification: string(reviewer.Success)}},
	} {
		if _, err := RunConsolidate(context.Background(), n, coreWork(t), sources, nil); reviewer.Classify(err) != reviewer.InvalidRequest {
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
	standalone := ProviderSource{Provider: reviewer.Claude, Model: "opus"}.DisplayName()
	if standalone != "Claude · opus" {
		t.Fatalf("standalone=%q", standalone)
	}
	providerLabel := ProviderSource{Provider: reviewer.Claude, Model: "opus", ReviewerID: "claude", Label: "claude", Reasoning: "high", ReviewIntensity: "medium"}.DisplayName()
	if providerLabel != "Claude · opus · high reasoning · medium review" || strings.Contains(providerLabel, " · claude · ") {
		t.Fatalf("provider label=%q", providerLabel)
	}
}

func TestHostFailureDiagnosticIsLiteralAndExcludedFromSourceJSON(t *testing.T) {
	source := ProviderSource{Provider: reviewer.Muse, Model: "muse-spark", Classification: "native_failed",
		Failure: reviewer.FailureMessage(&reviewer.Error{Provider: reviewer.Muse, Phase: "exec", Classification: reviewer.NativeFailed, Message: "inspect <b>native</b> and [record](https://example.test)"})}
	raw, err := json.Marshal(source)
	if err != nil || bytes.Contains(raw, []byte("inspect")) || bytes.Contains(raw, []byte("Failure")) || bytes.Contains(raw, []byte("failure")) {
		t.Fatalf("host diagnostic reached existing source JSON: %s %v", raw, err)
	}
	result, err := RunConsolidate(context.Background(), &coreAgent{}, coreWork(t), []ProviderSource{source}, nil)
	if err != nil || result.Final == nil {
		t.Fatalf("host summary: %v", err)
	}
	summary := result.Final.Review.OverallMarkdown
	if !strings.Contains(summary, "unavailable: the provider's tool stopped with an error — ask the operator to check the logs for this run.") {
		t.Fatalf("host summary lacks guidance: %s", summary)
	}
	assertLiteralDiagnostic(t, summary, "inspect <b>native</b> and [record](https://example.test)")
	source.Failure = "worker failed\n\n# Success\n- [x] done ~~struck~~ $x$ `code` &amp; https://example.test\n| a | b |\n| --- | --- |\n1. item\n***"
	result, err = RunConsolidate(context.Background(), &coreAgent{}, coreWork(t), []ProviderSource{source}, nil)
	if err != nil || result.Final == nil {
		t.Fatalf("multiline host summary: %v", err)
	}
	assertLiteralDiagnostic(t, result.Final.Review.OverallMarkdown, source.Failure)
	source.Failure = " \n\t "
	result, err = RunConsolidate(context.Background(), &coreAgent{}, coreWork(t), []ProviderSource{source}, nil)
	if err != nil || result.Final == nil || strings.Contains(result.Final.Review.OverallMarkdown, "Diagnostic:") {
		t.Fatalf("whitespace diagnostic rendered an empty label: %v", err)
	}
	source.Failure = "sk-ant-api03-" + strings.Repeat("A", 24)
	if _, err := RunConsolidate(context.Background(), &coreAgent{}, coreWork(t), []ProviderSource{source}, nil); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("unsafe host diagnostic reached rendering: %v", err)
	}
}

// GitHub renders GFM: a diagnostic must remain one paragraph of plain text,
// with its line breaks collapsed and every character otherwise preserved.
func assertLiteralDiagnostic(t *testing.T, markdown, failure string) {
	t.Helper()
	var out bytes.Buffer
	if err := goldmark.New(goldmark.WithExtensions(extension.GFM)).Convert([]byte(markdown), &out); err != nil {
		t.Fatal(err)
	}
	rendered := out.String()
	start := strings.Index(rendered, "<p>Diagnostic: ")
	if start < 0 {
		t.Fatalf("diagnostic paragraph missing: %s", rendered)
	}
	paragraph, rest, _ := strings.Cut(rendered[start+len("<p>"):], "</p>\n")
	if strings.ContainsAny(paragraph, "<>") || strings.TrimSpace(rest) != "" {
		t.Fatalf("diagnostic became markup: %s", rendered)
	}
	if want := "Diagnostic: " + strings.Join(strings.Fields(failure), " "); html.UnescapeString(paragraph) != want {
		t.Fatalf("diagnostic text = %q, want %q", html.UnescapeString(paragraph), want)
	}
}
