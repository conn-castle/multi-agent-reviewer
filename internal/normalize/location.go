package normalize

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// A correction requires one unique exact quoted code line on the SAME file
// and side. Never choose a nearby line or borrow a duplicate's location.
func resolveFinding(f *SourceFinding, diff []byte, m Membership) {
	f.Resolved = nil
	if f.Path == "" {
		f.Placement = "general finding; no source path was supplied."
		return
	}
	path := f.Path
	prefixReason := ""
	if strings.HasPrefix(path, "./") {
		prefixReason = "; leading ./ mapped to repository path"
	}
	path = strings.TrimPrefix(path, "./")
	for _, root := range []string{"/work/checkout/", "/checkout/"} {
		if strings.HasPrefix(path, root) {
			path = strings.TrimPrefix(path, root)
			prefixReason = "; known container checkout root mapped to repository path"
			break
		}
	}
	if artifacts.ValidRelativePath(path) != nil || len(path) > MaxPathBytes || f.Line < 0 || f.Line > MaxLine || (f.Side != "" && f.Side != SideLeft && f.Side != SideRight) {
		f.Placement = "native location could not be safely resolved to the reviewed repository; original comment retained."
		return
	}
	located := *f
	located.Path = path
	if located.Quote != "" && !strings.Contains(located.Text, located.Quote) {
		located.Quote = ""
	}
	resolveLocatedFinding(&located, diff, m)
	f.Resolved, f.Placement = located.Resolved, located.Placement
	if path != f.Path && f.Resolved != nil {
		f.Placement += prefixReason
	}
}

func resolveLocatedFinding(f *SourceFinding, diff []byte, m Membership) {
	if f.Side == "" && f.Path != "" {
		// No side in native prose: require a unique quote on one side,
		// rather than guessing RIGHT merely to obtain an inline comment.
		left, right := *f, *f
		left.Side, right.Side = SideLeft, SideRight
		left.Line, right.Line = 0, 0
		resolveLocatedFinding(&left, diff, m)
		resolveLocatedFinding(&right, diff, m)
		f.Placement = "native finding omitted diff side; no unique quoted-code anchor in reviewed diff."
		if left.Resolved != nil && right.Resolved == nil {
			f.Resolved, f.Placement = left.Resolved, left.Placement
		}
		if right.Resolved != nil && left.Resolved == nil {
			f.Resolved, f.Placement = right.Resolved, right.Placement
		}
		return
	}
	originalPostable := m.Contains(f.Path, f.Side, f.Line)
	if originalPostable {
		f.Resolved = &InlineComment{Path: f.Path, Line: f.Line, Side: f.Side}
		f.Placement = "original source location is in reviewed diff"
	}
	if !originalPostable {
		f.Placement = "general finding; no source location was supplied."
	}
	if f.Path == "" {
		return
	}
	if !originalPostable {
		f.Placement = fmt.Sprintf("original location `%s:%d` (%s) is outside the postable reviewed diff; no verified correction.", f.Path, f.Line, f.Side)
	}
	if f.Quote == "" || strings.Contains(f.Quote, "\n") {
		return
	}
	files, _, err := gitdiff.Parse(bytes.NewReader(stripBinaryPayloads(diff)))
	if err != nil {
		return
	}
	var matches []InlineComment
	var callPattern *regexp.Regexp
	if symbolQuote.MatchString(f.Quote) {
		callPattern = regexp.MustCompile(`\b` + regexp.QuoteMeta(f.Quote) + `\s*\(`)
	}
	for _, file := range files {
		if file == nil || (file.NewName != f.Path && file.OldName != f.Path) {
			continue
		}
		for _, frag := range file.TextFragments {
			old, newLine := frag.OldPosition, frag.NewPosition
			for _, line := range frag.Lines {
				// Only an exact code-line quote can override an already-postable
				// native anchor. A function-name heuristic is weaker evidence.
				if quoteMatches(line.Line, f.Quote, callPattern, !originalPostable) {
					candidate := InlineComment{Path: githubChangedPath(file), Side: f.Side}
					if f.Side == SideRight && line.Op != gitdiff.OpDelete {
						candidate.Line = int(newLine)
					}
					if f.Side == SideLeft && line.Op == gitdiff.OpDelete {
						candidate.Line = int(old)
					}
					if m.Contains(candidate.Path, candidate.Side, candidate.Line) {
						matches = append(matches, candidate)
					}
				}
				if line.Op != gitdiff.OpAdd {
					old++
				}
				if line.Op != gitdiff.OpDelete {
					newLine++
				}
			}
		}
	}
	if len(matches) == 1 {
		f.Resolved = &matches[0]
		f.Placement = "unique quoted code matched reviewed diff"
	}
}

var symbolQuote = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{2,}$`)

func sourceQuoteMatches(line, quote string) bool {
	var pattern *regexp.Regexp
	if symbolQuote.MatchString(quote) {
		pattern = regexp.MustCompile(`\b` + regexp.QuoteMeta(quote) + `\s*\(`)
	}
	return quoteMatches(line, quote, pattern, true)
}

func quoteMatches(line, quote string, pattern *regexp.Regexp, allowSymbol bool) bool {
	if strings.TrimSpace(line) == strings.TrimSpace(quote) {
		return true
	}
	if !allowSymbol || pattern == nil || quote == "New" || quote == "Error" {
		return false
	}
	// A quoted function name is evidence only at an actual call/definition,
	// not a mention in a comment or an arbitrary nearby changed line.
	if commentLine(line) {
		return false
	}
	return pattern.MatchString(line)
}

func commentLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(trimmed, "//"), strings.HasPrefix(trimmed, "/*"):
		return true
	case strings.HasPrefix(trimmed, "#"):
		return !preprocessorLine(trimmed)
	case strings.HasPrefix(trimmed, "--"):
		rest := trimmed[2:]
		return rest == "" || rest[0] == ' ' || rest[0] == '\t'
	case strings.HasPrefix(trimmed, "*"):
		rest := trimmed[1:]
		return rest == "" || rest[0] == ' ' || rest[0] == '\t'
	}
	return false
}

func preprocessorLine(trimmed string) bool {
	rest := strings.TrimLeft(trimmed[1:], " \t")
	for _, directive := range []string{"define", "include", "ifdef", "ifndef", "if", "elif", "else", "endif", "pragma", "error", "warning", "undef", "line", "using", "import"} {
		if rest != directive && !strings.HasPrefix(rest, directive) {
			continue
		}
		if len(rest) > len(directive) {
			next := rest[len(directive)]
			if next == '_' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' || next >= '0' && next <= '9' {
				continue
			}
		}
		switch directive {
		case "error", "warning", "if", "else", "import", "line":
			if strings.Contains(rest[len(directive):], "(") {
				return false
			}
		}
		return true
	}
	return false
}
