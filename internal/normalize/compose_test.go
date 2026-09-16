package normalize

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestComposeModelInputLabelsProvidersAndUnavailableReviews(t *testing.T) {
	diff := []byte("diff --git a/README b/README\n")
	got, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("codex native\n")},
		{Provider: reviewer.Claude, Classification: string(reviewer.NativeFailed)},
	}, diff)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Sources []ProviderSource `json:"sources"`
		Diff    string           `json:"diff"`
	}
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Sources) != 2 || payload.Sources[0].Provider != "codex" || string(payload.Sources[0].Body) != "codex native\n" {
		t.Fatal("available source lost")
	}
	if payload.Sources[1].Provider != "claude" || payload.Sources[1].Classification != "native_failed" || len(payload.Sources[1].Body) != 0 {
		t.Fatal("unavailable provider lost")
	}
	if payload.Diff != string(diff) {
		t.Fatal("reviewed diff changed")
	}
}

func TestComposeModelInputRejectsOversizedNativeBody(t *testing.T) {
	body := bytes.Repeat([]byte("a"), NativeBodyLimitBytes+1)
	_, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Grok, Classification: string(reviewer.Success), Body: body},
	}, []byte("diff\n"))
	if err == nil || !strings.Contains(err.Error(), "native review exceeds the size limit") {
		t.Fatalf("err=%v", err)
	}
}

func TestComposeModelInputRejectsOversizedDiff(t *testing.T) {
	_, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.NativeFailed)},
	}, bytes.Repeat([]byte("d"), DiffLimitBytes+1))
	if err == nil || !strings.Contains(err.Error(), "reviewed diff exceeds the size limit") {
		t.Fatalf("err=%v", err)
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

func TestComposeModelInputAcceptsMaximumBoundedPieces(t *testing.T) {
	if ModelInputLimitBytes != 13<<20 {
		t.Fatalf("model input limit=%d", ModelInputLimitBytes)
	}
	diff := bytes.Repeat([]byte("d"), DiffLimitBytes)
	body := bytes.Repeat([]byte("b"), NativeBodyLimitBytes)
	got, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: body},
		{Provider: reviewer.Claude, Classification: string(reviewer.Success), Body: body},
		{Provider: reviewer.Antigravity, Classification: string(reviewer.Success), Body: body},
		{Provider: reviewer.Grok, Classification: string(reviewer.Success), Body: body},
	}, diff)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) > ModelInputLimitBytes {
		t.Fatalf("composed=%d", len(got))
	}
}
