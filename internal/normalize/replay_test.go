package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// retainedIssue is one concern audited from retained native prose (see
// testdata/retained-audit.md). The passage runs from the first start anchor to
// the next end anchor ("" = source end), trimmed. Compound passages yield
// several issues with nested or identical passages; residual and nonblocking
// concerns are issues too.
type retainedIssue struct{ issue, start, end string }

// Retained native prose is the real input. Only the external model's choices
// are controlled: these audited passages are not a production parser and do
// not claim that a live model will make the same semantic choices. Historical
// original-only counts were a baseline; these inventories split compound
// concerns and keep residual ones.
var retainedInventories = []struct {
	file, provider string
	issues         []retainedIssue
}{
	{"pr22-claude", "claude", []retainedIssue{
		{"settings-gate-untrimmed", "- `internal/hosted/start.go:115`", "\n- `internal/githubonboarding/"},
		{"readiness-uncapped-pagination", "- `internal/githubonboarding/readiness.go:65`", "\n- `internal/prepare/"},
		{"readiness-total-count-guard", "Additionally, if GitHub's `total_count`", " This breaks the workspace"},
		{"head-claimed-before-validation", "- `internal/prepare/manifest.go:86`", "\n- `internal/cloudstage/"},
		{"selection-defaults-before-consume", "- `internal/cloudstage/review.go:98`", "\n\n**Verified as correct"},
	}},
	{"pr22-grok", "grok", []retainedIssue{
		{"app-key-on-workstation", "### 1.", "\n### 2."},
		{"hosted-start-inherits-deadline", "It also inherits", "\n\n### 2."},
		{"setup-complete-requires-all", "### 2.", "\n### 3."},
		{"orphan-overrides-stuck", "### 3.", ""},
		{"settings-document-fails-closed", "`Load` validates the whole document", "\n\nAdd an explicit remove"},
	}},
	{"pr23-first-grok", "grok", []retainedIssue{
		{"timing-fails-stage", "### 1.", "\n---\n\n### 2."},
		{"capture-gap-discards-review", "### 2.", "\n---\n\n### 3."},
		{"evidence-upload-on-write-path", "### 3.", "\n---\n\n### 4."},
		{"quote-correction-skipped", "### 4.", "\n---\n\n### 5."},
		{"extraction-failure-aborts-all", "### 5.", "\n\nAlso, `encodeCallLog`"},
		{"merged-log-error-ignored", "Also, `encodeCallLog`", "\n\n---\n\n## What looks solid"},
		{"docs-contradict-effort-lock", "The settings UI locking", "\n- Checkout-root"},
		{"symbol-quote-false-anchor", "- `sourceQuoteMatches` treats", "\n- Leftover"},
		{"dead-draft-code", "- Leftover draft/disposition", "\n\nThe extract/group design"},
	}},
	{"pr23-last-grok", "grok", []retainedIssue{
		{"timeout-becomes-invalid-output", "## Timeout and cancellation", "\n## Local evidence"},
		{"redacted-evidence-rejected", "## Local evidence recheck", "\n## Stage timing"},
		{"timing-rewrites-success", "## Stage timing failures", "\n## Evidence capture"},
		{"capture-lock-stalls-process", "## Evidence capture holds", "\n## `review` does not"},
		{"review-status-missing", "## `review` does not", "\n## Grok and Antigravity"},
		{"empty-stdout-indistinct", "## Grok and Antigravity", "\n---"},
	}},
	{"pr23-first-antigravity", "antigravity", []retainedIssue{
		{"summary-bullet-order", "#### 1.", "\n---\n\n#### 2."},
		{"per-line-regex-compile", "#### 2.", "\n---\n\n#### 3."},
		{"comment-prefix-coverage", "  2. Comment filtering", "\n  3. `symbolQuote`"},
		{"call-form-quotes-unmatched", "  3. `symbolQuote`", "\n- **Recommendation"},
		{"strict-stream-parsing", "#### 3.", "\n---\n\n#### 4."},
		{"byte-loop-write", "#### 4.", "\n---\n\n#### 5."},
		{"dot-slash-paths", "#### 5.", "\n---\n\n### Verification"},
	}},
	{"pr23-last-antigravity", "antigravity", []retainedIssue{
		{"review-status-missing", "1. **Status File", "\n\n2. **Repeated"},
		{"mirror-rereads-files", "2. **Repeated I/O", "\n\n3. **Redundant"},
		{"redundant-assignment", "3. **Redundant Manifest", "\n\n4. **Per-Line"},
		{"per-line-regex-compile", "4. **Per-Line", "\n\n5. **Schema"},
		{"schema-attempt-pattern", "5. **Schema Pattern", ""},
	}},
	{"pr24-grok", "grok", []retainedIssue{
		{"upload-channel-panic", "### 1.", "\n### 2."},
		{"json-redaction-fails-open", "### 2.", "\n### 3."},
		{"output-limit-overwritten", "### 3.", "\n### 4."},
		{"precondition-logged-as-error", "### 4.", "\n### 5."},
		{"symbol-quote-prefixes", "### 5.", "\n### 6."},
		{"evidence-refs-unvalidated", "### 6.", "\n## Follow-up commit check"},
	}},
}

