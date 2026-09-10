package normalize

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// SourceSelection contains no model-authored finding body. Every segment extends
// from its start to the next start (or EOF); only the host slices source bytes.
type SourceSelection struct {
	StartLine   int    `json:"start_line"`
	StartAnchor string `json:"start_anchor"`
	Kind        string `json:"kind"`
	Reason      string `json:"reason"`
	Path        string `json:"path"`
	Line        int    `json:"line"`
	Side        Side   `json:"side"`
	Quote       string `json:"quote"`
}

type sourceLine struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
}

func sourceLines(body []byte) []sourceLine {
	var lines []sourceLine
	for len(body) > 0 {
		n := bytes.IndexByte(body, '\n')
		if n < 0 {
			n = len(body) - 1
		}
		lines = append(lines, sourceLine{Number: len(lines) + 1, Text: string(body[:n+1])})
		body = body[n+1:]
	}
	return lines
}

func sourceLineTexts(body []byte) []string {
	lines := sourceLines(body)
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.Text
	}
	return out
}

func selectedFindings(source ProviderSource, selections []SourceSelection) ([]SourceFinding, error) {
	lines := sourceLines(source.Body)
	starts := make([]int, len(lines))
	for i := 1; i < len(lines); i++ {
		starts[i] = starts[i-1] + len(lines[i-1].Text)
	}
	boundaries := make([]int, len(selections)+1)
	boundaries[len(selections)] = len(source.Body)
	for i, s := range selections {
		invalid := func(reason string) ([]SourceFinding, error) {
			return nil, classified(reviewer.InvalidOutput, "extract", fmt.Sprintf("source selection %d: %s; source=%s", i+1, reason, sha256Hex(source.Body)))
		}
		if s.StartLine < 1 || s.StartLine > len(lines) {
			return invalid("line outside retained source")
		}
		line := lines[s.StartLine-1].Text
		at := 0
		if s.StartAnchor != "" {
			if len(s.StartAnchor) > 1024 || strings.ContainsAny(s.StartAnchor, "\r\n") {
				return invalid("boundary anchor must match exactly once within its source line")
			}
			at = strings.Index(line, s.StartAnchor)
			if at < 0 || strings.Contains(line[at+1:], s.StartAnchor) {
				return invalid("boundary anchor must match exactly once within its source line")
			}
		}
		boundaries[i] = starts[s.StartLine-1] + at
		if (i == 0 && boundaries[i] != 0) || (i > 0 && boundaries[i] <= boundaries[i-1]) {
			return invalid("boundaries must start at byte zero and increase strictly")
		}
	}
	segments := make([]SourceSegment, len(selections))
	for i, s := range selections {
		segments[i] = SourceSegment{Text: string(source.Body[boundaries[i]:boundaries[i+1]]), Kind: s.Kind, Reason: s.Reason, Path: s.Path, Line: s.Line, Side: s.Side, Quote: s.Quote}
	}
	return sourceFindings(source, segments)
}
