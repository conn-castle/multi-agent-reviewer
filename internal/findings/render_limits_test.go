package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// TestRunConsolidationRejectsRenderLimitOverflow validates the rendered review against GitHub's publication
// limits; an overflow is invalid output, never a truncated publication.
func TestRunConsolidationRejectsRenderLimitOverflow(t *testing.T) {
	longComment := func(n int) string { return "### Finding\n\n" + strings.Repeat("a", n-len("### Finding\n\n")) }
	for _, tc := range []struct {
		name, want   string
		model, label string
		// roster is the number of reviewers that report the source; grouped
		// puts all their findings in one group.
		roster  int
		grouped bool
		source  func() string
		entries func(string) []coreEntry
	}{
		{
			name: "inline comment count",
			want: "inline comment count exceeds the limit",
			source: func() string {
				var b strings.Builder
				for i := 0; i <= MaxInlineComments; i++ {
					fmt.Fprintf(&b, "Stale widget label number %d.\n", i)
				}
				return b.String()
			},
			entries: func(src string) []coreEntry {
				var out []coreEntry
				for i := 0; i <= MaxInlineComments; i++ {
					e := coreFinding(src, fmt.Sprintf("Stale widget label number %d.\n", i), fmt.Sprintf("### Stale label %d\n\nUpdate the label.", i))
					e.Path, e.Line, e.Quote = "README", 1, "widget"
					out = append(out, e)
				}
				return out
			},
		},
		{
			name:   "overall markdown size",
			want:   "overall markdown exceeds the size limit",
			source: func() string { return "First general concern.\n\nSecond general concern.\n" },
			entries: func(src string) []coreEntry {
				return []coreEntry{
					coreFinding(src, "First general concern.\n", longComment(MaxOverallMarkdownBytes/2)),
					coreFinding(src, "Second general concern.\n", longComment(MaxOverallMarkdownBytes/2)),
				}
			},
		},
		{
			// The finding tool bounds one comment to leave PublicationReserveBytes
			// for attribution, which a full roster of schema-valid reviewers
			// (128-character model IDs, 100-character labels) that all found
			// the same issue still exceeds through "Also found by".
			name:    "inline body size",
			want:    "inline comment body exceeds the size limit",
			model:   strings.Repeat("m", 128),
			label:   strings.Repeat("l", 100),
			roster:  10,
			grouped: true,
			source:  func() string { return "The widget label is stale.\n" },
			entries: func(src string) []coreEntry {
				e := coreFinding(src, "The widget label is stale.\n", longComment(findingCommentLimitBytes))
				e.Path, e.Line, e.Quote = "README", 1, "widget"
				return []coreEntry{e}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.model
			if model == "" {
				model = "gpt-5"
			}
			n := &coreAgent{entries: tc.entries, group: singletonGroups}
			if tc.grouped {
				n.group = func(f []consolidationFinding) any {
					g := Consolidation{Groups: []FindingGroup{{Representative: f[0].ID, Rationale: "Same concern."}}, Warnings: []FidelityWarning{}}
					for _, finding := range f {
						g.Groups[0].Members = append(g.Groups[0].Members, finding.ID)
					}
					return g
				}
			}
			sources := []ProviderSource{{Provider: "codex", Model: model, Attempt: "c1", Classification: "success", Body: []byte(tc.source())}}
			if tc.roster > 0 {
				sources = nil
				for i := 1; i <= tc.roster; i++ {
					sources = append(sources, ProviderSource{ReviewerID: fmt.Sprintf("codex-%02d", i), Label: tc.label, Reasoning: "xhigh", Provider: "codex", Model: model, Attempt: fmt.Sprintf("c%d", i), Classification: "success", Body: []byte(tc.source())})
				}
			}
			findings := normalizeAll(t, n, sources)
			result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, findings)
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Classification != reviewer.InvalidOutput || classified.Message != tc.want || result.Final != nil {
				t.Fatalf("err=%v final=%v", err, result.Final != nil)
			}
		})
	}
}

// Every pipeline record names the run and Consolidate attempt it belongs to.
func TestPipelineRecordsCarryRunAndConsolidationAttempt(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "normalize"))
	defer slog.SetDefault(prior)
	source := "Rarely, a retry could double-charge the customer.\n"
	n := &coreAgent{
		entries: func(src string) []coreEntry {
			return []coreEntry{coreFinding(src, source, "### Retries may double-charge\n\nA retry can charge twice.")}
		},
		group: func(f []consolidationFinding) any {
			g := singletonGroups(f).(Consolidation)
			g.Warnings = []FidelityWarning{{FindingID: f[0].ID, Reason: "Drops the qualifier."}}
			return g
		},
	}
	sources := []ProviderSource{{Provider: "codex", Model: "gpt-5", Attempt: "c1", Classification: "success", Body: []byte(source)}}
	work := coreWork(t)
	work.RunID, work.ConsolidationAttemptID = "abcdefghijklmnop", "normalattempt001"
	normalized, err := RunNormalize(context.Background(), n, work, sources[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunConsolidate(context.Background(), n, work, sources, normalized.Findings); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		msg, _ := record["msg"].(string)
		switch msg {
		case "normalization_extract_completed", "normalization_group_completed":
			t.Fatalf("redundant pipeline log: %v", record)
		case "consolidation_fidelity_warning":
			seen[msg] = true
			if record["run_id"] != "abcdefghijklmnop" || record["normalization_attempt_id"] != "normalattempt001" {
				t.Fatalf("uncorrelated %s: %v", msg, record)
			}
		}
	}
	if len(seen) != 1 {
		t.Fatalf("missing pipeline records: %v in %s", seen, logs.String())
	}
}

