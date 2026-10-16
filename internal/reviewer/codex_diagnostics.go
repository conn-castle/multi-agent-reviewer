package reviewer

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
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
	scan(false)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			c.closeDiagnosticScopes(scopes)
			for _, d := range tree.dirs {
				d.Close()
			}
			rootFile.Close()
		}()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				scan(false)
			case <-stop:
				scan(true)
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop); <-done }) }
}

// Metadata decisions are bounded by the directory entry budget. Keep completed
// rejections and incremental unfinished headers so polling never spends the same
// bytes again. Candidates still pass safe open/stat checks on every scan.
type codexSessionCandidate struct {
	info os.FileInfo
	raw  []byte
	done bool
}

func (c *evidenceCapture) selectCodexSession(s *diagnosticScope, file *os.File, name string) bool {
	info, err := file.Stat()
	if err != nil {
		s.gap("native Codex session metadata stat failed")
		return false
	}
	if s.codexCandidates == nil {
		s.codexCandidates = map[string]*codexSessionCandidate{}
	}
	candidate := s.codexCandidates[name]
	if candidate != nil {
		if !os.SameFile(candidate.info, info) || info.Size() < candidate.info.Size() || (info.Size() == candidate.info.Size() && !info.ModTime().Equal(candidate.info.ModTime())) {
			s.gap("native Codex session metadata file changed")
			candidate.done = true
			candidate.info = info
			zero(candidate.raw)
			candidate.raw = nil
			return false
		}
		unchanged := info.Size() == candidate.info.Size()
		candidate.info = info
		if candidate.done || unchanged {
			return false
		}
	} else {
		candidate = &codexSessionCandidate{info: info}
		s.codexCandidates[name] = candidate
	}
	c.mu.Lock()
	if c.codex.parent == "" {
		c.mu.Unlock()
		// No decision yet: permit selection after stdout supplies the parent.
		delete(s.codexCandidates, name)
		return false
	}
	remaining := int64(diagnosticByteLimit) - c.diagnosticBytes
	if remaining <= 0 {
		c.mu.Unlock()
		s.gap("native diagnostic cumulative byte limit exceeded")
		candidate.done = true
		zero(candidate.raw)
		candidate.raw = nil
		return false
	}
	limit := int64(diagnosticRecordScan + 1 - len(candidate.raw))
	if limit > remaining {
		limit = remaining
	}
	c.diagnosticBytes += limit
	c.mu.Unlock()
	raw, err := bufio.NewReader(io.NewSectionReader(file, int64(len(candidate.raw)), limit)).ReadBytes('\n')
	c.mu.Lock()
	c.diagnosticBytes -= limit - int64(len(raw))
	c.mu.Unlock()
	// A growing file may have overwritten the unfinished prefix in place.
	// Verify it once, when the header completes, before trusting cached identity.
	// These bytes were already charged; this bounded verification does not
	// consume the diagnostic allowance again or run on unchanged polls.
	if err == nil && len(candidate.raw) > 0 {
		current := make([]byte, len(candidate.raw))
		_, verifyErr := file.ReadAt(current, 0)
		matches := verifyErr == nil && bytes.Equal(current, candidate.raw)
		zero(current)
		if !matches {
			candidate.done = true
			zero(candidate.raw)
			candidate.raw = nil
			zero(raw)
			s.gap("native Codex session metadata prefix changed or could not be verified")
			return false
		}
	}
	exhausted := int64(len(raw)) == remaining
	candidate.raw = append(candidate.raw, raw...)
	zero(raw)
	raw = candidate.raw
	if len(raw) > diagnosticRecordScan {
		s.gap("native Codex session metadata exceeds record limit")
		candidate.done = true
	} else if errors.Is(err, io.EOF) {
		if exhausted {
			s.gap("native diagnostic cumulative byte limit exceeded")
			candidate.done = true
		}
		if !candidate.done {
			return false
		}
	} else if err != nil {
		s.gap("native Codex session metadata read failed")
		candidate.done = true
	} else {
		candidate.done = true
		// Only admitted metadata is passed to the existing redacting writer below.
		defer func() {
			if s.codexHeader == nil {
				zero(candidate.raw)
				candidate.raw = nil
			}
		}()
	}
	if err != nil || len(raw) > diagnosticRecordScan {
		zero(candidate.raw)
		candidate.raw = nil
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
	if !record.Payload.matches(c.codex.parent) {
		c.codex.problem("unaccounted_session", false)
		return false
	}
	for _, prev := range c.codex.sessions {
		if prev.meta.ID == record.Payload.ID {
			c.gap("native Codex session identity reused")
			return false
		}
	}
	s.codexMeta = record.Payload
	s.codexHeader = raw
	return true
}
