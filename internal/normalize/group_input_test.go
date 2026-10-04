package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type inputBoundaryAgent func(Request) error

func (f inputBoundaryAgent) Normalize(_ context.Context, req Request) error { return f(req) }

func TestGroupingCompletePR38ContextAndHostPlacement(t *testing.T) {
	body, err := os.ReadFile("testdata/pr38-claude-caveats.txt")
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := os.ReadFile("testdata/pr38-claude-caveats-extraction.json")
	if err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{Provider: reviewer.Claude, ReviewerID: "claude-instance", Label: "chosen label", Model: "opus", Reasoning: "high", Attempt: "immutable-attempt", Body: body}
	unavailable := ProviderSource{Provider: reviewer.Muse, Model: "muse-spark", Classification: "usage_limit", Failure: "muse exec: usage_limit: subscription quota was exhausted; vendor reports usage window resets at 2026-10-05T00:00:00Z"}
	findings, err := ValidateExtraction(source, artifact)
	if err != nil || len(findings) != 2 {
		t.Fatalf("retained extraction: %v", err)
	}
	before, _ := json.Marshal(findings)
	work := coreWork(t)
	work.Diff = []byte("diff --git a/internal/management/settings.js b/internal/management/settings.js\n--- a/internal/management/settings.js\n+++ b/internal/management/settings.js\n@@ -8 +8 @@\n-old\n+new\ndiff --git a/internal/management/settings.html b/internal/management/settings.html\n--- a/internal/management/settings.html\n+++ b/internal/management/settings.html\n@@ -40 +40 @@\n-old\n+new\n")
	calls := 0
	runner := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		calls++
		match := groupingInputFile.FindSubmatch(spec.Stdin)
		if match == nil {
			t.Fatal("production dispatch prompt did not name grouping input")
		}
		input, err := os.ReadFile(string(match[1]))
		if err != nil {
			t.Fatal(err)
		}
		var envelope map[string][]map[string]string
		if err := json.Unmarshal(input, &envelope); err != nil {
			t.Fatal(err)
		}
		if len(envelope) != 1 || len(envelope["findings"]) != 2 {
			t.Fatal("unexpected input envelope")
		}
		for i, f := range envelope["findings"] {
			if len(f) != 3 || f["id"] != findings[i].ID || f["source"] != string(body) || f["comment"] != findings[i].Comment {
				t.Fatal("grouping input lost exact full source/comment or added host metadata")
			}
			if !strings.Contains(f["source"], "neither is confirmed by a test run") || !strings.Contains(f["source"], "The other changes look correct to me") {
				t.Fatal("original caveats/conclusion missing")
			}
		}
		groups := []FindingGroup{}
		for _, f := range findings {
			groups = append(groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Separate concerns."})
		}
		// The controlled response verifies advisory handling, not live judgment.
		out, _ := json.Marshal(Grouping{Groups: groups, Warnings: []FidelityWarning{{FindingID: findings[0].ID, Reason: "Controlled advisory warning."}}})
		return string(out), session
	}}
	cfg, _ := correctionFixture(t, runner)
	result, err := RunGrouping(context.Background(), NewCodex(cfg), work, []ProviderSource{source, unavailable}, findings)
	if err != nil || calls != 1 || result.Final == nil {
		t.Fatalf("group: %v", err)
	}
	after, _ := json.Marshal(findings)
	if !bytes.Equal(before, after) || !bytes.Equal(body, source.Body) {
		t.Fatal("immutable host input changed")
	}
	if len(result.Final.Review.InlineComments) != 2 || len(result.Warnings) != 1 {
		t.Fatal("placement/advisory behavior changed")
	}
	for i, comment := range result.Final.Review.InlineComments {
		f := findings[i]
		if comment.Path != f.Path || comment.Line != f.Line || comment.Side != f.Side || comment.Body != "**"+source.DisplayName()+" (primary)**\n\n"+f.Comment {
			t.Fatal("host attribution, placement or normalized comment changed")
		}
	}
	if strings.Contains(result.Final.Review.OverallMarkdown, "neither is confirmed") {
		t.Fatal("native introduction published")
	}
	if !strings.Contains(result.Final.Review.OverallMarkdown, LiteralMarkdown(unavailable.Failure)) {
		t.Fatal("host quota diagnostic was not presented")
	}
}

