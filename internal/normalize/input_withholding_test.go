package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func assertWithheldInput(t *testing.T, err error, op Operation, input []byte) {
	t.Helper()
	var rejected *reviewer.Error
	if !errors.As(err, &rejected) || rejected.Classification != reviewer.CredentialDetected || rejected.Phase != string(op) || rejected.DiscardedSHA256 != sha256Hex(input) {
		t.Fatalf("withholding lost operation or actual input identity: %v", err)
	}
	if strings.Contains(reviewer.FailureMessage(err), "hunter2") || strings.Contains(reviewer.FailureMessage(err), "postgres:") {
		t.Fatal("credential in error prose")
	}
}

func TestSourceCredentialWithholdingBeforeExtractionAndGrouping(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	for _, credential := range []string{`"url": "postgres://admin:hunter2@db"`, `"url": "postgres:\/\/admin:hunter2@db"`} {
		for _, introduction := range []bool{true, false} {
			body := "Finding.\n\n" + credential
			if introduction {
				body = credential + "\n\nFinding."
			}
			source := ProviderSource{Provider: reviewer.Codex, ReviewerID: "frozen-reviewer", Model: "frozen", Attempt: "frozen-attempt", Body: []byte(body)}
			start := strings.Index(body, "Finding.")
			f := SourceFinding{ID: "frozen-reviewer-entry-1", ReviewerID: source.ReviewerID, ReviewerDisplay: source.DisplayName(), Provider: source.Provider, Model: source.Model, Attempt: source.Attempt, SourceSHA256: sha256Hex(source.Body), Start: start, End: start + 8, Text: "Finding.", Comment: "### Finding\n\nA concern."}
			for _, op := range []Operation{OpExtract, OpGroup} {
				calls := 0
				agent := inputBoundaryAgent(func(Request) error { calls++; return errors.New("unexpected model call") })
				var result PipelineResult
				var err error
				if op == OpExtract {
					result, err = RunExtraction(context.Background(), agent, coreWork(t), source)
				} else {
					result, err = RunGrouping(context.Background(), agent, coreWork(t), []ProviderSource{source}, []SourceFinding{f})
				}
				assertWithheldInput(t, err, op, source.Body)
				if calls != 0 || len(result.Log) != 0 || result.Inspected != nil || len(result.Extraction) != 0 || result.Final != nil || bytes.Contains(result.LogBytes, []byte("hunter2")) {
					t.Fatal("withheld source reached model, call history or output")
				}
			}
		}
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "postgres:") {
		t.Fatal("withheld source in operational log")
	}
}

func TestModelInputWithholdingBackstopAndDirectCodexRequest(t *testing.T) {
	for _, op := range []Operation{OpExtract, OpGroup} {
		for _, credential := range []string{`"url": "postgres://admin:hunter2@db"`, `"url": "postgres:\/\/admin:hunter2@db"`} {
			input := []byte("Finding.\n\n" + credential)
			if op == OpGroup {
				input, _ = json.Marshal(groupingInput{Findings: []groupingFinding{{ID: "codex-entry-1", Source: string(input), Comment: "### Finding\n\nA concern."}}})
			}
			calls := 0
			agent := inputBoundaryAgent(func(Request) error { calls++; return errors.New("unexpected model call") })
			var result PipelineResult
			raw, err := callModel(context.Background(), agent, coreWork(t), op, input, &result)
			assertWithheldInput(t, err, op, input)
			if calls != 0 || raw.SHA256 != "" || len(raw.Body) != 0 || len(result.Log) != 0 {
				t.Fatal("input hash misrepresented as model output")
			}
			runner := &correctingRunner{t: t, respond: func(int, reviewer.ProcessSpec, string) (string, string) {
				t.Fatal("rejected input launched native agent")
				return "", ""
			}}
			cfg, req := correctionFixture(t, runner)
			req.Operation = op
			if err := os.WriteFile(req.InputPath, input, 0600); err != nil {
				t.Fatal(err)
			}
			err = NewDispatch(cfg).Normalize(context.Background(), req)
			assertWithheldInput(t, err, op, input)
			if len(runner.calls) != 0 {
				t.Fatal("rejected input entered native runner")
			}
			for _, path := range []string{req.OutputPath, correctionHistoryPath(req.OutputPath)} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("rejected input created normalization output/history")
				}
			}
		}
	}
}

func TestNativeInputRejectionDoesNotInventModelOutput(t *testing.T) {
	source := ProviderSource{Provider: reviewer.Codex, Model: "frozen", Attempt: "one", Body: []byte("Finding.")}
	f := SourceFinding{ID: "codex-entry-1", Provider: source.Provider, Model: source.Model, Attempt: source.Attempt, ReviewerDisplay: source.DisplayName(), SourceSHA256: sha256Hex(source.Body), Start: 0, End: 8, Text: "Finding.", Comment: "### Finding\n\nA concern."}
	runner := &correctingRunner{t: t, respond: func(int, reviewer.ProcessSpec, string) (string, string) {
		t.Fatal("input rejection launched provider")
		return "", ""
	}}
	cfg, _ := correctionFixture(t, runner)
	var withheld []byte
	// Fault injection at the request file boundary: the direct normalizer
	// must screen bytes it actually reads, even after the host's first check.
	agent := inputBoundaryAgent(func(req Request) error {
		withheld, _ = json.Marshal(groupingInput{Findings: []groupingFinding{{ID: f.ID, Source: `"url": "postgres:\/\/admin:hunter2@db"`, Comment: f.Comment}}})
		if err := os.WriteFile(req.InputPath, withheld, 0600); err != nil {
			return err
		}
		return NewDispatch(cfg).Normalize(context.Background(), req)
	})
	result, err := RunGrouping(context.Background(), agent, coreWork(t), []ProviderSource{source}, []SourceFinding{f})
	assertWithheldInput(t, err, OpGroup, withheld)
	if result.Inspected == nil || result.Inspected.SHA256 != "" || result.Inspected.Body != nil || len(result.Log) != 1 || len(runner.calls) != 0 {
		t.Fatal("input rejection fabricated a model output identity or launched provider")
	}
	if result.Log[0].OutputSHA256 != "" || result.Log[0].DiscardedSHA256 != "" || bytes.Contains(result.LogBytes, []byte("hunter2")) {
		t.Fatal("input rejection mislabeled as output or leaked into call log")
	}
}
