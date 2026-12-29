package reviewindex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestSealedInventoryReadAndIssueOnce(t *testing.T) {
	const prefix = "runs/abcdefghijklmnop/"
	const folder = "review/codex/codex/codexattempt0001"
	key := prefix + folder + "/output/000001.gz"
	dir := t.TempDir()
	file := filepath.Join(dir, key)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("not the committed part"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.root.Close()
	p := projection{ctx: t.Context(), source: d, prefix: prefix, objects: map[string]object{}}
	attempts := map[string]*attempt{folder + "/" + manifests.ReviewResultFile: {
		review: &manifests.ReviewResult{Capture: &reviewer.SealedEvidence{
			Parts: []agentoutput.PartInfo{{Sequence: 1, Bytes: agentoutput.SealBytes, Size: 31, SHA256: strings.Repeat("a", 64)}},
		}},
	}}
	// An earlier read may inventory an object without verifying it against
	// the committed capture.
	if _, reason := p.read(key, agentoutput.MaxPartBytes); reason != "" {
		t.Fatal(reason)
	}
	p.checkSealedParts([]string{key}, attempts)
	if len(p.issues) != 1 || p.issues[0].Key != key || p.issues[0].Reason != mismatch {
		t.Fatalf("inventoried part issues=%+v", p.issues)
	}
	seen := p.objects[key]
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	p.checkSealedParts([]string{key}, attempts)
	if len(p.issues) != 1 || p.objects[key] != seen {
		t.Fatalf("an already checked part was read again: issues=%+v", p.issues)
	}
}

func TestFindingsProjectionDoesNotRetainCallLogs(t *testing.T) {
	const run, id, providerID = "abcdefghijklmnop", "normalization001", "codexattempt0001"
	const timestamp = "2026-09-07T00:00:00Z"
	root := t.TempDir()
	d, err := openDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.root.Close()
	p := projection{ctx: t.Context(), source: d, run: run, prefix: "runs/" + run + "/", manifestReason: missing, objects: map[string]object{}}
	_, inputHash := artifacts.HashBytes([]byte("fixture input"))
	for _, op := range []findings.Operation{findings.OpNormalize, findings.OpConsolidate} {
		t.Run(string(op), func(t *testing.T) {
			log := testevidence.IndentedJSON(t, []findings.CallRecord{{
				Agent: "codex", Operation: string(op), Sequence: 1, Input: "fixture input", InputSHA256: inputHash,
			}})
			size, sum := artifacts.HashBytes(log)
			pin := &manifests.RetainedObject{Path: "call-log", SizeBytes: size, SHA256: sum}
			var body []byte
			var err error
			var a attempt
			if op == findings.OpNormalize {
				m := manifests.NormalizationAttempt{SchemaVersion: manifests.NormalizationAttemptSchema, RunID: run,
					Provider: "codex", Agent: "codex", ProviderAttemptID: providerID, ConsolidationAttemptID: id,
					Outcome: "failed", Classification: "native_failed", StartedAt: timestamp, CompletedAt: timestamp}
				m.CallLog = pin
				body, err = manifests.EncodeNormalizeResult(manifests.NormalizeResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements(), CallLog: log})
				a = attempt{kind: "normalize", rel: manifests.NormalizeResultPath("codex", id)}
			} else {
				m := manifests.ConsolidationAttempt{SchemaVersion: manifests.ConsolidationAttemptSchema, RunID: run,
					Agent: "codex", Model: "fixture", Reasoning: "low", ConsolidationAttemptID: id,
					Outcome: "failed", Classification: "native_failed", StartedAt: timestamp, CompletedAt: timestamp}
				m.CallLog = pin
				body, err = manifests.EncodeConsolidateResult(manifests.ConsolidateResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements(), CallLog: log})
				a = attempt{kind: "consolidate", rel: manifests.ConsolidateResultPath(id)}
			}
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(root, p.key(a.rel))
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if reason := p.readAttempt(&a, nil); reason != "" {
				t.Fatalf("projection rejected valid attempt: %s", reason)
			}
			if a.normalizeResult != nil && a.normalizeResult.CallLog != nil || a.consolidateResult != nil && a.consolidateResult.CallLog != nil {
				t.Fatal("projection retained a verified call log it does not use")
			}
			if err := os.WriteFile(file, body[:len(body)-8], 0o600); err != nil {
				t.Fatal(err)
			}
			if reason := p.readAttempt(&a, nil); reason != invalid {
				t.Fatalf("projection accepted truncated attempt: %s", reason)
			}
		})
	}
}
