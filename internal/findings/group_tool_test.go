package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestGroupToolsRejectImmediatelyAndPreserveAcceptedState(t *testing.T) {
	dir := t.TempDir()
	input := writeFile(t, dir, "input.json", `{"findings":[{"id":"a","source":"one","comment":"one"},{"id":"b","source":"two","comment":"two"}]}`)
	state := filepath.Join(dir, "groups.json")
	run := func(payload string, code int, args ...string) map[string]any {
		t.Helper()
		var out bytes.Buffer
		got := RunGroupTool(args, strings.NewReader(payload), &out, io.Discard, func(key string) string {
			return map[string]string{"MAR_GROUPS_INPUT": input, "MAR_GROUPS_STATE": state}[key]
		})
		var response map[string]any
		if got != code || json.Unmarshal(out.Bytes(), &response) != nil {
			t.Fatalf("%v: status %d response %q", args, got, out.String())
		}
		if code != 0 && (response["constraint"] == "" || response["error"] == "") {
			t.Fatal("rejection lacks actionable diagnostic")
		}
		return response
	}
	groupA := `{"members":["a"],"representative":"a","rationale":"Distinct."}`
	run(groupA, 0, "add")
	before, _ := os.ReadFile(state)
	for _, payload := range []string{
		`{"members":["unknown"],"representative":"unknown","rationale":"Unknown."}`,
		`{"members":["a","b"],"representative":"a","rationale":"Repeated accepted ID."}`,
		`{"members":["b","b"],"representative":"b","rationale":"Repeated member."}`,
		`{"members":["b"],"representative":"a","rationale":"Nonmember."}`,
		`{"members":[],"representative":"b","rationale":"Empty."}`,
		`{"members":["b"],"representative":"b","rationale":" "}`,
		`{"members":["b"],"representative":"b","rationale":"Fine.","comment":"Rewrite"}`,
		`{"members":["b"],"members":["a"],"representative":"b","rationale":"Ambiguous."}`,
		`{"members":["b"],"Members":["a"],"representative":"b","rationale":"Aliased field."}`,
		`{"Members":["b"],"Representative":"b","Rationale":"Wrong casing."}`,
		`{"members":["b",null],"representative":"b","rationale":"Null."}`,
		`{"members":["b"],"representative":"b","rationale":"Fine."} {}`,
	} {
		run(payload, 1, "add")
		after, _ := os.ReadFile(state)
		if !bytes.Equal(before, after) {
			t.Fatalf("rejection changed accepted state: %s", payload)
		}
	}
	run(`{"finding_id":"unknown","reason":"Unknown."}`, 1, "warn")
	run(`{"finding_id":"a","reason":" "}`, 1, "warn")
	missing := run("", 1, "finish")
	if !strings.Contains(missing["error"].(string), "b") {
		t.Fatal("finish does not identify uncovered finding")
	}
	groupB := `{"members":["b"],"representative":"b","rationale":"Separate."}`
	run(groupB, 0, "add")
	run(`{"finding_id":"b","reason":"Suspected fidelity change."}`, 0, "warn")
	run("", 0, "finish")
	completed, _ := os.ReadFile(state)
	if run(groupA, 0, "add")["unchanged"] != true {
		t.Fatal("exact retry is not idempotent")
	}
	after, _ := os.ReadFile(state)
	if !bytes.Equal(completed, after) {
		t.Fatal("idempotent retry cleared completion")
	}
	listed := run("", 0, "list")
	if listed["complete"] != true || len(listed["uncovered"].([]any)) != 0 {
		t.Fatal("finish did not persist coverage")
	}
	run("", 0, "remove", "--id", "a")
	if run("", 0, "list")["complete"] != false {
		t.Fatal("edit left complete state")
	}
	run("", 1, "finish")
	run(groupA, 0, "add")
	run("", 0, "unwarn", "--id", "b")
	run("", 0, "finish")
	raw, _ := os.ReadFile(state)
	var doc GroupDocument
	if strictGroupJSON(raw, &doc) != nil || len(doc.Groups) != 2 || len(doc.Warnings) != 0 || !doc.Complete {
		t.Fatal("same-session correction did not persist")
	}
	// Completed state from another input is never accepted or changed.
	writeFile(t, dir, "input.json", `{"findings":[{"id":"a"},{"id":"c"}]}`)
	run("", 1, "list")
	after, _ = os.ReadFile(state)
	if !bytes.Equal(raw, after) {
		t.Fatal("stale-input rejection changed state")
	}
}

