package normalize

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// validateCodeSources links each Markdown code quote to a complete native
// Markdown code node, or to literal source text outside those nodes. A range
// cannot cut bytes out of an existing native code node. Goldmark supplies
// rendered code content, so Markdown delimiters and indentation can change.
func (v *findingValidator) validateCodeSources(e FindingSelection) error {
	source := v.source
	commentCode := markdownCode([]byte(e.Comment))
	if len(commentCode) != len(e.CodeSources) {
		return rejected("code_fidelity", "comment has %d Markdown code quote(s) but code_sources has %d range(s); link each quote in reading order to its complete native code or literal source text, and preserve the quoted code exactly", len(commentCode), len(e.CodeSources))
	}
	// Prose-only entries and legacy documents do not need a native parse.
	// Cache even an empty index so literal-code quotes reuse the same parse.
	if len(commentCode) == 0 {
		return nil
	}
	if !v.codeParsed {
		v.codeNodes = nativeCodeNodes(source)
		v.codeParsed = true
	}
	for i, ref := range e.CodeSources {
		if ref.Start < e.Start || ref.End <= ref.Start || ref.End > e.End || !utf8.Valid(source[ref.Start:ref.End]) {
			return rejected("code_fidelity", "code quote %d source range [%d,%d) must be a nonempty UTF-8 range inside selected passage [%d,%d)", i+1, ref.Start, ref.End, e.Start, e.End)
		}
		native := source[ref.Start:ref.End]
		var linked *nativeCodeNode
		for j := range v.codeNodes {
			node := &v.codeNodes[j]
			if node.start < 0 || ref.Start >= node.end || ref.End <= node.start {
				continue
			}
			if linked != nil {
				return rejected("code_fidelity", "code quote %d source range [%d,%d) spans multiple native code quotations; link it to one complete quotation", i+1, ref.Start, ref.End)
			}
			linked = node
		}
		if linked == nil {
			if bytes.Equal(native, commentCode[i]) {
				continue
			}
		} else if ref.Start <= linked.start && ref.End >= linked.end && bytes.Equal(linked.value, commentCode[i]) {
			// Compare complete content in its original Markdown context. The
			// raw range can include list/blockquote markers between lines, or
			// inline newlines that render as spaces; those are not code bytes.
			if ref.Start == linked.start && ref.End == linked.end {
				continue
			}
			parsed := markdownCode(native)
			if len(parsed) == 1 && bytes.Equal(parsed[0], linked.value) && onlyCodeAndWhitespace(native) {
				continue
			}
			return rejected("code_fidelity", "code quote %d source range [%d,%d) includes bytes outside its native Markdown code quotation; narrow the range to its complete code content (with optional Markdown delimiters) and exclude surrounding non-code text", i+1, ref.Start, ref.End)
		}
		if linked != nil && (ref.Start > linked.start || ref.End < linked.end) {
			return rejected("code_fidelity", "code quote %d source range [%d,%d) cuts bytes from a native Markdown code quotation; select its complete code content, or describe the concern in prose without quoting code", i+1, ref.Start, ref.End)
		}
		return rejected("code_fidelity", "code quote %d changes native source bytes [%d,%d); copy the original code exactly, including backslashes, and link that quote to its own source range", i+1, ref.Start, ref.End)
	}
	return nil
}

type nativeCodeNode struct {
	value []byte
	start int
	end   int
}

func nativeCodeNodes(source []byte) []nativeCodeNode {
	var nodes []nativeCodeNode
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if value, start, end, ok := codeContent(node, source); ok {
			nodes = append(nodes, nativeCodeNode{value: value, start: start, end: end})
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return nodes
}

func markdownCode(source []byte) [][]byte {
	var values [][]byte
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if value, _, _, ok := codeContent(node, source); ok {
			values = append(values, value)
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return values
}

func codeContent(node ast.Node, source []byte) ([]byte, int, int, bool) {
	switch code := node.(type) {
	case *ast.CodeSpan:
		var value []byte
		start, end := -1, -1
		for child := code.FirstChild(); child != nil; child = child.NextSibling() {
			segment := child.(*ast.Text).Segment
			if start < 0 {
				start = segment.Start
			}
			end = segment.Stop
			part := segment.Value(source)
			if len(part) > 0 && part[len(part)-1] == '\n' {
				part = part[:len(part)-1]
				if len(part) > 0 && part[len(part)-1] == '\r' {
					part = part[:len(part)-1]
				}
				value = append(value, part...)
				value = append(value, ' ')
			} else {
				value = append(value, part...)
			}
		}
		return value, start, end, true
	case *ast.CodeBlock:
		return blockCodeContent(code.Lines(), source)
	case *ast.FencedCodeBlock:
		return blockCodeContent(code.Lines(), source)
	}
	return nil, -1, -1, false
}

func blockCodeContent(lines *text.Segments, source []byte) ([]byte, int, int, bool) {
	if lines.Len() == 0 {
		return nil, -1, -1, true
	}
	return append([]byte(nil), lines.Value(source)...), lines.At(0).Start, lines.At(lines.Len() - 1).Stop, true
}

func onlyCodeAndWhitespace(source []byte) bool {
	outside := false
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch node.(type) {
			case *ast.CodeSpan, *ast.CodeBlock, *ast.FencedCodeBlock:
				return ast.WalkSkipChildren, nil
			case *ast.Document, *ast.Paragraph, *ast.TextBlock, *ast.Blockquote, *ast.List, *ast.ListItem:
				return ast.WalkContinue, nil
			case *ast.Text:
				if strings.TrimSpace(string(node.(*ast.Text).Segment.Value(source))) != "" {
					outside = true
				}
			default:
				outside = true
			}
		}
		return ast.WalkContinue, nil
	})
	return !outside
}

// Goldmark identifies raw HTML nodes; inspect only those nodes for HTML code
// tags. Plain comparisons such as "x < y" remain Markdown text.
var rawCodeTag = regexp.MustCompile(`(?i)</?(?:code|pre)(?:[\t\n\r\f />])`)

func hasRawHTMLCode(comment string) bool {
	source := []byte(comment)
	found := false
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.RawHTML:
			found = rawCodeTag.Match(n.Segments.Value(source))
		case *ast.HTMLBlock:
			if n.HTMLBlockType != ast.HTMLBlockType2 { // HTML comments are not rendered code.
				found = rawCodeTag.Match(htmlBlockSource(n, source))
			}
		}
		if found {
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}
