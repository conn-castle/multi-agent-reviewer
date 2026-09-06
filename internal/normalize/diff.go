package normalize

import (
	"bytes"
	"fmt"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type hunkLines struct {
	side         Side
	start, count int64
}

// Membership is the set of (path, side, line) locations that appear in a
// supplied diff hunk. Binary, mode-only, and no-hunk changes contribute no
// commentable lines. GitHub's changed path is the new path, or the old path
// for a deletion.
type Membership struct {
	lines map[string][]hunkLines
}

// ParseMembership parses a git unified diff and records exact hunk line
// membership. A malformed or truncated diff is a verification failure.
func ParseMembership(diff []byte) (Membership, error) {
	if int64(len(diff)) > DiffLimitBytes {
		return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff exceeds the size limit")
	}
	files, preamble, err := gitdiff.Parse(bytes.NewReader(stripBinaryPayloads(diff)))
	if err != nil || preamble != "" {
		return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be parsed")
	}
	if len(files) == 0 && len(bytes.TrimSpace(diff)) > 0 {
		return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be parsed")
	}
	out := Membership{lines: make(map[string][]hunkLines)}
	for _, file := range files {
		if file == nil {
			return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be parsed")
		}
		path := githubChangedPath(file)
		if path == "" || path == "/dev/null" {
			continue
		}
		for _, frag := range file.TextFragments {
			if frag == nil {
				return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be parsed")
			}
			if err := frag.Validate(); err != nil {
				return Membership{}, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be parsed")
			}
			// RIGHT includes all new-file hunk lines (additions and context).
			if frag.NewLines > 0 {
				out.lines[path] = append(out.lines[path], hunkLines{SideRight, frag.NewPosition, frag.NewLines})
			}
			// LEFT includes deletion runs only, never unchanged context.
			oldLine := frag.OldPosition
			for i := 0; i < len(frag.Lines); i++ {
				switch frag.Lines[i].Op {
				case gitdiff.OpDelete:
					start := oldLine
					oldLine++
					for i+1 < len(frag.Lines) && frag.Lines[i+1].Op == gitdiff.OpDelete {
						i++
						oldLine++
					}
					out.lines[path] = append(out.lines[path], hunkLines{SideLeft, start, oldLine - start})
				case gitdiff.OpContext:
					oldLine++
				}
			}
		}
	}
	return out, nil
}

// Contains reports whether path/side/line appears in a supplied diff hunk.
func (m Membership) Contains(path string, side Side, line int) bool {
	if line < 1 {
		return false
	}
	for _, span := range m.lines[path] {
		if side == span.side && span.start > 0 && int64(line) >= span.start && int64(line)-span.start < span.count {
			return true
		}
	}
	return false
}

func stripBinaryPayloads(diff []byte) []byte {
	if !bytes.Contains(diff, []byte("GIT binary patch")) {
		return diff
	}
	lines := bytes.SplitAfter(diff, []byte("\n"))
	var out []byte
	skipping := false
	for _, line := range lines {
		if bytes.HasPrefix(line, []byte("diff --git ")) {
			skipping = false
		}
		if skipping {
			continue
		}
		if bytes.HasPrefix(line, []byte("GIT binary patch")) {
			out = append(out, []byte("Binary files differ\n")...)
			skipping = true
			continue
		}
		out = append(out, line...)
	}
	return out
}

func githubChangedPath(file *gitdiff.File) string {
	if file.IsDelete {
		return file.OldName
	}
	if file.NewName != "" && file.NewName != "/dev/null" {
		return file.NewName
	}
	return file.OldName
}

func findingID(index int) string {
	return fmt.Sprintf("f%d", index+1)
}
