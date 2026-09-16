package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const hunkDiff = "diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+widget\n"

func TestCallLogCompactsArtifactsOnlyWithCompleteEvidence(t *testing.T) {
	record := CallRecord{ExecutionEvidence: &reviewer.EvidenceReference{Path: "index.json", Complete: true}}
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

type findingTestNormalizer struct {
	mu                sync.Mutex
	calls             []Operation
	active, maxActive int
}

func (n *findingTestNormalizer) Normalize(_ context.Context, req Request) error {
	n.mu.Lock()
	n.calls = append(n.calls, req.Operation)
	n.active++
	if n.active > n.maxActive {
		n.maxActive = n.active
	}
	n.mu.Unlock()
	defer func() { n.mu.Lock(); n.active--; n.mu.Unlock() }()
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	var body []byte
	if req.Operation == OpExtract {
		time.Sleep(20 * time.Millisecond)
		for _, line := range bytes.SplitAfter(input, []byte{'\n'}) {
			text := string(line)
			if text == "" {
				continue
			}
			args := []string{"add"}
			if strings.Contains(text, "widget") {
				args = append(args, "--path", "README", "--line", "99", "--quote", "widget")
			}
			var out strings.Builder
			if RunFindingTool(args, strings.NewReader(text), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
				return &testToolError{out.String()}
			}
		}
		var out strings.Builder
		if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
			return &testToolError{out.String()}
		}
		return nil
	} else {
		var p struct {
			Findings []SourceFinding `json:"findings"`
		}
		if err := json.Unmarshal(input, &p); err != nil {
			return err
		}
		g := Grouping{Event: EventApprove, OverallMarkdown: "Minor suggestions; no blocking changes.", Groups: []FindingGroup{}}
		for _, f := range p.Findings {
			g.Groups = append(g.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct concern."})
		}
		body, _ = json.Marshal(g)
	}
	return os.WriteFile(req.OutputPath, body, 0600)
}

func TestPipelinePreservesEveryOriginalFindingAndAttributesGeneralComments(t *testing.T) {
	sources := []ProviderSource{{Provider: "claude", Model: "opus", Classification: "success", Body: []byte("Check widget before rendering.\nIndependent general concern.\n")}, {Provider: "grok", Model: "grok-4.6", Classification: "success", Body: []byte("Orphaned repository overrides survive cleanup.\n")}}
	input, err := ComposeModelInput(sources, []byte(hunkDiff))
	if err != nil {
		t.Fatal(err)
	}
	n := &findingTestNormalizer{}
	result, err := RunPipeline(context.Background(), n, PipelineWork{Model: "configured", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 3 || len(result.Groups) != 3 {
		t.Fatalf("lost findings: %+v", result.Findings)
	}
	if result.Final.Review.Event != EventComment {
		t.Fatal("normalized review must remain advisory regardless of model verdict")
	}
	if len(result.Final.Review.InlineComments) != 1 || result.Final.Review.InlineComments[0].Line != 1 {
		t.Fatal("verified quote did not correct anchor")
	}
	if !strings.Contains(result.Final.Review.InlineComments[0].Body, "Check widget before rendering.\n") {
		t.Fatal("rewrote source body")
	}
	for _, text := range []string{"Orphaned repository overrides survive cleanup.\n", "Independent general concern.\n", "Grok · grok-4.6 (primary)", "Claude · opus (primary)"} {
		if !strings.Contains(result.Final.Review.OverallMarkdown, text) {
			t.Fatalf("lost general finding or attribution %q", text)
		}
	}
	if len(n.calls) != 3 || n.calls[2] != OpGroup || n.maxActive != 2 {
		t.Fatalf("unexpected call topology: %v concurrent=%d", n.calls, n.maxActive)
	}
	for _, call := range result.Log {
		if call.Started.IsZero() || call.Completed.Before(call.Started) || call.ElapsedMS < 0 || call.Input == "" || call.Instruction == "" {
			t.Fatal("missing call timing or input evidence")
		}
		if call.Operation == string(OpExtract) && call.QueueMS == nil {
			t.Fatal("lost extract queue measurement")
		}
		if call.Operation != string(OpExtract) && call.QueueMS != nil {
			t.Fatal("unmeasured queue time")
		}
	}
}

func TestCallLogEmitsMeasuredZeroQueueTime(t *testing.T) {
	zero := int64(0)
	raw, err := encodeCallLog([]CallRecord{{CallID: "extract-0-call-01", QueueMS: &zero, Started: time.Unix(0, 0).UTC(), Completed: time.Unix(0, 0).UTC()}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"queue_ms": 0`) {
		t.Fatalf("omitted measured zero: %s", raw)
	}
	raw, err = encodeCallLog([]CallRecord{{CallID: "group-call-01", Started: time.Unix(0, 0).UTC(), Completed: time.Unix(0, 0).UTC()}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "queue_ms") {
		t.Fatalf("emitted unmeasured queue: %s", raw)
	}
}

func TestPipelineKeepsSourcePunctuationReadableAndVerbatim(t *testing.T) {
	source := "Check `a & b` and `<tag>`; preserve literal `\\u0026` and quoted \"text\".\n"
	input, err := ComposeModelInput([]ProviderSource{{Provider: "claude", Model: "opus", Classification: "success", Body: []byte(source)}}, []byte(hunkDiff))
	if err != nil {
		t.Fatal(err)
	}
	result, err := RunPipeline(context.Background(), &findingTestNormalizer{}, PipelineWork{Model: "configured", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range result.Log {
		if !strings.Contains(call.Input, "a & b") || !strings.Contains(call.Input, "<tag>") {
			t.Fatal("model input unnecessarily escaped source punctuation")
		}
	}
	if len(result.Findings) != 1 || result.Findings[0].Text != source || !strings.Contains(result.Final.Review.OverallMarkdown, source) {
		t.Fatal("source punctuation or literal escapes were rewritten")
	}
}

func TestSourceExtractionRejectsRewriteOmissionAndUncertainty(t *testing.T) {
	source := ProviderSource{Provider: "grok", Body: []byte("First defect.\nSecond defect.")}
	for _, segments := range [][]SourceSegment{
		{{Text: "First defect.\n", Kind: "finding"}},
		{{Text: "First issue.\nSecond defect.", Kind: "finding"}},
		{{Text: string(source.Body), Kind: "uncertain", Reason: "cannot segment"}},
		{{Text: string(source.Body), Kind: "context"}},
	} {
		if _, err := sourceFindings(source, segments); err == nil {
			t.Fatal("accepted lossy extraction")
		}
	}
}

func TestGroupingCannotInventDropRepeatOrRewrite(t *testing.T) {
	f := []SourceFinding{{ID: "one"}, {ID: "two"}}
	for _, g := range []Grouping{
		{Groups: []FindingGroup{{Members: []string{"one"}, Representative: "one", Rationale: "unique"}}},
		{Groups: []FindingGroup{{Members: []string{"one", "two", "two"}, Representative: "one", Rationale: "duplicate"}}},
		{Groups: []FindingGroup{{Members: []string{"one", "two", "invented"}, Representative: "one", Rationale: "duplicate"}}},
		{Groups: []FindingGroup{{Members: []string{"one", "two"}, Representative: "invented", Rationale: "duplicate"}}},
	} {
		if err := validateGroups(f, g); err == nil {
			t.Fatal("accepted invalid partition")
		}
	}
	var g Grouping
	if err := strictFindingJSON([]byte(`{"groups":[],"event":"APPROVE","overall_markdown":"ok","replacement_body":"rewritten"}`), &g); err == nil {
		t.Fatal("accepted replacement prose")
	}
}

func TestDuplicateRenderingSelectsOriginalAndAllAttribution(t *testing.T) {
	f := []SourceFinding{{ID: "one", Provider: "grok", Model: "grok-4.6", SourceSegment: SourceSegment{Text: "First wording."}, Placement: "general"}, {ID: "two", Provider: "claude", Model: "opus", SourceSegment: SourceSegment{Text: "More precise original wording."}, Placement: "general"}}
	g := Grouping{Groups: []FindingGroup{{Members: []string{"one", "two"}, Representative: "two", Rationale: "More precise evidence."}}, Event: EventRequestChanges, OverallMarkdown: "Correction needed."}
	if err := validateGroups(f, g); err != nil {
		t.Fatal(err)
	}
	r, err := renderGroups(f, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.OverallMarkdown, "Claude · opus (primary)") || !strings.Contains(r.OverallMarkdown, "Also found by Grok · grok-4.6") || !strings.Contains(r.OverallMarkdown, "More precise original wording.") || strings.Contains(r.OverallMarkdown, "First wording.") {
		t.Fatalf("wrong selected text/attribution: %s", r.OverallMarkdown)
	}
}
