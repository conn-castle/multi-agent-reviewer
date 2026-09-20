package reviewer

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGrokStreamingPreservesMarkdownAndLiteralCodeEscapes(t *testing.T) {
	want := "## Finding\n\nPreserve `\\n` inside code, not as a line break.\n"
	part, _ := json.Marshal(map[string]string{"type": "text", "data": want})
	stream := append(part, []byte("\n{\"type\":\"end\",\"stopReason\":\"end_turn\"}\n")...)
	got, err := extractGrokStream(stream)
	if err != nil || string(got) != want {
		t.Fatalf("stream changed native bytes: %q %v", got, err)
	}
	if _, err := extractGrokStream(part); err == nil {
		t.Fatal("missing terminal event accepted")
	}
}

func TestClaudeStreamRetainsOriginalTerminalSemantics(t *testing.T) {
	terminal := []byte(`{"type":"result","subtype":"success","is_error":false,"result":"Original finding.","duration_ms":23}`)
	stream := append([]byte("{\"type\":\"assistant\",\"message\":{}}\n"), terminal...)
	got, err := extractClaudeStream(stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "Original finding." {
		t.Fatal("streaming changed final result semantics")
	}
	if _, err := extractClaudeStream(append(append(stream, '\n'), terminal...)); err == nil {
		t.Fatal("multiple final results accepted")
	}
	if _, err := extractClaudeStream(append([]byte("{\"type\":42}\n"), terminal...)); Classify(err) != InvalidOutput {
		t.Fatal("malformed event type before final result accepted")
	}
}

func TestClaudeStreamDistinguishesEmptyFromMissingTerminal(t *testing.T) {
	if _, err := extractClaudeStream(nil); err == nil || !strings.Contains(err.Error(), "native output is empty") {
		t.Fatalf("empty stream err=%v", err)
	}
	if _, err := extractClaudeStream([]byte("{\"type\":\"assistant\",\"message\":{}}\n")); err == nil || !strings.Contains(err.Error(), "native terminal event missing") || !strings.Contains(err.Error(), "execution evidence") {
		t.Fatalf("missing terminal err=%v", err)
	}
}
