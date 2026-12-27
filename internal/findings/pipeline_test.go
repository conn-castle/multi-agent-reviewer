package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const hunkDiff = "diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+widget\n"

func TestCallLogCompactsArtifactsOnlyWithCompleteEvidence(t *testing.T) {
	record := CallRecord{ExecutionEvidence: &reviewer.EvidenceReference{Path: "index.json", SHA256: strings.Repeat("a", 64), SizeBytes: 1, Complete: true}}
	for i := 0; i < 40; i++ {
		record.Turns = append(record.Turns, TurnRecord{Number: i + 1, Artifact: strings.Repeat("x", 1<<20), ArtifactSHA256: "retained-hash"})
	}
	result := PipelineResult{}
	if err := appendCall(&result, record); err == nil {
		t.Fatal("aggregate history limit not reported")
	}
	if len(result.Log) != 1 {
		t.Fatal("lost call identity on artifact compaction")
	}
	for _, turn := range result.Log[0].Turns {
		if turn.Artifact != "" || !turn.ArtifactInEvidence || turn.ArtifactSHA256 != "retained-hash" {
			t.Fatal("compaction lost artifact correlation")
		}
	}
	record.ExecutionEvidence = &reviewer.EvidenceReference{Path: "consolidate/abcdefghijklmnop/result.json.gz", Complete: true}
	unpinned := PipelineResult{}
	if err := appendCall(&unpinned, record); err == nil || !strings.Contains(err.Error(), "Turn payloads were dropped") {
		t.Fatalf("unconfirmed retention was not reported: %v", err)
	}
	// A later change to the capture must not rewrite the compaction decision.
	record.ExecutionEvidence.SHA256 = strings.Repeat("b", 64)
	if len(unpinned.Log) != 1 || len(unpinned.Log[0].Turns) != len(record.Turns) ||
		!strings.Contains(unpinned.Log[0].ValidationFailure, "without a pinned capture") ||
		unpinned.Log[0].ExecutionEvidence.SHA256 != "" {
		t.Fatal("compaction lost the call or its evidence at the time of the drop")
	}
	for _, turn := range unpinned.Log[0].Turns {
		if turn.Artifact != "" || turn.ArtifactInEvidence || turn.ArtifactSHA256 != "retained-hash" {
			t.Fatal("compaction lost the hash or promised retention in a provisional capture")
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}
func testSchemas(t *testing.T) OperationSchemas {
	t.Helper()
	s, err := LoadOperationSchemas(filepath.Join(repoRoot(t), "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// coreEntry is one agreed `reviewer findings add` stdin object.
type coreEntry struct {
	Kind        string       `json:"kind"`
	Start       int          `json:"start_index"`
	End         int          `json:"end_index"`
	Body        string       `json:"body"`
	Comment     string       `json:"comment,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	Path        string       `json:"path,omitempty"`
	Line        int          `json:"line,omitempty"`
	Quote       string       `json:"quote,omitempty"`
	CodeSources []CodeSource `json:"code_sources,omitempty"`
}

// coreFinding selects one unique passage of a test source by byte offsets.
func coreFinding(source, passage, comment string) coreEntry {
	start := strings.Index(source, passage)
	if start < 0 || strings.Count(source, passage) != 1 {
		panic("test passage must occur exactly once: " + passage)
	}
	return coreEntry{Kind: "finding", Start: start, End: start + len(passage), Body: passage, Comment: comment, CodeSources: fixtureCodeSources(source, start, start+len(passage), comment)}
}

func coreContext(source, passage, reason string) coreEntry {
	e := coreFinding(source, passage, "")
	e.Kind, e.Reason = "context", reason
	return e
}

func coreToolEnv(source, state string) func(string) string {
	return func(key string) string {
		switch key {
		case "MAR_FINDINGS_SOURCE":
			return source
		case "MAR_FINDINGS_STATE":
			return state
		}
		return ""
	}
}

// coreAgent stands in for the agent session: normalization drives the real
// finding CLI; consolidation returns a scripted model document.
type coreAgent struct {
	mu         sync.Mutex
	calls      []Operation
	entries    func(source string) []coreEntry
	group      func(findings []consolidationFinding) any
	groupInput []byte
}

func (n *coreAgent) Run(_ context.Context, req Request) error {
	n.mu.Lock()
	n.calls = append(n.calls, req.Operation)
	n.mu.Unlock()
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	if req.Operation == OpNormalize {
		env := coreToolEnv(req.InputPath, req.OutputPath)
		for _, e := range n.entries(string(input)) {
			payload, _ := json.Marshal(e)
			var out bytes.Buffer
			if RunFindingTool([]string{"add"}, bytes.NewReader(payload), &out, &out, env) != 0 {
				return errors.New("add rejected: " + out.String())
			}
		}
		var out bytes.Buffer
		if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, env) != 0 {
			return errors.New("finish rejected: " + out.String())
		}
		return nil
	}
	n.groupInput = input
	var p struct {
		Findings []consolidationFinding `json:"findings"`
	}
	if err := json.Unmarshal(input, &p); err != nil {
		return err
	}
	body, err := json.Marshal(n.group(p.Findings))
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, body, 0600)
}

func (n *coreAgent) count(op Operation) int {
	c := 0
	for _, call := range n.calls {
		if call == op {
			c++
		}
	}
	return c
}

func singletonGroups(findings []consolidationFinding) any {
	g := Consolidation{Groups: []FindingGroup{}, Warnings: []FidelityWarning{}}
	for _, f := range findings {
		g.Groups = append(g.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct concern."})
	}
	return g
}

func coreWork(t *testing.T) PipelineWork {
	return PipelineWork{Agent: "codex", Model: "configured", Reasoning: "high", Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)}
}

// normalizeAll runs one independent normalization per available source.
func normalizeAll(t *testing.T, n Agent, sources []ProviderSource) []SourceFinding {
	t.Helper()
	var all []SourceFinding
	for _, s := range sources {
		if len(s.Body) == 0 {
			continue
		}
		result, err := RunNormalize(context.Background(), n, coreWork(t), s)
		if err != nil {
			t.Fatalf("normalize %s: %v", s.ReviewerKey(), err)
		}
		all = append(all, result.Findings...)
	}
	return all
}

func TestNormalizationSplitsCompoundPassageIntoOverlappingNormalizedFindings(t *testing.T) {
	source := "Intro: reviewed the change.\nThe cache ignores `a & b` keys and never expires entries.\nLooks good otherwise.\n"
	compound := "The cache ignores `a & b` keys and never expires entries.\n"
	n := &coreAgent{entries: func(src string) []coreEntry {
		return []coreEntry{
			coreContext(src, "Intro: reviewed the change.\n", "Introduction without a concern."),
			coreFinding(src, compound, "### Cache key ignores `a & b`\n\nKeys containing `a & b` are ignored."),
			coreFinding(src, compound, "### Cache never expires\n\nEntries are never expired."),
			coreContext(src, "Looks good otherwise.\n", "Positive check."),
		}
	}}
	s := ProviderSource{Provider: "claude", ReviewerID: "opus-low", Model: "opus", Attempt: "a1", Classification: "success", Body: []byte(source), Failure: "host diagnostic must not enter the native source or extraction instruction"}
	result, err := RunNormalize(context.Background(), n, coreWork(t), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 2 || result.Findings[0].ID == result.Findings[1].ID {
		t.Fatalf("same-range distinct concerns collapsed: %+v", result.Findings)
	}
	comments := map[string]bool{}
	for _, f := range result.Findings {
		if f.Text != compound || f.Text != source[f.Start:f.End] || f.SourceSHA256 != sha256Hex([]byte(source)) {
			t.Fatalf("original text not materialized from source bytes: %+v", f)
		}
		if f.ReviewerID != "opus-low" || f.Attempt != "a1" || f.ReviewerDisplay != s.DisplayName() || !strings.HasPrefix(f.ID, "opus-low") {
			t.Fatalf("host attribution lost: %+v", f)
		}
		comments[f.Comment] = true
	}
	if !comments["### Cache never expires\n\nEntries are never expired."] || len(comments) != 2 {
		t.Fatal("normalized comments not retained separately from original text")
	}
	var doc struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(result.Normalization, &doc) != nil || doc.Version != NormalizationSchemaVersion {
		t.Fatalf("Normalize document missing or unversioned: %s", result.Normalization)
	}
	if n.count(OpNormalize) != 1 || n.count(OpConsolidate) != 0 || len(result.Log) != 1 {
		t.Fatalf("Normalize must be one session and never group: %v", n.calls)
	}
	call := result.Log[0]
	if call.ReviewerID != "opus-low" || call.Attempt != "a1" || call.Input != source || call.InstructionVersion != "source-extraction.v9" || call.SchemaVersion != NormalizationSchemaVersion {
		t.Fatalf("call evidence not linked to source: %+v", call)
	}
	if call.FindingHelpSHA256 != sha256Hex([]byte(findingToolHelp)) || call.InstructionVersion == call.SchemaVersion {
		t.Fatal("help hash or independent instruction version missing")
	}
	if !bytes.Contains(result.LogBytes, []byte(`"findings_help_sha256"`)) {
		t.Fatal("retained call log lacks help hash")
	}
}

func TestNormalizationOfNoFindingProseSucceedsButEmptyReviewIsInvalid(t *testing.T) {
	prose := "I reviewed the diff and found no problems.\n"
	n := &coreAgent{entries: func(src string) []coreEntry {
		return []coreEntry{coreContext(src, prose, "No concern reported.")}
	}}
	result, err := RunNormalize(context.Background(), n, coreWork(t), ProviderSource{Provider: "grok", Model: "grok-4", Classification: "success", Body: []byte(prose)})
	if err != nil || len(result.Findings) != 0 || len(result.Normalization) == 0 {
		t.Fatalf("no-finding review must normalize successfully with a document: %v", err)
	}
	for _, body := range [][]byte{nil, {}} {
		n := &coreAgent{}
		result, err := RunNormalize(context.Background(), n, coreWork(t), ProviderSource{Provider: "grok", Model: "grok-4", Classification: "success", Body: body})
		if reviewer.Classify(err) != reviewer.InvalidRequest || len(n.calls) != 0 || result.Normalization != nil {
			t.Fatalf("missing review treated as extractable: %v calls=%v", err, n.calls)
		}
	}
}

func TestNormalizationFailureRetainsEvidenceAndNoDocument(t *testing.T) {
	unfinished := coreRunner(func(req Request) error {
		return os.WriteFile(req.OutputPath, []byte(`{"segments":[{"text":"Exact native text.","kind":"finding"}]}`), 0600)
	})
	result, err := RunNormalize(context.Background(), unfinished, coreWork(t), ProviderSource{Provider: "grok", Model: "grok-4", Attempt: "g1", Classification: "success", Body: []byte("Exact native text.")})
	if reviewer.Classify(err) != reviewer.InvalidOutput || result.Normalization != nil || result.Findings != nil {
		t.Fatalf("accepted invalid Normalize: %v", err)
	}
	if len(result.Log) != 1 || result.Log[0].Classification != string(reviewer.InvalidOutput) || result.Log[0].ValidationFailure == "" || result.Log[0].Attempt != "g1" {
		t.Fatalf("failure not recorded in call evidence: %+v", result.Log)
	}
	if result.Inspected == nil || result.Inspected.SHA256 == "" || !bytes.Contains(result.LogBytes, []byte("Exact native text.")) {
		t.Fatal("rejected output or source input not retained")
	}

	secret := coreRunner(func(Request) error { t.Fatal("credential-bearing source sent to model"); return nil })
	_, err = RunNormalize(context.Background(), secret, coreWork(t), ProviderSource{Provider: "grok", Model: "grok-4", Classification: "success", Body: []byte("token github_pat_" + strings.Repeat("a", 40))})
	if reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("credential source not withheld: %v", err)
	}
}

type coreRunner func(Request) error

func (f coreRunner) Run(_ context.Context, req Request) error { return f(req) }

func TestConsolidationWithoutFindingsSkipsModelAndSummarizesAvailability(t *testing.T) {
	sources := []ProviderSource{
		{Provider: "claude", Model: "opus", Classification: "success", Body: []byte("No issues.\n")},
		{Provider: "codex", Model: "gpt-5", Classification: "success", Body: []byte("Nothing to report.\n")},
		{Provider: "grok", Model: "grok-4", Classification: "timed_out"},
	}
	n := &coreAgent{}
	result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.calls) != 0 || len(result.Log) != 0 || string(result.LogBytes) != "[]\n" {
		t.Fatalf("zero findings called the model: %v", n.calls)
	}
	want := "2 of 3 reviewers completed. No findings were reported.\n\nGrok · grok-4 unavailable: ran out of time before finishing — ask the operator to check the logs for this run."
	if result.Final == nil || result.Final.Review.OverallMarkdown != want || result.Final.Review.Event != EventComment || len(result.Final.Review.InlineComments) != 0 {
		t.Fatalf("summary = %+v", result.Final)
	}
	all := []ProviderSource{{Provider: "claude", Model: "opus", Classification: "success", Body: []byte("No issues.\n")}}
	result, err = RunConsolidate(context.Background(), n, coreWork(t), all, nil)
	if err != nil || result.Final.Review.OverallMarkdown != "1 of 1 reviewer completed. No findings were reported." {
		t.Fatalf("all-success zero summary: %v %+v", err, result.Final)
	}
}

func TestSingletonStillReceivesAdvisoryFidelityCheck(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	source := "Rarely, a retry could double-charge the customer.\n"
	overstated := "### Retries always double-charge\n\nEvery retry charges twice."
	n := &coreAgent{
		entries: func(src string) []coreEntry { return []coreEntry{coreFinding(src, source, overstated)} },
		group: func(f []consolidationFinding) any {
			g := singletonGroups(f).(Consolidation)
			g.Warnings = []FidelityWarning{{FindingID: f[0].ID, Reason: "Comment drops the 'rarely' qualifier."}}
			return g
		},
	}
	sources := []ProviderSource{{Provider: "codex", Model: "gpt-5", Attempt: "c1", Classification: "success", Body: []byte(source)}}
	findings := normalizeAll(t, n, sources)
	result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, findings)
	if err != nil {
		t.Fatalf("warning blocked publication: %v", err)
	}
	if n.count(OpConsolidate) != 1 || len(result.Warnings) != 1 || result.Warnings[0].FindingID != findings[0].ID {
		t.Fatalf("singleton skipped the fidelity check: calls=%v warnings=%+v", n.calls, result.Warnings)
	}
	var input struct {
		Findings []consolidationFinding `json:"findings"`
	}
	if json.Unmarshal(n.groupInput, &input) != nil || input.Findings[0].Source != source || input.Findings[0].Comment != overstated {
		t.Fatal("Consolidate did not receive both original and normalized text")
	}
	if !strings.Contains(result.Final.Review.OverallMarkdown, "\n\n"+overstated+"\n\n") || result.Final.Review.Event != EventComment {
		t.Fatal("flagged comment was not published unchanged")
	}
	if !strings.Contains(logs.String(), `"consolidation_fidelity_warning"`) || !strings.Contains(logs.String(), findings[0].ID) {
		t.Fatalf("warning not observable: %s", logs.String())
	}
	for _, prose := range []string{"qualifier", "double-charge", "twice"} {
		if strings.Contains(logs.String(), prose) {
			t.Fatalf("operational log leaked protected prose %q", prose)
		}
	}
}

func TestConsolidationPublishesSelectedCommentWithItsOwnLocation(t *testing.T) {
	grokSource := "The widget label is stale.\nUnrelated: add a timeout to fetch.\n"
	claudeSource := "README shows a stale widget label.\n"
	n := &coreAgent{entries: func(src string) []coreEntry {
		if strings.HasPrefix(src, "The widget") {
			return []coreEntry{
				coreFinding(src, "The widget label is stale.\n", "### Stale label\n\nThe label is stale."),
				coreFinding(src, "Unrelated: add a timeout to fetch.\n", "### Missing timeout\n\nAdd a fetch timeout."),
			}
		}
		e := coreFinding(src, claudeSource, "### Stale README widget label\n\nUpdate the README label.")
		e.Path, e.Line, e.Quote = "README", 99, "widget"
		return []coreEntry{e}
	}}
	sources := []ProviderSource{
		{Provider: "grok", Model: "grok-4", Classification: "success", Body: []byte(grokSource)},
		{Provider: "claude", Model: "opus", Classification: "success", Body: []byte(claudeSource)},
	}
	findings := normalizeAll(t, n, sources)
	byText := map[string]string{}
	for _, f := range findings {
		byText[f.Text] = f.ID
	}
	stale, timeout, located := byText["The widget label is stale.\n"], byText["Unrelated: add a timeout to fetch.\n"], byText[claudeSource]
	n.group = func([]consolidationFinding) any {
		return Consolidation{Groups: []FindingGroup{
			{Members: []string{stale, located}, Representative: located, Rationale: "Same stale label; Claude names the file."},
			{Members: []string{timeout}, Representative: timeout, Rationale: "Distinct."},
		}, Warnings: []FidelityWarning{}}
	}
	result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, findings)
	if err != nil {
		t.Fatal(err)
	}
	r := result.Final.Review
	if len(r.InlineComments) != 1 || r.InlineComments[0].Path != "README" || r.InlineComments[0].Line != 1 {
		t.Fatalf("representative location not published with its comment: %+v", r.InlineComments)
	}
	inline := r.InlineComments[0].Body
	if !strings.Contains(inline, "Update the README label.") || !strings.Contains(inline, "Claude · opus (primary)") || !strings.Contains(inline, "Also found by Grok · grok-4") || !strings.Contains(inline, "MAR location correction") {
		t.Fatalf("selected comment, attribution or correction note missing: %s", inline)
	}
	if strings.Contains(r.OverallMarkdown+inline, "The label is stale.") || strings.Contains(r.OverallMarkdown+inline, claudeSource) {
		t.Fatal("published an unselected comment or original prose")
	}
	if !strings.HasPrefix(r.OverallMarkdown, "2 of 2 reviewers completed. 3 findings consolidated into 2 comments (1 inline, 1 general).\n\n") || !strings.Contains(r.OverallMarkdown, "Add a fetch timeout.") {
		t.Fatalf("deterministic summary or general comment wrong: %s", r.OverallMarkdown)
	}
}

func TestConsolidationRejectsRewritesAndIncompleteSelections(t *testing.T) {
	f := []SourceFinding{{ID: "one"}, {ID: "two"}}
	for _, raw := range []string{
		`{"groups":[{"members":["one"],"representative":"one","rationale":"unique"}],"warnings":[]}`,
		`{"groups":[{"members":["one","two","two"],"representative":"one","rationale":"dup"}],"warnings":[]}`,
		`{"groups":[{"members":["one","two","invented"],"representative":"one","rationale":"dup"}],"warnings":[]}`,
		`{"groups":[{"members":["one","two"],"representative":"invented","rationale":"dup"}],"warnings":[]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":" "}],"warnings":[]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup"}],"warnings":[{"finding_id":"invented","reason":"x"}]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup"}],"warnings":[{"finding_id":"one","reason":""}]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup"}]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup","comment":"rewritten"}],"warnings":[]}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup"}],"warnings":[],"event":"COMMENT","overall_markdown":"Model summary"}`,
		`{"groups":[{"members":["one","two"],"representative":"one","rationale":"dup"}],"warnings":[]}{}`,
	} {
		if _, err := decodeConsolidation(f, []byte(raw)); reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	if _, err := decodeConsolidation(f, []byte(`{"groups":[{"members":["two","one"],"representative":"one","rationale":"dup"}],"warnings":[{"finding_id":"two","reason":"meaning changed"}]}`)); err != nil {
		t.Fatalf("rejected flagged unselected duplicate: %v", err)
	}
}

func TestConsolidationRejectsFindingsNotLinkedToAvailableSources(t *testing.T) {
	source := "The cache never expires.\n"
	n := &coreAgent{entries: func(src string) []coreEntry {
		return []coreEntry{coreFinding(src, source, "### Expire cache\n\nEntries never expire.")}
	}}
	sources := []ProviderSource{{Provider: "claude", Model: "opus", Attempt: "a1", Classification: "success", Body: []byte(source)}, {Provider: "grok", Model: "grok-4", Classification: "timed_out"}}
	good := normalizeAll(t, n, sources)
	for name, mutate := range map[string]func(*SourceFinding){
		"altered original": func(f *SourceFinding) { f.Text = "The cache sometimes expires.\n" },
		"wrong range":      func(f *SourceFinding) { f.End-- },
		"unavailable":      func(f *SourceFinding) { f.Provider, f.ReviewerDisplay = "grok", sources[1].DisplayName() },
		"other attempt":    func(f *SourceFinding) { f.Attempt = "a2" },
		"source hash only": func(f *SourceFinding) { f.SourceSHA256 = strings.Repeat("0", 64) },
		"reviewer ID only": func(f *SourceFinding) { f.ReviewerID = "another-reviewer" },
		"no comment":       func(f *SourceFinding) { f.Comment = " " },
		"repeated id":      nil,
	} {
		findings := append([]SourceFinding(nil), good...)
		if mutate == nil {
			findings = append(findings, good[0])
		} else {
			mutate(&findings[0])
		}
		called := &coreAgent{}
		if _, err := RunConsolidate(context.Background(), called, coreWork(t), sources, findings); reviewer.Classify(err) != reviewer.InvalidRequest || len(called.calls) != 0 {
			t.Fatalf("%s: accepted unverified finding: %v", name, err)
		}
	}
}

// Each available reviewer is extracted in its own session and work directory;
// one consolidation call then publishes every reviewer's findings once.
func TestIndependentNormalizationsFeedOneConsolidationAndPublication(t *testing.T) {
	sources := []ProviderSource{
		{Provider: "claude", Model: "opus", Attempt: "a1", Classification: "success", Body: []byte("Check widget before rendering.\n")},
		{Provider: "codex", Model: "gpt-5", Attempt: "c1", Classification: "success", Body: []byte("Close the file handle.\n")},
		{Provider: "grok", Model: "grok-4.6", Classification: "native_failed"},
	}
	n := &coreAgent{entries: func(src string) []coreEntry { return []coreEntry{coreFinding(src, src, "### Normalized\n\n"+src)} }, group: singletonGroups}
	var findings []SourceFinding
	callIDs := map[string]bool{}
	for _, s := range sources[:2] {
		normalized, err := RunNormalize(context.Background(), n, coreWork(t), s)
		if err != nil {
			t.Fatal(err)
		}
		if len(normalized.Log) != 1 || normalized.Log[0].ReviewerID != s.ReviewerKey() || normalized.Log[0].Input != string(s.Body) {
			t.Fatalf("Normalize evidence not isolated per reviewer: %+v", normalized.Log)
		}
		callIDs[normalized.Log[0].CallID] = true
		findings = append(findings, normalized.Findings...)
	}
	if _, err := RunNormalize(context.Background(), n, coreWork(t), sources[2]); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("failed native review was extracted: %v", err)
	}
	result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, findings)
	if err != nil {
		t.Fatal(err)
	}
	if n.count(OpNormalize) != 2 || n.count(OpConsolidate) != 1 || len(result.Log) != 1 || len(callIDs) != 2 {
		t.Fatalf("unexpected call topology: %v", n.calls)
	}
	body := result.Final.Review.OverallMarkdown
	for _, want := range []string{"2 of 3 reviewers completed. 2 findings consolidated into 2 comments (0 inline, 2 general).", "Check widget before rendering.", "Close the file handle.", "Grok · grok-4.6 unavailable: the provider's tool stopped with an error — ask the operator to check the logs for this run."} {
		if strings.Count(body, want) != 1 {
			t.Fatalf("publication missing or repeating %q: %s", want, body)
		}
	}
}
