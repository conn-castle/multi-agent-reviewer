package normalize

import (
	"bytes"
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
	text := string(got)
	if !strings.Contains(text, "### Codex") || !strings.Contains(text, "codex native") {
		t.Fatalf("missing available review: %s", text)
	}
	if !strings.Contains(text, "### Claude") || !strings.Contains(text, "Classification: native_failed") {
		t.Fatalf("missing unavailable review: %s", text)
	}
	if !strings.Contains(text, "No native review body is available.") {
		t.Fatal("unavailable review omitted the terminal classification statement")
	}
	if !bytes.Contains(got, diff) {
		t.Fatal("reviewed diff was omitted")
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
