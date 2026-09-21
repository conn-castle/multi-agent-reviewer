package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const emptyListFinding = "Handle an empty list before accessing items[0]; otherwise an empty request panics."
const duplicateListFinding = "An empty items slice panics at items[0]. Check its length before indexing."
const timeoutFinding = "Set a timeout on the outbound request so an unresponsive server cannot block it indefinitely."

type groupingExample struct {
	input   []byte
	output  Grouping
	invalid bool
}

func (n *groupingExample) Normalize(ctx context.Context, req Request) error {
	if req.Operation == OpExtract {
		body, err := os.ReadFile(req.InputPath)
		if err != nil {
			return err
		}
		var spans []SourceSegment
		for _, part := range strings.Split(string(body), "\n\n") {
			spans = append(spans, SourceSegment{Text: part, Kind: "finding"})
		}
		return (replayNormalizer{spans: spans}).Normalize(ctx, req)
	}
	var data struct{ Findings []SourceFinding }
	var err error
	n.input, err = os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(n.input, &data); err != nil {
		return err
	}
	var first, duplicate, timeout string
	for _, f := range data.Findings {
		switch f.Text {
		case emptyListFinding:
			first = f.ID
		case duplicateListFinding:
			duplicate = f.ID
		case timeoutFinding:
			timeout = f.ID
		}
	}
	n.output = Grouping{Event: EventComment, OverallMarkdown: "Two issues: empty-input handling and a missing request timeout.", Groups: []FindingGroup{
		{Members: []string{first, duplicate}, Representative: duplicate, Rationale: "Both report the same empty-slice panic; the Claude comment states the condition and fix directly."},
		{Members: []string{timeout}, Representative: timeout, Rationale: "A separate outbound-request timeout issue."},
	}}
	if n.invalid {
		n.output.Groups = n.output.Groups[:1]
	}
	body, err := json.Marshal(n.output)
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, body, 0600)
}

func TestGroupingThreeFindingsProducesTwoOriginalComments(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		name := "complete"
		if invalid {
			name = "omitted finding"
		}
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			input, err := ComposeModelInput([]ProviderSource{
				{Provider: "grok", Model: "grok-4.6", Attempt: "example-grok", Classification: "success", Body: []byte(emptyListFinding + "\n\n" + timeoutFinding)},
				{Provider: "claude", Model: "opus", Attempt: "example-claude", Classification: "success", Body: []byte(duplicateListFinding)},
			}, []byte(hunkDiff))
			if err != nil {
				t.Fatal(err)
			}
			n := &groupingExample{invalid: invalid}
			result, err := RunPipeline(telemetry.Local(context.Background(), "normalize", "example"), n, PipelineWork{Model: "controlled", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
			seen := map[string]int{}
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var row struct {
					Event telemetry.Event `json:"event"`
				}
				if json.Unmarshal(line, &row) != nil {
					t.Fatal("bad timing log")
				}
				e := row.Event
				if e.Name != "extract_source" {
					continue
				}
				if e.Provider != "grok" && e.Provider != "claude" || e.ReviewerID != e.Provider || e.AttemptID != "example-"+e.Provider || e.RunID != "example" {
					t.Fatalf("uncorrelated extract: %+v", e)
				}
				seen[e.Provider]++
			}
			if seen["grok"] != 2 || seen["claude"] != 2 {
				t.Fatalf("missing extract spans: %v", seen)
			}
			if invalid {
				if reviewer.Classify(err) != reviewer.InvalidOutput || result.Final != nil {
					t.Fatalf("accepted omission: %v", err)
				}
				last := result.Log[len(result.Log)-1]
				if last.Classification != "invalid_output" || !strings.Contains(last.ValidationFailure, "omitted") || !bytes.Contains(result.LogBytes, []byte("omitted")) {
					t.Fatal("validation failure missing from retained call log")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Findings) != 3 || len(result.Groups) != 2 || result.Final == nil {
					t.Fatal("incorrect count")
				}
				body := result.Final.Review.OverallMarkdown
				for _, text := range []string{duplicateListFinding, timeoutFinding, "Claude · opus (primary)", "Also found by Grok · grok-4.6"} {
					if !strings.Contains(body, text) {
						t.Fatalf("missing %s", text)
					}
				}
				if strings.Contains(body, emptyListFinding) {
					t.Fatal("published both duplicate comments")
				}
				capture, _ := json.Marshal(map[string]any{"input": json.RawMessage(n.input), "output": n.output, "rendered": result.Final.Review})
				t.Logf("group_boundary_example=%s", capture)
			}
			if !strings.Contains(logs.String(), "normalization_group_completed") || !strings.Contains(logs.String(), "group_findings") || strings.Contains(logs.String(), duplicateListFinding) {
				t.Fatal("missing/unsafe group telemetry")
			}
		})
	}
}