func TestGroupingInputGuardsBeforeModelCall(t *testing.T) {
	for _, scenario := range []string{"credential in introduction", "credential in conclusion", "invalid source UTF-8", "changed immutable source", "13 MiB repeated source overflow", "13 MiB serialized escape overflow", "zero findings"} {
		t.Run(scenario, func(t *testing.T) {
			body := []byte("Introduction.\nFinding.\nConclusion.")
			start := bytes.Index(body, []byte("Finding."))
			want := reviewer.CredentialDetected
			switch scenario {
			case "credential in introduction":
				body = []byte("sk-ant-api03-" + strings.Repeat("A", 24) + "\nFinding.\nConclusion.")
				start = bytes.Index(body, []byte("Finding."))
			case "credential in conclusion":
				body = append(body, []byte("\nsk-ant-api03-"+strings.Repeat("A", 24))...)
			case "invalid source UTF-8":
				body = append(body, 0xff)
				want = reviewer.InvalidRequest
			case "13 MiB repeated source overflow":
				body = []byte("Finding." + strings.Repeat("a", int(NativeBodyLimitBytes)-8))
				start = 0
				want = reviewer.InvalidRequest
			case "13 MiB serialized escape overflow":
				body = []byte("Finding.\n" + strings.Repeat(`"\`, 360000))
				start = 0
				want = reviewer.InvalidRequest
				if len(body) > int(NativeBodyLimitBytes) || 10*len(body) >= ModelInputLimitBytes {
					t.Fatal("fixture must fit native and unescaped cumulative bounds")
				}
			case "changed immutable source":
				want = reviewer.InvalidRequest
			case "zero findings":
				want = reviewer.Success
			}
			s := ProviderSource{Provider: reviewer.Codex, Model: "frozen", Attempt: "one", Body: body}
			f := SourceFinding{ID: "codex-entry-1", Provider: s.Provider, Model: s.Model, Attempt: s.Attempt, ReviewerDisplay: s.DisplayName(), SourceSHA256: sha256Hex(body), Start: start, End: start + 8, Text: "Finding.", Comment: "### Finding\n\nA normalized concern."}
			findings := []SourceFinding{f}
			if scenario == "13 MiB repeated source overflow" {
				for i := 2; i <= 14; i++ {
					next := f
					next.ID = fmt.Sprintf("codex-entry-%d", i)
					findings = append(findings, next)
				}
			}
			if scenario == "13 MiB serialized escape overflow" {
				for i := 2; i <= 10; i++ {
					next := f
					next.ID = fmt.Sprintf("codex-entry-%d", i)
					findings = append(findings, next)
				}
			}
			if scenario == "changed immutable source" {
				s.Body = bytes.ReplaceAll(body, []byte("Introduction"), []byte("Replacement!"))
			}
			if scenario == "zero findings" {
				findings = nil
			}
			calls := 0
			agent := inputBoundaryAgent(func(Request) error { calls++; return fmt.Errorf("unexpected model call") })
			result, err := RunGrouping(context.Background(), agent, coreWork(t), []ProviderSource{s}, findings)
			if calls != 0 || reviewer.Classify(err) != want {
				t.Fatalf("calls=%d class=%s err=%v", calls, reviewer.Classify(err), err)
			}
			if strings.HasPrefix(scenario, "13 MiB") && !strings.Contains(reviewer.FailureMessage(err), "13 MiB") {
				t.Fatal("overflow not actionable")
			}
			if scenario == "zero findings" && (result.Final == nil || len(result.Log) != 0) {
				t.Fatal("empty grouping was not rendered without model")
			}
		})
	}
}

func TestCodexGroupingCorrectionMinimalAndRetainedInputs(t *testing.T) {
	for _, input := range []string{groupFixtureFinding, legacyGroupFixtureFinding} {
		t.Run(fmt.Sprintf("legacy=%v", input == legacyGroupFixtureFinding), func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
				if attempt == 1 {
					return `{"groups":[{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}],"warnings":[{"finding_id":"invented","reason":"Unsupported warning."}]}`, session
				}
				if !strings.Contains(string(spec.Stdin), "unknown finding") || strings.Contains(string(spec.Stdin), "source_sha256") {
					t.Error("correction did not use task identifiers")
				}
				return validSelection, session
			}}
			cfg, req := correctionFixture(t, r)
			if err := os.WriteFile(req.InputPath, []byte(`{"findings":[`+input+`]}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := NewCodex(cfg).Normalize(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			turns := readTurns(t, req.OutputPath)
			if len(turns) != 2 || !reflect.DeepEqual([]string{turns[0].SessionID, turns[0].ProviderSessionID}, []string{turns[1].SessionID, turns[1].ProviderSessionID}) {
				t.Fatal("correction did not preserve session and validation")
			}
		})
	}
}