// A credential-bearing source is withheld before any model call; the error
// identifies the withheld source by hash so the committed manifest can keep
// the credential_detected classification.
func TestCredentialSourceIsWithheldWithItsIdentity(t *testing.T) {
	n := &coreAgent{entries: func(string) []coreEntry { t.Fatal("model was called for a credential-bearing source"); return nil }}
	body := []byte("The config leaks ghp_" + strings.Repeat("A", 36) + " in the fixture.\n")
	if !reviewer.ContainsCredential(body) {
		t.Fatal("test source does not contain a detectable credential")
	}
	result, err := RunNormalize(context.Background(), n, coreWork(t), ProviderSource{Provider: "codex", Model: "gpt-5", Attempt: "c1", Classification: "success", Body: body})
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Classification != reviewer.CredentialDetected || classified.DiscardedSHA256 != sha256Hex(body) {
		t.Fatalf("err=%v", err)
	}
	if n.count(OpNormalize) != 0 || result.Inspected != nil {
		t.Fatal("credential-bearing source reached the model")
	}
}

// A maximal escaped diagnostic must not turn a publishable review into a
// size-limit failure: guidance stays, the longest diagnostics are withheld
// first, a diagnostic that fits is kept over the note, and the note is shown
// only when it fits.
func TestRunConsolidationOmitsDiagnosticsThatWouldOverflowReview(t *testing.T) {
	const source = "General concern.\n"
	long := ProviderSource{Provider: reviewer.Muse, Model: "muse-spark", Classification: "native_failed",
		Failure: "worker diagnostic: " + strings.Repeat("[", 2048-len("worker diagnostic: "))}
	short := ProviderSource{Provider: reviewer.Grok, Model: "grok", Classification: "timed_out", Failure: "grok exec: timed_out: the provider did not finish within the time allowed"}
	available := ProviderSource{Provider: reviewer.Codex, Model: "gpt-5", Attempt: "c1", Classification: "success", Body: []byte(source)}
	render := func(t *testing.T, comment int, unavailable ...ProviderSource) string {
		t.Helper()
		text := "### Finding\n\n" + strings.Repeat("a", comment)
		n := &coreAgent{entries: func(src string) []coreEntry { return []coreEntry{coreFinding(src, source, text)} }, group: singletonGroups}
		findings := normalizeAll(t, n, []ProviderSource{available})
		result, err := RunConsolidate(context.Background(), n, coreWork(t), append([]ProviderSource{available}, unavailable...), findings)
		if err != nil || result.Final == nil {
			t.Fatalf("review not publishable: %v", err)
		}
		body := result.Final.Review.OverallMarkdown
		if len(body) > MaxOverallMarkdownBytes || !strings.Contains(body, text) || !strings.Contains(body, long.UnavailableSentence()) || !strings.Contains(body, short.UnavailableSentence()) {
			t.Fatalf("review lost guidance or findings (%d bytes)", len(body))
		}
		return body
	}
	// The sentences-only body grows byte for byte with the comment.
	withoutDiagnostics := func(s ProviderSource) ProviderSource { s.Failure = ""; return s }
	baseline := func(comment int) int {
		return len(render(t, comment, withoutDiagnostics(long), withoutDiagnostics(short)))
	}
	overhead := baseline(0)
	shown := func(body string, s ProviderSource) bool {
		return strings.Contains(body, "Diagnostic: "+LiteralMarkdown(s.Failure))
	}
	for _, tc := range []struct {
		name                    string
		slack                   int
		shortWithoutDiagnostic  bool
		long, short, note, base bool
	}{
		{name: "all fit", slack: 10000, long: true, short: true},
		{name: "longest withheld first", slack: 3000, short: true, note: true},
		{name: "short diagnostic fits without omission note", slack: 74, short: true},
		{name: "short diagnostic preferred over omission note", slack: len(DiagnosticsOmittedNote) + 5, short: true},
		{name: "omission note kept when no diagnostic fits", slack: len(DiagnosticsOmittedNote) + 5, shortWithoutDiagnostic: true, note: true},
		{name: "slack below note length", slack: len(DiagnosticsOmittedNote) / 2, base: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comment := MaxOverallMarkdownBytes - tc.slack - overhead
			second := short
			if tc.shortWithoutDiagnostic {
				second = withoutDiagnostics(short)
			}
			body := render(t, comment, long, second)
			if shown(body, long) != tc.long || shown(body, short) != tc.short || strings.Contains(body, DiagnosticsOmittedNote) != tc.note {
				t.Fatalf("long=%v short=%v note=%v", shown(body, long), shown(body, short), strings.Contains(body, DiagnosticsOmittedNote))
			}
			if tc.base && len(body) != baseline(comment) {
				t.Fatalf("fallback is %d bytes, sentences-only body is %d", len(body), baseline(comment))
			}
		})
	}
}
