package findings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// A valid selected consolidation result survives a supplementary follower gap.
// Required stream files, lineage, output validation and persistence still use
// their normal owning-stage checks. A real failing process retains its failure.
func TestCodexFindingsAgentSupplementaryCaptureDoesNotReplaceOutcome(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "validated success", true: "native failure"}[fail], func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, nil)
			dir := filepath.Join(t.TempDir(), "evidence")
			ref := &reviewer.EvidenceReference{}
			if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: dir, Prefix: "native", Provider: reviewer.Codex, Operation: "group", Result: ref}); err != nil {
				t.Fatal(err)
			}
			replaced := false
			cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				result, err := r.Run(ctx, spec)
				if spec.Args[1] == "wait" && !replaced {
					var observation dispatchObservation
					if err := json.Unmarshal(result.Stdout, &observation); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(filepath.Dir(observation.ResultPath), "provider.stdout")
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("replacement supplementary progress\n"), 0600); err != nil {
						t.Fatal(err)
					}
					replaced = true
					if fail {
						result.Zero()
						return (reviewer.NativeRunner{}).Run(ctx, reviewer.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 7"}})
					}
				}
				return result, err
			})
			err := NewDispatch(cfg).Run(context.Background(), req)
			want := reviewer.Success
			if fail {
				want = reviewer.NativeFailed
			}
			if reviewer.Classify(err) != want {
				t.Fatalf("native outcome changed: %v", err)
			}
			if !replaced || ref.Complete || ref.Gap == "" {
				t.Fatalf("follower failure not honestly retained: %+v", ref)
			}
			data, readErr := os.ReadFile(filepath.Join(dir, "index.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			var index reviewer.EvidenceIndex
			if err := json.Unmarshal(data, &index); err != nil {
				t.Fatal(err)
			}
			if index.Complete || !strings.Contains(string(data), "native diagnostic file was replaced") {
				t.Fatalf("missing capture gap: %s", data)
			}
			body, readErr := os.ReadFile(req.OutputPath)
			if fail {
				if !os.IsNotExist(readErr) || !strings.Contains(err.Error(), "native diagnostic file was replaced") {
					t.Fatalf("failed result published or secondary lost: %v %v", err, readErr)
				}
			} else if readErr != nil || string(body) != validSelection {
				t.Fatalf("valid normalization lost: %v %q", readErr, body)
			}
		})
	}
}

func TestCodexFindingsAgentElevenCorrectionsRetainCompleteEvidence(t *testing.T) {
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
		if attempt <= 10 {
			return invalidSelection, handle
		}
		return submitConsolidationFixture(t, spec, validSelection), handle
	}}
	cfg, req := correctionFixture(t, r)
	dir := filepath.Join(t.TempDir(), "evidence")
	ref := &reviewer.EvidenceReference{}
	if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: dir, Prefix: "native", Provider: reviewer.Codex, Operation: "group", Result: ref}); err != nil {
		t.Fatal(err)
	}
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !ref.Complete || len(readTurns(t, req.OutputPath)) != 11 {
		t.Fatalf("eleven small turns lost evidence: %+v", ref)
	}
}
