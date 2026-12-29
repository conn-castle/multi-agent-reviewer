package reviewer

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
)

var codexRolloutName = regexp.MustCompile(`^rollout-[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-([0-9a-f-]{36})\.jsonl$`)

// followCodexSessions discovers only sessions/YYYY/MM/DD/rollout-*.jsonl under
// a fresh invocation root. Parent/child metadata gates admission. It reuses the
// ordinary confined descriptors, diagnostic budgets, redaction and uploads;
// credentials and unrelated sessions never enter the evidence stream.
func (c *evidenceCapture) followCodexSessions(root string) func() {
	return c.followSessions(root, "sessions", Codex)
}

// Re-read a small first line on each admission attempt, without retaining raw
// prefixes across polls. An unfinished final header is a capture gap. Unexpected
// session bodies never enter evidence, even though they block certified totals.
func (c *evidenceCapture) selectCodexSession(s *diagnosticScope, file *os.File, name string) bool {
	c.mu.Lock()
	parent := c.codex.parent
	c.mu.Unlock()
	if s.codexPending == nil {
		s.codexPending = map[string]bool{}
	}
	s.codexPending[name] = true
	if parent == "" {
		return false
	}
	const headerLimit = 64 << 10
	raw, err := bufio.NewReader(io.NewSectionReader(file, 0, headerLimit+1)).ReadBytes('\n')
	defer func() {
		if s.codexHeader == nil {
			zero(raw)
		}
	}()
	if len(raw) > headerLimit {
		s.codexPending[name] = false
		s.gap("native Codex session metadata exceeds record limit")
		return false
	}
	if errors.Is(err, io.EOF) {
		return false
	}
	s.codexPending[name] = false
	if err != nil {
		s.gap("native Codex session metadata read failed")
		return false
	}
	var record struct {
		Type    string           `json:"type"`
		Payload codexSessionMeta `json:"payload"`
	}
	if json.Unmarshal(raw, &record) != nil || record.Type != "session_meta" {
		s.gap("native Codex session metadata invalid")
		return false
	}
	match := codexRolloutName.FindStringSubmatch(name)
	if len(match) != 2 || record.Payload.ID != match[1] {
		s.gap("native Codex session filename identity mismatch")
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !record.Payload.matches(parent) {
		c.codex.problem("unaccounted_session", false)
		return false
	}
	for _, prev := range c.codex.sessions {
		if prev.meta.ID == record.Payload.ID {
			c.gap("native Codex session identity reused")
			return false
		}
	}
	s.codexMeta, s.codexHeader = record.Payload, raw
	return true
}
