package normalize

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const hunkDiff = `diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`

type scriptedNormalizer struct {
	t     *testing.T
	calls []string
	draft string
	disp  map[string]string
	recon string
}

func (s *scriptedNormalizer) Normalize(_ context.Context, req Request) error {
	s.calls = append(s.calls, string(req.Operation))
	body := s.draft
	switch req.Operation {
	case OpDisposition:
		input, err := os.ReadFile(req.InputPath)
		if err != nil {
			s.t.Fatal(err)
		}
		body = s.disp["default"]
		for id, raw := range s.disp {
			if id != "default" && strings.Contains(string(input), `"id": "`+id+`"`) && strings.Contains(string(input), `"finding"`) {
				body = raw
			}
		}
	case OpReconcile:
		body = s.recon
	}
	return os.WriteFile(req.OutputPath, []byte(body), 0o600)
}

func testSchemas(t *testing.T) OperationSchemas {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "schemas")
	schemas, err := LoadOperationSchemas(dir)
	if err != nil {
		t.Fatal(err)
	}
	return schemas
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := wd
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("go.mod not found")
	return ""
}

func TestPipelineKeepsInlineDropsAndGeneralsAndReferences(t *testing.T) {
	n := &scriptedNormalizer{
		t:     t,
		draft: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Hunk finding.","path":"README","line":1,"side":"RIGHT"},{"body":"Same issue extra.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"},{"body":"Also the hunk.","path":"missing.go","line":9,"side":"RIGHT"},{"body":"PR-wide nit.","path":"other.go","line":3,"side":"RIGHT"}]}`,
		disp: map[string]string{
			"f2":      `{"outcome":"reference","target_id":"f1","added_content":"Same issue extra.","rationale":"Same defect as the hunk comment."}`,
			"f3":      `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"Stale location without remaining evidence."}`,
			"f4":      `{"outcome":"general","target_id":null,"added_content":"PR-wide nit.","rationale":"Not line-specific."}`,
			"default": `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"unused"}`,
		},
		recon: `{"overall_markdown":"Still request changes.","event":"REQUEST_CHANGES"}`,
	}
	result, err := RunPipeline(context.Background(), n, PipelineWork{
		Model: "gpt-5.6-luna", Reasoning: "low", ModelInput: []byte("native reviews\n"),
		Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.calls) != 5 || n.calls[0] != "draft" || n.calls[len(n.calls)-1] != "reconcile" {
		t.Fatalf("calls=%v", n.calls)
	}
	review := result.Final.Review
	if len(review.InlineComments) != 1 || review.InlineComments[0].Line != 1 || !strings.Contains(review.InlineComments[0].Body, "Hunk finding.") || !strings.Contains(review.InlineComments[0].Body, "Same issue extra.") {
		t.Fatalf("inline=%+v", review.InlineComments)
	}
	if !strings.Contains(review.OverallMarkdown, "Still request changes.") || !strings.Contains(review.OverallMarkdown, "PR-wide nit.") {
		t.Fatalf("overall=%s", review.OverallMarkdown)
	}
	if strings.Contains(review.OverallMarkdown, "Stale location") {
		t.Fatal("dropped finding leaked into the public body")
	}
	if review.Event != EventRequestChanges {
		t.Fatalf("event=%s", review.Event)
	}
}

func TestPipelineRejectsInvalidReferenceAndKeepsPartialLog(t *testing.T) {
	n := &scriptedNormalizer{
		t:     t,
		draft: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Off diff.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"}]}`,
		disp: map[string]string{
			"default": `{"outcome":"reference","target_id":"f1","added_content":"loop","rationale":"self"}`,
		},
		recon: `{"overall_markdown":"ok","event":"COMMENT"}`,
	}
	result, err := RunPipeline(context.Background(), n, PipelineWork{
		Model: "gpt-5.6-luna", Reasoning: "low", ModelInput: []byte("native reviews\n"),
		Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
	})
	if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("err=%v", err)
	}
	if result.Draft == nil || len(result.Log) < 2 {
		t.Fatalf("partial history missing: draft=%v log=%d", result.Draft != nil, len(result.Log))
	}
	if result.Final != nil {
		t.Fatal("invalid reference produced a final review")
	}
}