func retainedSpan(body string, i retainedIssue) (int, int, error) {
	start := strings.Index(body, i.start)
	if start < 0 {
		return 0, 0, fmt.Errorf("%s: audited start missing", i.issue)
	}
	end := len(body)
	if i.end != "" {
		n := strings.Index(body[start:], i.end)
		if n < 0 {
			return 0, 0, fmt.Errorf("%s: audited end missing", i.issue)
		}
		end = start + n
	}
	for end > start && strings.ContainsRune(" \t\r\n", rune(body[end-1])) {
		end--
	}
	return start, end, nil
}

func TestRetainedExtractionBoundary(t *testing.T) {
	for _, c := range retainedInventories {
		t.Run(c.file, func(t *testing.T) {
			body, err := os.ReadFile("testdata/" + c.file + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			source := ProviderSource{Provider: c.provider, ReviewerID: c.file, Model: "retained-model", Attempt: "retained-attempt", Classification: "success", Body: body}
			agent := replayAgent{issues: c.issues}
			work := func() PipelineWork {
				return PipelineWork{Agent: "codex", Model: "controlled", Reasoning: "high", Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)}
			}
			extracted, err := RunExtraction(context.Background(), agent, work(), source)
			if err != nil {
				t.Fatal(err)
			}
			if len(extracted.Findings) != len(c.issues) {
				t.Fatalf("audited inventory: want %d, got %d", len(c.issues), len(extracted.Findings))
			}
			for _, issue := range c.issues {
				start, end, _ := retainedSpan(string(body), issue)
				matches := 0
				for _, f := range extracted.Findings {
					if f.Start == start && f.End == end && f.Text == string(body[start:end]) && f.Comment == replayComment(issue) &&
						f.ReviewerID == c.file && f.Provider == c.provider && f.SourceSHA256 == sha256Hex(body) {
						matches++
					}
				}
				if matches != 1 {
					t.Fatalf("%s: want one finding with its audited source and comment, got %d", issue.issue, matches)
				}
			}
			if log := extracted.Log; len(log) != 1 || log[0].ReviewerID != c.file || log[0].InputSHA256 != sha256Hex(body) || log[0].Classification != "success" {
				t.Fatal("missing extraction evidence")
			}
			grouped, err := RunGrouping(context.Background(), agent, work(), []ProviderSource{source}, extracted.Findings)
			if err != nil {
				t.Fatal(err)
			}
			published := grouped.Final.Review.OverallMarkdown
			for _, f := range extracted.Findings {
				if strings.Count(published, f.Comment) != 1 {
					t.Fatalf("finding %s not published once", f.ID)
				}
			}
		})
	}
}

func replayComment(i retainedIssue) string {
	return "### " + i.issue + "\n\nControlled normalized comment for the audited passage."
}

// replayAgent controls only the model: extraction submits the audited
// passages to the real finding CLI, and grouping keeps every finding distinct.
type replayAgent struct {
	issues  []retainedIssue
	output  string
	failure error
	omit    bool
}

