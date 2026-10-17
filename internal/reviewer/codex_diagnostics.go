package reviewer

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var codexRolloutName = regexp.MustCompile(`^rollout-[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-([0-9a-f-]{36})\.jsonl$`)
var codexDatePart = []*regexp.Regexp{regexp.MustCompile(`^[0-9]{4}$`), regexp.MustCompile(`^[0-9]{2}$`), regexp.MustCompile(`^[0-9]{2}$`)}

// followCodexSessions discovers only sessions/YYYY/MM/DD/rollout-*.jsonl under
// a fresh invocation root. Parent/child metadata gates admission. It reuses the
// ordinary confined descriptors, diagnostic budgets, redaction and uploads;
// credentials and unrelated sessions never enter the evidence stream.
func (c *evidenceCapture) followCodexSessions(root string) func() {
	rootFile, err := openDiagnosticRoot(root)
	if err != nil {
		c.mu.Lock()
		c.gap("native Codex session root could not be opened safely")
		c.mu.Unlock()
		return func() {}
	}
	gap := func(reason string) { c.mu.Lock(); defer c.mu.Unlock(); c.gap(reason) }
	tree := &diagnosticScope{root: rootFile, dirs: map[string]*os.File{}, gap: gap}
	var scopes []*diagnosticScope
	seen := map[string]bool{}
	disabled := false
	scan := func(final bool) {
		var visit func(string, int)
		visit = func(path string, depth int) {
			if disabled {
				return
			}
			dir, err := tree.directoryAt(path)
			if err != nil {
				if !os.IsNotExist(err) {
					gap("native Codex session directory changed or could not be opened safely")
					disabled = true
				}
				return
			}
			if _, err = dir.Seek(0, io.SeekStart); err != nil {
				gap("native Codex session directory rewind failed")
				disabled = true
				return
			}
			entries, err := dir.ReadDir(diagnosticEntryLimit + 1)
			if (err != nil && !errors.Is(err, io.EOF)) || len(entries) > diagnosticEntryLimit {
				gap("native Codex session directory entry limit or read failure")
				disabled = true
				return
			}
			for _, e := range entries {
				if !codexDatePart[depth].MatchString(e.Name()) {
					continue
				}
				next := filepath.Join(path, e.Name())
				if !seen[next] {
					c.mu.Lock()
					c.diagnosticEntries++
					exceeded := c.diagnosticEntries > diagnosticEntryLimit
					c.mu.Unlock()
					if exceeded {
						gap("native diagnostic cumulative directory entry limit exceeded")
						disabled = true
						return
					}
					seen[next] = true
					if depth == 2 {
						if len(scopes) >= diagnosticFileLimit {
							gap("native diagnostic source limit exceeded")
							disabled = true
							return
						}
						scopes = append(scopes, c.openDiagnosticScopes([]DiagnosticSource{{Root: root, Path: next, Pattern: codexRolloutName, Stream: "diagnostic", Optional: true, codexReview: true}}, 0)...)
					}
				}
				if depth < 2 {
					visit(next, depth+1)
				}
			}
		}
		visit("sessions", 0)
		for _, s := range scopes {
			c.scanDiagnosticScope(s, 0, final)
		}
	}
	return followDiagnosticScans(scan, func() {
		c.closeDiagnosticScopes(scopes)
		for _, d := range tree.dirs {
			d.Close()
		}
		rootFile.Close()
	})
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