func TestPipelineReferencesDuplicateWithoutInventingAdditionalText(t *testing.T) {
	// Hosted PR79 returned a correct reference with no extra information. A
	// reference is an explicit outcome even when the target already says it all.
	for _, added := range []string{"null", `""`} {
		response := `{"outcome":"reference","target_id":"f1","added_content":` + added + `,"rationale":"The existing finding already contains all useful information."}`
		n := &scriptedNormalizer{t: t,
			draft: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Existing complete finding.","path":"README","line":1,"side":"RIGHT"},{"body":"Duplicate finding.","path":"README","line":99,"side":"RIGHT"}]}`,
			disp:  map[string]string{"default": response},
			recon: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES"}`,
		}
		result, err := RunPipeline(context.Background(), n, PipelineWork{Model: "test", Reasoning: "low", ModelInput: []byte("Native reviews."), Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Final.Review.InlineComments) != 1 || result.Final.Review.InlineComments[0].Body != "Existing complete finding." {
			t.Fatal("duplicate reference changed the existing finding")
		}
		if len(result.Log) != 3 || result.Log[1].Decision != "reference" || result.Log[1].TargetID != "f1" || result.Log[1].Output != response {
			t.Fatal("explicit reference or exact response was not retained")
		}
	}
}

func TestReconciliationCannotEraseGeneralOrInline(t *testing.T) {
	n := &scriptedNormalizer{
		t:     t,
		draft: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Hunk finding.","path":"README","line":1,"side":"RIGHT"},{"body":"Generalize me.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"}]}`,
		disp: map[string]string{
			"default": `{"outcome":"general","target_id":null,"added_content":"Generalize me.","rationale":"PR-wide"}`,
		},
		recon: `{"overall_markdown":"All good now.","event":"APPROVE"}`,
	}
	result, err := RunPipeline(context.Background(), n, PipelineWork{
		Model: "gpt-5.6-luna", Reasoning: "low", ModelInput: []byte("native reviews\n"),
		Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Final.Review.InlineComments) != 1 || result.Final.Review.InlineComments[0].Body != "Hunk finding." {
		t.Fatalf("inline erased: %+v", result.Final.Review.InlineComments)
	}
	if !strings.Contains(result.Final.Review.OverallMarkdown, "Generalize me.") {
		t.Fatalf("general addition erased: %s", result.Final.Review.OverallMarkdown)
	}
}

type countingNormalizer struct {
	scriptedNormalizer
	calls int
}

func (c *countingNormalizer) Normalize(ctx context.Context, req Request) error {
	c.calls++
	return c.scriptedNormalizer.Normalize(ctx, req)
}

func TestPipelineReservesLogCapacityBeforeModelCall(t *testing.T) {
	// Raw '<' is legal in JSON, but expands when retained inside JSON history.
	// A large valid draft must survive even when no further bounded response
	// can fit. Exercise real limits, not a copy of reservation arithmetic.
	comment := `{"body":"` + strings.Repeat("<", 12000) + `","path":"README","line":1,"side":"RIGHT"}`
	off := `{"body":"Outside finding.","path":"other.go","line":99,"side":"RIGHT"}`
	draft := `{"overall_markdown":"Needs work.","event":"COMMENT","inline_comments":[` + strings.Repeat(comment+",", 60) + strings.TrimSuffix(strings.Repeat(off+",", 80), ",") + `]}`
	n := &countingNormalizer{scriptedNormalizer: scriptedNormalizer{
		t:     t,
		draft: draft,
		disp:  map[string]string{"default": `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"Unsupported."}`},
		recon: `{"overall_markdown":"Looks good.","event":"APPROVE"}`,
	}}
	result, err := RunPipeline(context.Background(), n, PipelineWork{
		Model: "gpt-5.6-luna", Reasoning: "low", ModelInput: []byte("native reviews\n"),
		Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
	})
	if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("err=%v", err)
	}
	if n.calls >= 82 || n.calls != len(result.Log) {
		t.Fatalf("must stop before another call and retain every completed response: calls=%d log=%d", n.calls, len(result.Log))
	}
	if len(result.Log) == 0 || result.Log[0].Output == "" || result.LogBytes == nil {
		t.Fatalf("lost the successful draft: log=%d bytes=%d", len(result.Log), len(result.LogBytes))
	}
	if result.Draft == nil || result.Log[0].Output != draft {
		t.Fatal("completed safe draft was not preserved exactly")
	}
	for _, record := range result.Log[1:] {
		if record.Output != n.disp["default"] || record.Decision != "drop" {
			t.Fatal("completed disposition response or decision was lost")
		}
	}
	if result.Log[0].Instruction != Instruction || !strings.Contains(result.Log[0].Schema, DraftSchemaVersion) {
		t.Fatalf("log missing exact draft instruction/schema: %+v", result.Log[0])
	}
	if !strings.Contains(string(result.LogBytes), `"instruction":`) || !strings.Contains(string(result.LogBytes), `"schema":`) {
		t.Fatalf("log bytes missing instruction/schema fields: %s", result.LogBytes)
	}
}

func TestPipelineRetainsSubstantialReviewWithinFindingCapacity(t *testing.T) {
	for _, counts := range [][2]int{{60, 40}, {100, 100}} {
		inline := `{"body":"` + strings.Repeat("Finding. ", 100) + `","path":"README","line":1,"side":"RIGHT"}`
		off := strings.Replace(inline, `"line":1`, `"line":99`, 1)
		draft := `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[` + strings.Repeat(inline+",", counts[0]) + strings.TrimSuffix(strings.Repeat(off+",", counts[1]), ",") + `]}`
		n := &countingNormalizer{scriptedNormalizer: scriptedNormalizer{
			t: t, draft: draft,
			disp:  map[string]string{"default": `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"Unsupported."}`},
			recon: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES"}`,
		}}
		result, err := RunPipeline(context.Background(), n, PipelineWork{
			Model: "test", Reasoning: "low", ModelInput: []byte("Native reviews."), Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
		})
		if err != nil {
			t.Fatalf("%d inline/%d outside: %v", counts[0], counts[1], err)
		}
		if result.Final == nil || len(result.Final.Review.InlineComments) != counts[0] || len(result.Log) != counts[1]+2 || n.calls != len(result.Log) {
			t.Fatalf("incomplete publication/history for %v", counts)
		}
	}
}

func TestPipelineLogBytesIncludeDecisionWhenCancelledAfterApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	n := scriptedNormalizer{
		t:     t,
		draft: `{"overall_markdown":"Needs work.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Off diff.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"}]}`,
		disp: map[string]string{
			"default": `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"Not on the reviewed diff."}`,
		},
		recon: `{"overall_markdown":"Should not run.","event":"COMMENT"}`,
	}
	wrapped := &cancelAfterDisposition{scriptedNormalizer: n, cancel: cancel}
	result, err := RunPipeline(ctx, wrapped, PipelineWork{
		Model: "gpt-5.6-luna", Reasoning: "low", ModelInput: []byte("native reviews\n"),
		Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t),
	})
	if err == nil {
		t.Fatal("expected cancellation after the applied decision")
	}
	if wrapped.dispCalls != 1 {
		t.Fatalf("disposition calls=%d", wrapped.dispCalls)
	}
	if len(result.Log) < 2 || result.Log[1].Decision != "drop" {
		t.Fatalf("applied decision missing from log: %+v", result.Log)
	}
	if !strings.Contains(string(result.LogBytes), `"decision": "drop"`) || !strings.Contains(string(result.LogBytes), `"rationale": "Not on the reviewed diff."`) {
		t.Fatalf("LogBytes missing applied decision: %s", result.LogBytes)
	}
	if result.Final != nil {
		t.Fatal("cancelled pipeline produced a final review")
	}
}

type cancelAfterDisposition struct {
	scriptedNormalizer
	cancel    context.CancelFunc
	dispCalls int
}

func (c *cancelAfterDisposition) Normalize(ctx context.Context, req Request) error {
	err := c.scriptedNormalizer.Normalize(ctx, req)
	if req.Operation == OpDisposition {
		c.dispCalls++
		c.cancel()
	}
	return err
}
