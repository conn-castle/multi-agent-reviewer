package findings

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// FindingSelection is one accepted tool entry. Offsets address the immutable
// native Markdown; its bytes are not copied here and are rebuilt on read.
type FindingSelection struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Start   int    `json:"start_index"`
	End     int    `json:"end_index"`
	Comment string `json:"comment,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Side    Side   `json:"side,omitempty"`
	Quote   string `json:"quote,omitempty"`
	// CodeSources link each Markdown code span/block in Comment, in reading
	// order, to exact UTF-8 byte ranges in the selected native passage.
	CodeSources []CodeSource `json:"code_sources,omitempty"`
}

type CodeSource struct {
	Start int `json:"start_index"`
	End   int `json:"end_index"`
}

// UnmarshalJSON keeps source offsets as explicit input, rather than allowing
// encoding/json to turn missing/null integers into zero or overwrite duplicates.
func (r *CodeSource) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("code source must be an object")
	}
	var parsed CodeSource
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return fmt.Errorf("code source field is invalid")
		}
		if seen[key] {
			return fmt.Errorf("code source field %q appears more than once", key)
		}
		seen[key] = true
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return fmt.Errorf("code source field %q is invalid: %w", key, err)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("code source field %q must not be null", key)
		}
		var target *int
		switch key {
		case "start_index":
			target = &parsed.Start
		case "end_index":
			target = &parsed.End
		default:
			return fmt.Errorf("unknown code source field %q", key)
		}
		if err := json.Unmarshal(value, target); err != nil {
			return fmt.Errorf("code source field %q must be an integer", key)
		}
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return fmt.Errorf("code source object is incomplete")
	}
	if !seen["start_index"] || !seen["end_index"] {
		return fmt.Errorf("code source requires start_index and end_index")
	}
	*r = parsed
	return nil
}

// FindingDocument is the finding tool state and, once complete, the durable
// normalization result. NextID is a persisted counter, so removed IDs never recur.
type FindingDocument struct {
	Version      string             `json:"version"`
	SourceSHA256 string             `json:"source_sha256"`
	NextID       int                `json:"next_id"`
	Complete     bool               `json:"complete"`
	Selections   []FindingSelection `json:"selections"`
}

// findingValidator shares the native code index across all checks of one
// immutable source. Its lifetime is one CLI invocation or document validation.
type findingValidator struct {
	source     []byte
	codeNodes  []nativeCodeNode
	codeParsed bool
}

// A published comment also carries host attribution and placement notes;
// leave the same room the published review reserves for host-owned text.
const findingCommentLimitBytes = MaxInlineBodyBytes - PublicationReserveBytes

const entryIDPrefix = "entry-"

// toolError is the structured failure printed to the agent. Constraint names
// the rule that failed; Conflicts lists entries the agent must inspect.
type toolError struct {
	Constraint string   `json:"constraint"`
	Message    string   `json:"error"`
	Conflicts  []string `json:"conflicts,omitempty"`
}

func (e *toolError) Error() string { return e.Message }

func rejected(constraint, format string, args ...any) *toolError {
	return &toolError{Constraint: constraint, Message: fmt.Sprintf(format, args...)}
}

// RunFindingTool runs the provider-neutral local CLI. Input and state paths are
// supplied by MAR for this isolated call, not selected by the agent's arguments.
func RunFindingTool(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if err := runFindingTool(args, stdin, stdout, getenv); err != nil {
		failure := &toolError{Constraint: "session", Message: reviewer.FailureMessage(err)}
		errors.As(err, &failure)
		_ = json.NewEncoder(stdout).Encode(struct {
			OK bool `json:"ok"`
			*toolError
		}{false, failure})
		return 1
	}
	return 0
}

func runFindingTool(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") ||
		len(args) == 2 && (args[1] == "--help" || args[1] == "-h") && (args[0] == "add" || args[0] == "list" || args[0] == "remove" || args[0] == "finish") {
		_, err := io.WriteString(stdout, findingToolHelp)
		return err
	}
	if len(args) == 0 {
		return rejected("usage", "use reviewer findings add|list|remove|finish; run reviewer findings --help for the contract")
	}
	removeID := ""
	switch args[0] {
	case "add", "list", "finish":
		if len(args) != 1 {
			return rejected("usage", "%s takes no arguments; run reviewer findings --help for the contract", args[0])
		}
	case "remove":
		fs := flag.NewFlagSet("findings remove", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		id := fs.String("id", "", "accepted entry ID")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *id == "" {
			return rejected("usage", "remove requires --id ID from reviewer findings list")
		}
		removeID = *id
	default:
		return rejected("usage", "unknown command %q; use add, list, remove, or finish", args[0])
	}
	sourcePath, statePath := getenv("MAR_FINDINGS_SOURCE"), getenv("MAR_FINDINGS_STATE")
	if sourcePath == "" || statePath == "" {
		return rejected("session", "finding tool requires a MAR Normalize session (MAR_FINDINGS_SOURCE and MAR_FINDINGS_STATE)")
	}
	source, err := readBoundedFile(sourcePath, ModelInputLimitBytes, "native review")
	if err != nil {
		return rejected("session", "%s", reviewer.FailureMessage(err))
	}
	if err := validateSource(source); err != nil {
		return rejected("session", "%s", reviewer.FailureMessage(err))
	}
	validator := findingValidator{source: source}
	var input []byte
	if args[0] == "add" {
		input, err = io.ReadAll(io.LimitReader(stdin, ModelInputLimitBytes+1))
		if err != nil {
			return rejected("input", "cannot read stdin")
		}
		if len(input) > ModelInputLimitBytes {
			return rejected("input", "stdin exceeds %d bytes", ModelInputLimitBytes)
		}
	}
	lock, err := os.OpenFile(statePath+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return rejected("session", "cannot lock finding state")
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return rejected("session", "cannot lock finding state")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	doc := FindingDocument{Version: NormalizationSchemaVersion, SourceSHA256: sha256Hex(source), NextID: 1, Selections: []FindingSelection{}}
	if _, err := os.Lstat(statePath); err == nil {
		raw, err := readBoundedFile(statePath, OutputLimitBytes, "finding state")
		if err != nil {
			return rejected("state", "%s", reviewer.FailureMessage(err))
		}
		if err := strictFindingJSON(raw, &doc); err != nil {
			return rejected("state", "saved finding state is invalid and was not changed")
		}
		if err := validator.validateDocument(doc, false, NormalizationSchemaVersion); err != nil {
			return rejected("state", "saved finding state is invalid and was not changed: %s", reviewer.FailureMessage(err))
		}
	} else if !os.IsNotExist(err) {
		return rejected("session", "cannot inspect finding state")
	}
	var response map[string]any
	switch args[0] {
	case "add":
		entry, unchanged, err := validator.addEntry(&doc, input)
		if err != nil {
			return err
		}
		if unchanged {
			return writeToolResponse(stdout, entryResponse(doc, entry, true))
		}
		response = entryResponse(doc, entry, false)
	case "remove":
		at := -1
		for i, s := range doc.Selections {
			if s.ID == removeID {
				at = i
			}
		}
		if at < 0 {
			return rejected("not_found", "entry %s does not exist; run reviewer findings list", removeID)
		}
		doc.Selections = append(doc.Selections[:at], doc.Selections[at+1:]...)
		doc.Complete = false
		response = map[string]any{"ok": true, "removed": removeID}
	case "list":
		return writeToolResponse(stdout, map[string]any{"ok": true, "complete": doc.Complete, "entries": listEntries(doc), "uncovered": uncoveredText(source, doc.Selections)})
	case "finish":
		if gaps := uncoveredText(source, doc.Selections); len(gaps) != 0 {
			return rejected("coverage", "%d review passage(s) are not accounted for, first at [%d,%d); run reviewer findings list, then add each remaining finding or mark non-finding text as context with a reason", len(gaps), gaps[0].Start, gaps[0].End)
		}
		doc.Complete = true
		response = map[string]any{"ok": true, "complete": true}
	}
	if err := validator.validateDocument(doc, false, NormalizationSchemaVersion); err != nil {
		return rejected("state", "%s", reviewer.FailureMessage(err))
	}
	body, err := json.Marshal(doc)
	if err != nil || len(body) > OutputLimitBytes {
		return rejected("state", "finding state would exceed %d bytes", OutputLimitBytes)
	}
	if reviewer.ContainsCredential(body) || credentialInModelJSON(body) {
		return rejected("credential", "submission appears to contain a credential; remove it from comment, reason, path, or quote")
	}
	file, err := os.CreateTemp(filepath.Dir(statePath), ".findings-")
	if err != nil {
		return rejected("session", "cannot write finding state")
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return rejected("session", "cannot write finding state")
	}
	if err := os.Rename(file.Name(), statePath); err != nil {
		return rejected("session", "cannot publish finding state")
	}
	return writeToolResponse(stdout, response)
}

// addEntry validates one submission and appends it to doc. An exact repeat of
// an accepted entry returns that entry as unchanged and leaves doc untouched.
func (v *findingValidator) addEntry(doc *FindingDocument, input []byte) (FindingSelection, bool, error) {
	source := v.source
	entry, body, err := decodeAddRequest(input)
	if err != nil {
		return FindingSelection{}, false, err
	}
	if err := validateRange(source, entry); err != nil {
		return FindingSelection{}, false, err
	}
	if want := string(source[entry.Start:entry.End]); body != want {
		at := 0
		for at < len(body) && at < len(want) && body[at] == want[at] {
			at++
		}
		return FindingSelection{}, false, rejected("body", "body does not equal source bytes [%d,%d): first difference at source byte %d (body is %d bytes, range is %d bytes); indices count UTF-8 bytes, not characters, and body must match exactly, including whitespace and newlines", entry.Start, entry.End, entry.Start+at, len(body), len(want))
	}
	// Current location semantics: a named location is new code unless the
	// review explicitly places it on deleted or previous code.
	if entry.Kind == "finding" && entry.Path != "" && entry.Side == "" {
		entry.Side = SideRight
	}
	if err := v.validateEntry(entry); err != nil {
		return FindingSelection{}, false, err
	}
	for _, prior := range doc.Selections {
		candidate := entry
		candidate.ID = prior.ID
		if reflect.DeepEqual(candidate, prior) {
			return prior, true, nil
		}
	}
	if conflicts := contextConflicts(doc.Selections, entry); len(conflicts) != 0 {
		message := fmt.Sprintf("context [%d,%d) overlaps accepted entries %s; context may not cover a finding or other context, so narrow its range or remove the conflicting entry with reviewer findings remove --id ID", entry.Start, entry.End, strings.Join(conflicts, ", "))
		if entry.Kind == "finding" {
			message = fmt.Sprintf("finding [%d,%d) overlaps context entries %s; remove that context with reviewer findings remove --id ID, add the finding, then re-add context for text outside it", entry.Start, entry.End, strings.Join(conflicts, ", "))
		}
		return FindingSelection{}, false, &toolError{Constraint: "context_conflict", Message: message, Conflicts: conflicts}
	}
	entry.ID = fmt.Sprintf("%s%d", entryIDPrefix, doc.NextID)
	doc.NextID++
	doc.Selections = append(doc.Selections, entry)
	doc.Complete = false
	return entry, false, nil
}

// decodeAddRequest reads exactly one JSON object with known, non-null,
// correctly typed fields. Duplicate keys are rejected rather than resolved.
func decodeAddRequest(raw []byte) (FindingSelection, string, error) {
	invalid := func(format string, args ...any) (FindingSelection, string, error) {
		return FindingSelection{}, "", rejected("input", format, args...)
	}
	if !utf8.Valid(raw) {
		return invalid("stdin is not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return invalid("stdin must be one JSON object; run reviewer findings --help for examples")
	}
	var entry FindingSelection
	var body string
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return invalid("stdin must be one JSON object")
		}
		if seen[key] {
			return invalid("field %q appears more than once", key)
		}
		seen[key] = true
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return invalid("field %q is not valid JSON", key)
		}
		if string(value) == "null" {
			return invalid("field %q must not be null; omit optional fields instead", key)
		}
		var target any
		expected := "a string"
		switch key {
		case "kind":
			target = &entry.Kind
		case "start_index":
			target, expected = &entry.Start, "an integer"
		case "end_index":
			target, expected = &entry.End, "an integer"
		case "body":
			target = &body
		case "comment":
			target = &entry.Comment
		case "reason":
			target = &entry.Reason
		case "path":
			target = &entry.Path
		case "line":
			target, expected = &entry.Line, "an integer"
		case "side":
			target = &entry.Side
		case "quote":
			target = &entry.Quote
		case "code_sources":
			target, expected = &entry.CodeSources, "an array of source byte ranges"
		default:
			return invalid("unknown field %q; allowed fields are kind, start_index, end_index, body, comment, reason, path, line, side, quote, code_sources", key)
		}
		// encoding/json rejects fractions, exponents and overflow for int.
		decodeErr := json.Unmarshal(value, target)
		if decodeErr != nil {
			if key == "code_sources" {
				return invalid("field %q: %s", key, decodeErr)
			}
			return invalid("field %q must be %s", key, expected)
		}
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return invalid("stdin must be one JSON object")
	}
	if _, err := d.Token(); err != io.EOF {
		return invalid("stdin must contain exactly one JSON object; remove trailing data")
	}
	for _, key := range []string{"kind", "start_index", "end_index", "body"} {
		if !seen[key] {
			return invalid("missing required field %q", key)
		}
	}
	if seen["line"] && entry.Line < 1 {
		return invalid("line must be a positive code line number")
	}
	if body == "" {
		return invalid("body must be nonempty")
	}
	if len(entry.CodeSources) == 0 {
		entry.CodeSources = nil // Match the form persisted by omitempty for stable IDs.
	}
	return entry, body, nil
}

func validateSource(source []byte) error {
	return validateSourceForOperation(source, OpNormalize)
}

func validateSourceForOperation(source []byte, op Operation) error {
	if strings.TrimSpace(string(source)) == "" {
		return classified(reviewer.InvalidRequest, op.phase(), "native review is empty; an empty review is invalid input, not a review without findings")
	}
	if !utf8.Valid(source) {
		return classified(reviewer.InvalidRequest, op.phase(), "native review is not valid UTF-8")
	}
	return screenModelInput(source, op, "native review")
}

func validateRange(source []byte, e FindingSelection) error {
	if e.Start < 0 || e.End <= e.Start || e.End > len(source) {
		return rejected("range", "start_index %d and end_index %d must satisfy 0 <= start_index < end_index <= %d (source length in UTF-8 bytes)", e.Start, e.End, len(source))
	}
	text := source[e.Start:e.End]
	// The whole source is valid UTF-8, so an invalid slice splits a character.
	if !utf8.Valid(text) {
		return rejected("range", "[%d,%d) splits a UTF-8 character; indices must fall on character boundaries", e.Start, e.End)
	}
	if strings.TrimSpace(string(text)) == "" {
		return rejected("range", "[%d,%d) contains only whitespace; whitespace needs no entry", e.Start, e.End)
	}
	return nil
}

// validateEntry applies the same rules at add and when reading a stored
// result, so a hand-edited artifact cannot bypass add-time checks.
func (v *findingValidator) validateEntry(e FindingSelection) error {
	return v.validateEntryWithFindingCheck(e, func(e FindingSelection) error {
		if err := validateComment(e.Comment); err != nil {
			return err
		}
		return v.validateCodeSources(e)
	})
}

func (v *findingValidator) validateEntryWithFindingCheck(e FindingSelection, checkFinding func(FindingSelection) error) error {
	source := v.source
	if err := validateRange(source, e); err != nil {
		return err
	}
	switch e.Kind {
	case "finding":
		if e.Reason != "" {
			return rejected("fields", "reason is only for context entries")
		}
		if err := checkFinding(e); err != nil {
			return err
		}
		return validateLocation(string(source[e.Start:e.End]), e)
	case "context":
		if e.Comment != "" || e.Path != "" || e.Line != 0 || e.Side != "" || e.Quote != "" || e.CodeSources != nil {
			return rejected("fields", "context entries accept only kind, start_index, end_index, body and reason")
		}
		if strings.TrimSpace(e.Reason) == "" {
			return rejected("reason", "context requires a reason explaining why this text is not a finding")
		}
		if err := validateMarkdown(e.Reason, "reason"); err != nil {
			return rejected("reason", "%s", reviewer.FailureMessage(err))
		}
		return nil
	default:
		return rejected("kind", "kind must be finding or context")
	}
}

func validateComment(comment string) error {
	if strings.TrimSpace(comment) == "" {
		return rejected("comment", "a finding requires a nonempty comment")
	}
	if len(comment) > findingCommentLimitBytes {
		return rejected("comment", "comment is %d bytes; the limit is %d bytes", len(comment), findingCommentLimitBytes)
	}
	if err := validateMarkdown(comment, "comment"); err != nil {
		return rejected("comment", "%s", reviewer.FailureMessage(err))
	}
	if hasRawHTMLCode(comment) {
		return rejected("code_fidelity", "raw HTML <code> and <pre> quotations cannot be source-linked; write quoted code with Markdown backticks or a Markdown code block and supply code_sources")
	}
	if escapedParagraphBreak(comment) {
		return rejected("comment", `comment prose contains an escaped paragraph break (backslash-n written twice, such as \n\n), which GitHub shows as text: separate paragraphs with real newline characters. In the JSON string, write the escape \n, which decodes to a newline; never put \n in a shell string that a JSON encoder then escapes. Escapes inside Markdown code are kept as written. The same break inside a raw HTML block is rejected, because that text is not Markdown code`)
	}
	if strings.Contains(comment, MarkerSentinel) {
		return rejected("comment", "comment contains the reserved MAR publication marker %q", MarkerSentinel)
	}
	if reviewer.ContainsCredential([]byte(comment)) {
		return rejected("credential", "comment appears to contain a credential; remove it")
	}
	return nil
}

// escapedBlockBreak is two escaped line breaks in a row, as a shell-built
// string leaves "\n\n" or "\r\n\r\n" once a JSON encoder escapes it. The "?"
// quantifies the escaped-CR group; quantifying only "r" matches a doubled
// backslash instead of the paragraph break. A single backslash-n, as in a
// Windows path, is ordinary text.
var escapedBlockBreak = regexp.MustCompile(`(?:(?:\\r)?\\n){2}`)

// escapedParagraphBreak reports whether prose in the CommonMark comment
// contains an escaped paragraph break. Markdown code spans and code blocks
// are skipped. A raw HTML block is not: CommonMark leaves its contents
// unparsed, and GitHub may render that text, so the block source is checked
// like prose. An inline raw HTML tag or autolink only separates the text
// around it; visible text between tags is ordinary prose. The comment is
// never rewritten.
func escapedParagraphBreak(comment string) bool {
	source := []byte(comment)
	var prose bytes.Buffer
	found := false
	_ = ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		switch node := n.(type) {
		case *ast.CodeSpan, *ast.RawHTML, *ast.AutoLink:
			// Skipped inline code, an inline HTML tag, and an autolink still
			// separate the prose around them, so escapes on either side are
			// never joined into one break. An autolink has no child text
			// node. Text between inline tags is a sibling text node.
			if entering {
				prose.WriteByte(0)
			}
			return ast.WalkSkipChildren, nil
		case *ast.CodeBlock, *ast.FencedCodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.HTMLBlock:
			if entering {
				prose.Write(htmlBlockSource(node, source))
				return ast.WalkSkipChildren, nil
			}
		case *ast.Text:
			if entering {
				prose.Write(node.Segment.Value(source))
				if node.SoftLineBreak() || node.HardLineBreak() {
					prose.WriteByte('\n')
				}
			}
		}
		if n.Type() == ast.TypeBlock && !entering {
			if escapedBlockBreak.Match(prose.Bytes()) {
				found = true
				return ast.WalkStop, nil
			}
			prose.Reset()
		}
		return ast.WalkContinue, nil
	})
	return found
}

// htmlBlockSource is the raw CommonMark HTML block, including its closing
// line when the block has one. The whole source is scanned: tags, attributes
// and comments are not separated from visible text.
func htmlBlockSource(node *ast.HTMLBlock, source []byte) []byte {
	raw := node.Lines().Value(source)
	if !node.HasClosure() {
		return raw
	}
	closure := node.ClosureLine.Value(source)
	out := make([]byte, 0, len(raw)+len(closure))
	out = append(out, raw...)
	out = append(out, closure...)
	return out
}

func validateLocation(body string, e FindingSelection) error {
	if e.Path == "" {
		if e.Line != 0 || e.Side != "" || e.Quote != "" {
			return rejected("location", "line, side and quote require path")
		}
		return nil
	}
	if len(e.Path) > MaxPathBytes || strings.ContainsAny(e.Path, "\r\n") || validateMarkdown(e.Path, "path") != nil {
		return rejected("location", "path must be one file path of at most %d bytes", MaxPathBytes)
	}
	if e.Line < 0 || e.Line > MaxLine {
		return rejected("location", "line must be between 1 and %d", MaxLine)
	}
	if e.Side != SideLeft && e.Side != SideRight {
		return rejected("location", "side must be LEFT or RIGHT")
	}
	if strings.ContainsAny(e.Quote, "\r\n") {
		return rejected("location", "quote must be one code line")
	}
	if !strings.Contains(body, e.Quote) {
		return rejected("location", "quote must be copied exactly from the finding's body")
	}
	return nil
}

func contextConflicts(entries []FindingSelection, e FindingSelection) []string {
	var out []string
	for _, prior := range entries {
		if e.Start < prior.End && prior.Start < e.End && (e.Kind == "context" || prior.Kind == "context") {
			out = append(out, prior.ID)
		}
	}
	return out
}

func sameRange(entries []FindingSelection, e FindingSelection) []string {
	out := []string{}
	for _, other := range entries {
		if other.ID != e.ID && other.Start == e.Start && other.End == e.End {
			out = append(out, other.ID)
		}
	}
	return out
}

func entryResponse(doc FindingDocument, e FindingSelection, unchanged bool) map[string]any {
	response := map[string]any{"ok": true, "id": e.ID}
	if unchanged {
		response["unchanged"] = true
	}
	if same := sameRange(doc.Selections, e); len(same) > 0 {
		response["same_range"] = same
	}
	return response
}

type listedEntry struct {
	FindingSelection
	SameRange []string `json:"same_range,omitempty"`
}

func listEntries(doc FindingDocument) []listedEntry {
	out := []listedEntry{}
	for _, e := range sortedEntries(doc.Selections) {
		out = append(out, listedEntry{e, sameRange(doc.Selections, e)})
	}
	return out
}

func writeToolResponse(stdout io.Writer, response map[string]any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(response)
}

type sourceGap struct {
	Start int    `json:"start_index"`
	End   int    `json:"end_index"`
	Text  string `json:"text"`
}

// uncoveredText reports non-whitespace source outside the union of accepted
// ranges. The frontier only advances, so nested ranges never reopen a gap.
func uncoveredText(source []byte, entries []FindingSelection) []sourceGap {
	gaps := []sourceGap{}
	appendGap := func(start, end int) {
		if strings.TrimSpace(string(source[start:end])) != "" {
			gaps = append(gaps, sourceGap{Start: start, End: end, Text: string(source[start:end])})
		}
	}
	covered := 0
	for _, e := range sortedEntries(entries) {
		if e.Start > covered {
			appendGap(covered, e.Start)
		}
		covered = max(covered, e.End)
	}
	appendGap(covered, len(source))
	return gaps
}

// sortedEntries orders entries by source position, then creation order.
func sortedEntries(entries []FindingSelection) []FindingSelection {
	ordered := append([]FindingSelection(nil), entries...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End < b.End
		}
		na, _ := entryNumber(a.ID)
		nb, _ := entryNumber(b.ID)
		return na < nb
	})
	return ordered
}

func entryNumber(id string) (int, bool) {
	digits, ok := strings.CutPrefix(id, entryIDPrefix)
	n, err := strconv.Atoi(digits)
	return n, ok && err == nil && n >= 1 && strconv.Itoa(n) == digits
}

func validateFindingDocumentVersion(source []byte, doc FindingDocument, requireComplete bool, version string) error {
	validator := findingValidator{source: source}
	return validator.validateDocument(doc, requireComplete, version)
}

func (v *findingValidator) validateDocument(doc FindingDocument, requireComplete bool, version string) error {
	return v.validateDocumentWithEntryCheck(doc, requireComplete, version, v.validateEntry)
}

func (v *findingValidator) validateDocumentWithEntryCheck(doc FindingDocument, requireComplete bool, version string, checkEntry func(FindingSelection) error) error {
	source := v.source
	invalid := func(message string) error {
		return classified(reviewer.InvalidOutput, "normalize", message)
	}
	if doc.Version != version || doc.SourceSHA256 != sha256Hex(source) {
		return invalid("finding artifact does not identify this native review")
	}
	if requireComplete && !doc.Complete {
		return invalid("finding tool has not completed; call reviewer findings finish after accounting for the native review")
	}
	if doc.NextID < 1 {
		return invalid("finding artifact has an invalid entry counter")
	}
	seen := map[string]bool{}
	for _, e := range doc.Selections {
		if n, ok := entryNumber(e.ID); !ok || n >= doc.NextID || seen[e.ID] {
			return invalid("finding artifact contains an invalid or repeated entry ID")
		}
		seen[e.ID] = true
		if err := checkEntry(e); err != nil {
			return invalid(fmt.Sprintf("entry %s: %s", e.ID, err.Error()))
		}
	}
	// Sorted by start, an earlier entry overlaps e exactly when its end
	// passes e.Start; track context and all-entry frontiers separately.
	allEnd, contextEnd := 0, 0
	for _, e := range sortedEntries(doc.Selections) {
		if e.Kind == "context" && e.Start < allEnd || e.Kind == "finding" && e.Start < contextEnd {
			return invalid(fmt.Sprintf("entry %s overlaps context; context may not cover a finding or other context", e.ID))
		}
		allEnd = max(allEnd, e.End)
		if e.Kind == "context" {
			contextEnd = max(contextEnd, e.End)
		}
	}
	if doc.Complete && len(uncoveredText(source, doc.Selections)) != 0 {
		return invalid("completed finding artifact leaves review text unaccounted for")
	}
	return nil
}

// ValidateNormalization revalidates a completed normalization result against the
// immutable native review and returns its findings in source order. Original
// Text is rebuilt from the verified range; Comment is the normalized comment.
func ValidateNormalization(source ProviderSource, raw []byte) ([]SourceFinding, error) {
	return validateNormalizationVersion(source, raw, NormalizationSchemaVersion)
}

// ValidateNormalizationForInstruction revalidates retained normalization evidence
// under the contract identified by its verified host instruction manifest.
// Live CLI creation and host end-of-turn acceptance use ValidateNormalization.
func ValidateNormalizationForInstruction(source ProviderSource, raw []byte, instructionVersion string) ([]SourceFinding, error) {
	if instructionVersion != NormalizationInstructionVersion {
		return nil, classified(reviewer.InvalidOutput, "normalize", "Normalize instruction version is unsupported")
	}
	return ValidateNormalization(source, raw)
}

func validateNormalizationVersion(source ProviderSource, raw []byte, version string) ([]SourceFinding, error) {
	doc, err := validateNormalizationDocument(source, raw, version)
	if err != nil {
		return nil, err
	}
	var findings []SourceFinding
	for _, e := range sortedEntries(doc.Selections) {
		if e.Kind != "finding" {
			continue
		}
		// Consolidation identity is reviewer instance plus opaque entry ID, never
		// coordinates: distinct findings may share one source range.
		f := SourceFinding{ID: source.ReviewerKey() + "-" + e.ID, ReviewerID: source.ReviewerID, ReviewerDisplay: source.DisplayName(), Provider: source.Provider, Model: source.Model, Attempt: source.Attempt, SourceSHA256: doc.SourceSHA256, Start: e.Start, End: e.End}
		f.Text = string(source.Body[e.Start:e.End])
		f.Comment = e.Comment
		f.Path, f.Line, f.Side, f.Quote = e.Path, e.Line, e.Side, e.Quote
		findings = append(findings, f)
	}
	return findings, nil
}

// ValidateNormalizationDocumentForInstruction verifies the retained document,
// including context selections, under the current instruction contract.
func ValidateNormalizationDocumentForInstruction(source ProviderSource, raw []byte, instructionVersion string) (FindingDocument, error) {
	if instructionVersion != NormalizationInstructionVersion {
		return FindingDocument{}, classified(reviewer.InvalidOutput, "normalize", "Normalize instruction version is unsupported")
	}
	return validateNormalizationDocument(source, raw, NormalizationSchemaVersion)
}

func validateNormalizationDocument(source ProviderSource, raw []byte, version string) (FindingDocument, error) {
	doc, err := decodeNormalizationDocument(source, raw)
	if err != nil {
		return FindingDocument{}, err
	}
	if err := validateFindingDocumentVersion(source.Body, doc, true, version); err != nil {
		return FindingDocument{}, err
	}
	return doc, nil
}

// ValidateNormalizationDocumentWithFindingCheck verifies a retained document with
// a caller-supplied rule for finding comments and their code fidelity.
func ValidateNormalizationDocumentWithFindingCheck(source ProviderSource, raw []byte, version string, checkFinding func(FindingSelection) error) (FindingDocument, error) {
	doc, err := decodeNormalizationDocument(source, raw)
	if err != nil {
		return FindingDocument{}, err
	}
	v := findingValidator{source: source.Body}
	if err := v.validateDocumentWithEntryCheck(doc, true, version, func(e FindingSelection) error {
		return v.validateEntryWithFindingCheck(e, checkFinding)
	}); err != nil {
		return FindingDocument{}, err
	}
	return doc, nil
}

func decodeNormalizationDocument(source ProviderSource, raw []byte) (FindingDocument, error) {
	if err := validateSource(source.Body); err != nil {
		return FindingDocument{}, err
	}
	if reviewer.ContainsCredential(raw) || credentialInModelJSON(raw) {
		return FindingDocument{}, classified(reviewer.CredentialDetected, "normalize", "Normalize result withheld for credential safety")
	}
	var doc FindingDocument
	if err := strictFindingJSON(raw, &doc); err != nil {
		return FindingDocument{}, err
	}
	return doc, nil
}
