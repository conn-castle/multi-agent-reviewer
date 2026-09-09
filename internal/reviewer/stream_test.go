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
	want, err := extractClaudeResult(terminal)
	if err != nil {
		t.Fatal(err)
	}
	stream := append([]byte("{\"type\":\"assistant\",\"message\":{}}\n"), terminal...)
	got, err := extractClaudeStream(stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("streaming changed final result semantics")
	}
	if _, err := extractClaudeStream(append(append(stream, '\n'), terminal...)); err == nil {
		t.Fatal("multiple final results accepted")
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

func TestCodexFindingsBeforeLastMessageRemainAvailable(t *testing.T) {
	events := []byte("{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"Important earlier finding.\"}}\n{\"type\":\"item.completed\",\"item\":{\"type\":\"command_execution\",\"text\":\"not a finding\"}}\n")
	body := codexReviewTranscript(events, []byte("Review finished."))
	if !strings.Contains(string(body), "Important earlier finding.") || !strings.Contains(string(body), "Review finished.") || strings.Contains(string(body), "not a finding") {
		t.Fatalf("lost or substituted native source: %s", body)
	}
}