func TestConcurrentGroupSubmissionsDoNotLoseState(t *testing.T) {
	dir := t.TempDir()
	input := writeFile(t, dir, "input.json", `{"findings":[{"id":"a"},{"id":"b"}]}`)
	state := filepath.Join(dir, "groups.json")
	env := func(k string) string {
		return map[string]string{"MAR_GROUPS_INPUT": input, "MAR_GROUPS_STATE": state}[k]
	}
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			raw, _ := json.Marshal(FindingGroup{Members: []string{id}, Representative: id, Rationale: "Distinct."})
			var out bytes.Buffer
			if RunGroupTool([]string{"add"}, bytes.NewReader(raw), &out, io.Discard, env) != 0 {
				t.Errorf("%s: %s", id, out.String())
			}
		}(id)
	}
	wg.Wait()
	var out bytes.Buffer
	if RunGroupTool([]string{"finish"}, nil, &out, io.Discard, env) != 0 {
		t.Fatalf("lost concurrent submission: %s", out.String())
	}
}

func TestConsolidationIgnoresFinalChatAndRequiresToolFinish(t *testing.T) {
	for _, mode := range []string{"completed", "unfinished", "no-tools"} {
		t.Run(mode, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
				if attempt == 1 && mode == "unfinished" {
					var out bytes.Buffer
					raw := `{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Saved through tools."}`
					if RunGroupTool([]string{"add"}, strings.NewReader(raw), &out, io.Discard, func(k string) string { return envValue(spec.ExtraEnv, k) }) != 0 {
						t.Fatal(out.String())
					}
				} else if mode == "unfinished" && attempt > 1 {
					var out bytes.Buffer
					if RunGroupTool([]string{"finish"}, nil, &out, io.Discard, func(k string) string { return envValue(spec.ExtraEnv, k) }) != 0 {
						t.Fatal(out.String())
					}
				} else if mode == "completed" || attempt > 1 {
					submitConsolidationFixture(t, spec, validSelection)
				}
				// Structurally plausible final JSON must not overwrite the tool-owned selection.
				return `{"groups":[],"warnings":[]}`, handle
			}}
			cfg, req := correctionFixture(t, r)
			if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(req.OutputPath)
			var consolidation Consolidation
			if decodeErr := json.Unmarshal(raw, &consolidation); decodeErr != nil || len(consolidation.Groups) != 1 {
				t.Fatalf("final chat replaced state: %s", raw)
			}
			turns := readTurns(t, req.OutputPath)
			want := 1
			if mode != "completed" {
				want = 2
			}
			if len(turns) != want || turns[len(turns)-1].Artifact == "" || turns[0].Output != invalidSelection {
				t.Fatalf("completion/evidence: %+v", turns)
			}
			if mode == "unfinished" && turns[0].Classification != "invalid_output" {
				t.Fatal("unfinished state accepted")
			}
		})
	}
}

func TestConsolidationDiscardsCredentialBearingArtifact(t *testing.T) {
	var state string
	r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		submitConsolidationFixture(t, spec, validSelection)
		state = envValue(spec.ExtraEnv, "MAR_GROUPS_STATE")
		raw, _ := os.ReadFile(state)
		raw = bytes.ReplaceAll(raw, []byte("Only finding."), []byte("synthetic-private-token"))
		if err := os.WriteFile(state, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return "Finished.", handle
	}}
	cfg, req := correctionFixture(t, r)
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(req.OutputPath), "evidence"), Secrets: []string{"synthetic-private-token"}}
	if err := NewDispatch(cfg).Run(context.Background(), req); reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("unsafe artifact accepted: %v", err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("unsafe state retained")
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("unsafe result published")
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 1 || turns[0].Artifact != "" || turns[0].ArtifactSHA256 == "" {
		t.Fatal("unsafe artifact evidence not withheld")
	}
}
