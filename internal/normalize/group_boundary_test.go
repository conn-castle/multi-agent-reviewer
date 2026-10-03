package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const emptyListFinding = "Handle an empty list before accessing items[0]; otherwise an empty request panics."
const duplicateListFinding = "An empty items slice panics at items[0]. Check its length before indexing."
const timeoutFinding = "Set a timeout on the outbound request so an unresponsive server cannot block it indefinitely."

var exampleComments = map[string]string{
	emptyListFinding:     "### Guard empty list\n\nAn empty request panics at `items[0]`; handle the empty list first.",
	duplicateListFinding: "### Check slice length\n\nAn empty `items` slice panics at `items[0]`. Check its length before indexing.",
	timeoutFinding:       "### Add request timeout\n\nAn unresponsive server can block the outbound request indefinitely; set a timeout.",
}

// Each native paragraph is one finding with its own normalized comment.
func paragraphFindings(src string) []coreEntry {
	var out []coreEntry
	for _, part := range strings.Split(src, "\n\n") {
		out = append(out, coreFinding(src, part, exampleComments[part]))
	}
	return out
}

func TestGroupingThreeFindingsProducesTwoSelectedComments(t *testing.T) {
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
			ctx := telemetry.Local(context.Background(), "normalize", "example")
			sources := []ProviderSource{
				{Provider: "grok", Model: "grok-4.6", Attempt: "example-grok", Classification: "success", Body: []byte(emptyListFinding + "\n\n" + timeoutFinding)},
				{Provider: "claude", Model: "opus", Attempt: "example-claude", Classification: "success", Body: []byte(duplicateListFinding)},
			}
			var output Grouping
			n := &coreAgent{entries: paragraphFindings, group: func(findings []groupingFinding) any {
				ids := map[string]string{}
				for _, f := range findings {
					ids[f.Comment] = f.ID
				}
				output = Grouping{Groups: []FindingGroup{
					{Members: []string{ids[exampleComments[emptyListFinding]], ids[exampleComments[duplicateListFinding]]}, Representative: ids[exampleComments[duplicateListFinding]], Rationale: "Both report the same empty-slice panic; the Claude comment states the condition and fix directly."},
					{Members: []string{ids[exampleComments[timeoutFinding]]}, Representative: ids[exampleComments[timeoutFinding]], Rationale: "A separate outbound-request timeout issue."},
				}, Warnings: []FidelityWarning{}}
				if invalid {
					output.Groups = output.Groups[:1]
				}
				return output
			}}
			var findings []SourceFinding
			for _, s := range sources {
				extracted, err := RunExtraction(ctx, n, coreWork(t), s)
				if err != nil {
					t.Fatal(err)
				}
				findings = append(findings, extracted.Findings...)
			}
			result, err := RunGrouping(ctx, n, coreWork(t), sources, findings)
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
				for _, text := range []string{exampleComments[duplicateListFinding], exampleComments[timeoutFinding], "Claude · opus (primary)", "Also found by Grok · grok-4.6"} {
					if !strings.Contains(body, text) {
						t.Fatalf("missing %s", text)
					}
				}
				if strings.Contains(body, exampleComments[emptyListFinding]) || strings.Contains(body, emptyListFinding) {
					t.Fatal("published both duplicate comments")
				}
			}
			if !strings.Contains(logs.String(), "normalization_group_completed") || !strings.Contains(logs.String(), "group_findings") || strings.Contains(logs.String(), duplicateListFinding) {
				t.Fatal("missing/unsafe group telemetry")
			}
		})
	}
}