func (n replayAgent) Normalize(_ context.Context, req Request) error {
	if n.omit {
		return nil
	}
	if n.failure != nil {
		return n.failure
	}
	if n.output != "" {
		return os.WriteFile(req.OutputPath, []byte(n.output), 0600)
	}
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	if req.Operation == OpGroup {
		var data struct{ Findings []groupingFinding }
		if err = json.Unmarshal(input, &data); err != nil {
			return err
		}
		grouping := Grouping{Groups: []FindingGroup{}, Warnings: []FidelityWarning{}}
		for _, f := range data.Findings {
			grouping.Groups = append(grouping.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct issue in audited inventory."})
		}
		body, err := json.Marshal(grouping)
		if err != nil {
			return err
		}
		return os.WriteFile(req.OutputPath, body, 0600)
	}
	body := string(input)
	add := func(entry map[string]any) error {
		payload, _ := json.Marshal(entry)
		var out bytes.Buffer
		if RunFindingTool([]string{"add"}, bytes.NewReader(payload), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
			return fmt.Errorf("finding tool: %s", out.String())
		}
		return nil
	}
	covered := make([]bool, len(body))
	for _, issue := range n.issues {
		start, end, err := retainedSpan(body, issue)
		if err != nil {
			return err
		}
		if err := add(map[string]any{"kind": "finding", "start_index": start, "end_index": end, "body": body[start:end], "comment": replayComment(issue)}); err != nil {
			return err
		}
		for i := start; i < end; i++ {
			covered[i] = true
		}
	}
	for start := 0; start < len(body); {
		end := start
		for end < len(body) && covered[end] == covered[start] {
			end++
		}
		if !covered[start] && strings.TrimSpace(body[start:end]) != "" {
			if err := add(map[string]any{"kind": "context", "start_index": start, "end_index": end, "body": body[start:end], "reason": "Introduction, positive checks or repeated assessment."}); err != nil {
				return err
			}
		}
		start = end
	}
	var out bytes.Buffer
	if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
		return fmt.Errorf("finish: %s", out.String())
	}
	return nil
}

func TestExtractionFailureEvidence(t *testing.T) {
	for _, c := range []struct {
		name, output string
		failure      error
		class        reviewer.Classification
	}{
		{"malformed", "{}", nil, reviewer.InvalidOutput},
		{"missing output", "", nil, reviewer.InvalidOutput},
		{"native failure", "", &reviewer.Error{Classification: reviewer.NativeFailed, Phase: "native", Message: "failure"}, reviewer.NativeFailed},
		{"cancelled", "", context.Canceled, reviewer.Cancelled},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			body := "A real finding."
			source := ProviderSource{Provider: "claude", ReviewerID: "claude-medium", Model: "opus", Attempt: "attempt", Classification: "success", Body: []byte(body)}
			result, err := RunExtraction(telemetry.Local(context.Background(), "normalize", "run"), replayAgent{output: c.output, failure: c.failure, omit: c.name == "missing output"}, PipelineWork{Agent: "codex", Model: "controlled", Reasoning: "high", WorkDir: t.TempDir(), Schemas: testSchemas(t)}, source)
			if reviewer.Classify(err) != c.class || result.Findings != nil || result.Extraction != nil || len(result.Log) != 1 {
				t.Fatalf("outcome: %v calls=%d", err, len(result.Log))
			}
			if result.Log[0].Classification != string(c.class) || result.Log[0].ValidationFailure == "" || result.Log[0].ReviewerID != "claude-medium" {
				t.Fatalf("misleading evidence: %+v", result.Log[0])
			}
			if !strings.Contains(logs.String(), "normalization_extract_completed") || !strings.Contains(logs.String(), `"classification":"`+string(c.class)+`"`) || strings.Contains(logs.String(), body) {
				t.Fatal("missing or unsafe operational diagnostics")
			}
		})
	}
}

func TestExtractionPreflightAndEmptyReviewEvidence(t *testing.T) {
	for _, name := range []string{"credential", "already cancelled", "no findings"} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			body := "No actionable findings."
			want := reviewer.Success
			ctx := telemetry.Local(context.Background(), "normalize", "run")
			if name == "credential" {
				body = "token: ghp_" + strings.Repeat("a", 36)
				want = reviewer.CredentialDetected
			}
			if name == "already cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				want = reviewer.Cancelled
			}
			source := ProviderSource{Provider: "claude", ReviewerID: "instance", Model: "opus", Classification: "success", Body: []byte(body)}
			result, err := RunExtraction(ctx, replayAgent{}, PipelineWork{Agent: "codex", Model: "controlled", Reasoning: "high", WorkDir: t.TempDir(), Schemas: testSchemas(t)}, source)
			if reviewer.Classify(err) != want {
				t.Fatalf("classification: %v", err)
			}
			if want != reviewer.Success && (len(result.Log) != 0 || result.Extraction != nil) {
				t.Fatal("preflight failure invoked model or produced output")
			}
			if want == reviewer.Success && (len(result.Extraction) == 0 || len(result.Findings) != 0) {
				t.Fatal("invented findings or lost clean review")
			}
			if !strings.Contains(logs.String(), "normalization_extract_completed") || strings.Contains(logs.String(), body) {
				t.Fatal("missing or unsafe preflight diagnostics")
			}
		})
	}
}
