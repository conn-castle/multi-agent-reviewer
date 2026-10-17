package reviewer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// Muse emits this bootstrap trace independently of session logging (observed
// on 1.4.2-R4684.1 and 1.4.3-R5018.1 while MAR passed --no-session-log). 1.4.2
// rotated it near 2 MiB to numbered backups (observed .log.1 and .log.2); 1.4.3
// rotation was not observed. Session logs are collected separately below;
// settings and arbitrary native-reported workflow paths are excluded.
var museTraceName = regexp.MustCompile(`^(?P<source>cli-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.log)(?:\.[1-9][0-9]*)?$`)

func museDiagnostic(home string) DiagnosticSource {
	return DiagnosticSource{Root: home, Path: ".local/share/muse/local-tracing/bootstrap", Pattern: museTraceName, Stream: "muse-trace"}
}

// Discover only native session.jsonl files in a fresh invocation home. Reuse
// pinned directory descriptors, symlink rejection, byte/file/entry budgets,
// record screening and final draining from the ordinary diagnostic collector.
// Native-reported paths never become filesystem inputs.
func (c *evidenceCapture) followMuseSessions(home string) func() {
	root, err := openDiagnosticRoot(home)
	gap := func(reason string) { c.mu.Lock(); defer c.mu.Unlock(); c.gap(reason) }
	if err != nil {
		gap("native Muse session root could not be opened safely")
		return func() {}
	}
	tree := &diagnosticScope{root: root, dirs: map[string]*os.File{}, gap: gap}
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
					gap("native Muse session directory could not be opened safely")
					disabled = true
				}
				return
			}
			if _, err := dir.Seek(0, io.SeekStart); err != nil {
				gap("native Muse session directory rewind failed")
				disabled = true
				return
			}
			entries, err := dir.ReadDir(diagnosticEntryLimit + 1)
			if (err != nil && !errors.Is(err, io.EOF)) || len(entries) > diagnosticEntryLimit {
				gap("native Muse session directory entry limit or read failure")
				disabled = true
				return
			}
			// Directory order is filesystem-specific; a stable order keeps
			// admission before any unsafe sibling reproducible.
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, entry := range entries {
				name := entry.Name()
				next := filepath.Join(path, name)
				if name == "session.jsonl" && depth >= 4 {
					if !seen[next] {
						seen[next] = true
						if len(scopes) >= diagnosticFileLimit {
							gap("native Muse session source limit exceeded")
							disabled = true
							return
						}
						scopes = append(scopes, c.openDiagnosticScopes([]DiagnosticSource{{Root: home, Path: next, Stream: fmt.Sprintf("muse-session-%d", len(scopes)+1)}}, 0)...)
					}
					continue
				}
				allowed := depth < 3 && codexDatePart[depth].MatchString(name) || depth >= 3 && (codexThreadID.MatchString(name) || name == "subagent")
				if !allowed {
					continue
				}
				if !seen[next] {
					seen[next] = true
					c.mu.Lock()
					c.diagnosticEntries++
					exceeded := c.diagnosticEntries > diagnosticEntryLimit
					c.mu.Unlock()
					if exceeded || depth >= 12 {
						gap("native Muse session directory limit exceeded")
						disabled = true
						return
					}
				}
				visit(next, depth+1)
			}
		}
		visit(".local/share/muse/sessions", 0)
		for _, s := range scopes {
			c.scanDiagnosticScope(s, 0, final)
		}
	}
	return followDiagnosticScans(scan, func() {
		c.closeDiagnosticScopes(scopes)
		for _, d := range tree.dirs {
			d.Close()
		}
		root.Close()
	})
}
