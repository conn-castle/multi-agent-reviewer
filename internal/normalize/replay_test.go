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

// Retained native prose is the real input. Only the external model's choices
// are controlled: these audited section boundaries are not a production parser
// and do not claim that a live model will make the same semantic choices.
func TestRetainedExtractionBoundary(t *testing.T) {
	cases := []struct {
		file, provider, first, separator, end string
		count                                 int
	}{
		{"pr22-claude", "claude", "- `internal/hosted/", "\n- ", "\n\n**Verified as correct", 4},
		{"pr22-grok", "grok", "### 1.", "\n### ", "", 3},
		{"pr23-first-grok", "grok", "### 1.", "\n### ", "\n## What looks solid", 5},
		{"pr23-last-grok", "grok", "## Timeout", "\n## ", "", 6},
		{"pr23-first-antigravity", "antigravity", "#### 1.", "\n#### ", "\n### Verification Assessment", 5},
		{"pr23-last-antigravity", "antigravity", "1. **Status File", "\n\n", "", 5},
		{"pr24-grok", "grok", "### 1.", "\n### ", "\n## Follow-up commit check", 6},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			body, err := os.ReadFile("testdata/" + c.file + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			start, end := strings.Index(string(body), c.first), len(body)
			if c.end != "" {
				end = strings.Index(string(body), c.end)
			}
			if start < 0 || end <= start {
				t.Fatal("audited fixture boundaries changed")
			}
			parts := strings.SplitAfter(string(body[start:end]), c.separator)
			// Split at the beginning of the next heading, preserving all original bytes.
			spans := []SourceSegment{}
			if start > 0 {
				spans = append(spans, SourceSegment{Text: string(body[:start]), Kind: "context", Reason: "Introduction and positive assessment, not additional findings."})
			}
			for i, part := range parts {
				if i < len(parts)-1 {
					part = strings.TrimSuffix(part, c.separator)
				}
				if i > 0 {
					part = c.separator + part
				}
				spans = append(spans, SourceSegment{Text: part, Kind: "finding"})
			}
			if len(parts) != c.count {
				t.Fatalf("audited inventory: want %d, got %d", c.count, len(parts))
			}
			if end < len(body) {
				spans = append(spans, SourceSegment{Text: string(body[end:]), Kind: "context", Reason: "Verification/summary repeats preceding assessment."})
			}
			source := ProviderSource{Provider: c.provider, ReviewerID: c.file, Model: "retained-model", Attempt: "retained-attempt", Body: body}
			input, err := ComposeModelInput([]ProviderSource{source}, []byte(hunkDiff))
			if err != nil {
				t.Fatal(err)
			}
			result, err := RunPipeline(context.Background(), replayNormalizer{spans: spans}, PipelineWork{Model: "controlled", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Findings) != c.count || result.Final == nil || len(result.Groups) != c.count {
				t.Fatalf("lost findings: %d", len(result.Findings))
			}
			for _, f := range result.Findings {
				if f.Text != string(body[f.Start:f.End]) || f.ReviewerID != c.file || f.Provider != c.provider || f.SourceSHA256 != sha256Hex(body) {
					t.Fatal("source or attribution changed")
				}
				if !strings.Contains(result.Final.Review.OverallMarkdown, f.Text) {
					t.Fatal("finding missing from output")
				}
			}
			if result.Log[0].ReviewerID != c.file || result.Log[0].Input != string(body) || result.Log[0].Classification != "success" {
				t.Fatal("missing extraction evidence")
			}
		})
	}
}

type replayNormalizer struct {
	spans   []SourceSegment
	output  string
	failure error
	omit    bool
}

func (n replayNormalizer) Normalize(_ context.Context, req Request) error {
	if n.omit {
		return nil
	}
	if n.failure != nil {
		return n.failure
	}
	if n.output != "" {
		return os.WriteFile(req.OutputPath, []byte(n.output), 0600)
	}
	if req.Operation == OpExtract {
		for _, span := range n.spans {
			args := []string{"add", "--kind", span.Kind}
			if span.Kind == "context" {
				args = append(args, "--reason", span.Reason)
			}
			var out bytes.Buffer
			if RunFindingTool(args, strings.NewReader(span.Text), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
				return fmt.Errorf("finding tool: %s", out.String())
			}
		}
		var out bytes.Buffer
		if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, toolEnv(req.InputPath, req.OutputPath)) != 0 {
			return fmt.Errorf("finish: %s", out.String())
		}
		return nil
	}
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	var data struct{ Findings []SourceFinding }
	if err = json.Unmarshal(input, &data); err != nil {
		return err
	}
	grouping := Grouping{Event: EventComment, OverallMarkdown: "Retained independent findings.", Groups: []FindingGroup{}}
	for _, f := range data.Findings {
		grouping.Groups = append(grouping.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct issue in audited inventory."})
	}
	body, err := json.Marshal(grouping)
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, body, 0600)
}

func TestExtractionFailureEvidence(t *testing.T) {
	for _, c := range []struct {
		name, body, output string
		failure            error
		class              reviewer.Classification
		calls              int
	}{
		{"malformed", "A real finding.", "{}", nil, reviewer.InvalidOutput, 1},
		{"missing output", "A real finding.", "", nil, reviewer.InvalidOutput, 1},
		{"native failure", "A real finding.", "", &reviewer.Error{Classification: reviewer.NativeFailed, Phase: "native", Message: "failure"}, reviewer.NativeFailed, 1},
		{"cancelled", "A real finding.", "", context.Canceled, reviewer.Cancelled, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			input, err := ComposeModelInput([]ProviderSource{{Provider: "claude", ReviewerID: "claude-medium", Attempt: "attempt", Body: []byte(c.body)}}, []byte(hunkDiff))
			if err != nil {
				t.Fatal(err)
			}
			result, err := RunPipeline(telemetry.Local(context.Background(), "normalize", "run"), replayNormalizer{output: c.output, failure: c.failure, omit: c.name == "missing output"}, PipelineWork{Model: "controlled", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
			if reviewer.Classify(err) != c.class || result.Final != nil || len(result.Log) != c.calls {
				t.Fatalf("outcome: %v calls=%d", err, len(result.Log))
			}
			if result.Log[0].Classification != string(c.class) || result.Log[0].ValidationFailure == "" || result.Log[0].ReviewerID != "claude-medium" {
				t.Fatalf("misleading evidence: %+v", result.Log[0])
			}
			if !strings.Contains(logs.String(), "normalization_extract_completed") || !strings.Contains(logs.String(), `"outcome":"failed"`) || strings.Contains(logs.String(), c.body) {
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
			input, err := ComposeModelInput([]ProviderSource{{Provider: "claude", ReviewerID: "instance", Body: []byte(body)}}, []byte(hunkDiff))
			if err != nil {
				t.Fatal(err)
			}
			n := replayNormalizer{spans: []SourceSegment{{Text: body, Kind: "context", Reason: "Explicitly no actionable findings."}}}
			result, err := RunPipeline(ctx, n, PipelineWork{Model: "controlled", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
			if reviewer.Classify(err) != want {
				t.Fatalf("classification: %v", err)
			}
			if want != reviewer.Success && (len(result.Log) != 0 || result.Final != nil) {
				t.Fatal("preflight failure invoked model or produced output")
			}
			if want == reviewer.Success && (result.Final == nil || len(result.Findings) != 0) {
				t.Fatal("invented findings or lost clean review")
			}
			if !strings.Contains(logs.String(), "normalization_extract_completed") || strings.Contains(logs.String(), body) {
				t.Fatal("missing or unsafe preflight diagnostics")
			}
		})
	}
}
