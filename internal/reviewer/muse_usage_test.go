package reviewer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const museUsageSession = "12345678-1234-1234-1234-123456789abc"
const museUsageChild = "22345678-1234-1234-1234-123456789abc"

// Exercise accounting through the native process/evidence boundary, including
// session discovery, record screening, final drain and persisted index totals.
func TestMuseUsageEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "missing child", "missing usage", "missing counter", "unfinished call", "duplicate", "conflict", "overflow", "redacted", "capture gap", "workflow child", "missing workflow child", "missing lifecycle child", "redacted child link", "invalid child link", "unreconciled"} {
		t.Run(mode, func(t *testing.T) {
			home, output := t.TempDir(), t.TempDir()
			sequence := 0
			record := func(session, run string, event map[string]any) string {
				sequence++
				body, _ := json.Marshal(map[string]any{"schema_version": 1, "id": fmt.Sprintf("32345678-1234-1234-1234-%012d", sequence), "stream": map[string]string{"kind": "session", "id": session}, "payload_type": "runtime.session", "payload": map[string]any{"kind": "run", "run_id": run, "source_run_record_id": fmt.Sprintf("42345678-1234-1234-1234-%012d", sequence), "event": event}})
				return string(body) + "\n"
			}
			started := record(museUsageSession, museUsageSession, map[string]any{"kind": "started"})
			created := record(museUsageSession, museUsageSession, map[string]any{"kind": "model_response_created"})
			reported := mode != "missing usage"
			attributed := 13
			if mode == "unreconciled" {
				attributed = 14 // Provider attribution disagrees with the call's native usage.
			}
			attribution := record(museUsageSession, museUsageSession, map[string]any{"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "quantity": map[string]any{"reported": reported, "unit": "tokens", "input_tokens": attributed, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}})
			usage := map[string]any{"input_tokens": int64(13), "cached_tokens": 3, "cache_read_tokens": 3, "cache_write_tokens": 0, "output_tokens": 7, "reasoning_tokens": 2}
			if mode == "missing counter" {
				delete(usage, "output_tokens")
			}
			if mode == "overflow" {
				usage["input_tokens"] = int64(9223372036854775807)
			}
			model := "muse-fixture"
			if mode == "redacted" {
				model = "private-model-secret"
			}
			completed := record(museUsageSession, museUsageSession, map[string]any{"kind": "model_completed", "model": model, "usage": usage})
			terminal := record(museUsageSession, museUsageSession, map[string]any{"kind": "terminal", "terminal": "completed"})
			if mode == "unfinished call" {
				completed = ""
			}
			parent := started + created + attribution + completed + terminal
			if mode == "missing child" {
				parent += record(museUsageSession, museUsageSession, map[string]any{"kind": "memory_reminder_child_session_linked", "child_session_id": museUsageChild})
			}
			if mode == "duplicate" || mode == "conflict" {
				copy := created + attribution + completed
				if mode == "conflict" {
					copy = strings.Replace(copy, `"input_tokens":13`, `"input_tokens":14`, 1)
				}
				parent += copy
			}
			// Native workflow children are bound by a subagent-control envelope
			// and parent lifecycle records; their usage lives in their own logs.
			child := ""
			switch mode {
			case "workflow child", "missing workflow child", "missing lifecycle child", "redacted child link", "invalid child link":
				if mode != "missing lifecycle child" {
					id, subagent := museUsageChild, "62345678-1234-1234-1234-123456789abc"
					if mode == "invalid child link" {
						id = "../" + museUsageChild
					}
					if mode == "redacted child link" {
						subagent = "private-model-secret"
					}
					bound, _ := json.Marshal(map[string]any{"schema_version": 1, "id": "72345678-1234-1234-1234-123456789abc", "stream": map[string]string{"kind": "session", "id": museUsageSession}, "payload_type": "subagent.control.child_session_bound", "payload": map[string]any{"kind": "subagent_control", "record": map[string]any{"kind": "child_session_bound", "child_session_id": id, "storage_layout": "nested_session_v1", "subagent_id": subagent}}})
					parent += string(bound) + "\n"
				}
				// The parent's lifecycle usage summary repeats the child's call.
				parent += record(museUsageSession, museUsageSession, map[string]any{"kind": "workflow_child_lifecycle", "status": "usage", "session_stream": map[string]string{"kind": "session", "id": museUsageChild}, "usage": usage})
				if mode != "missing workflow child" && mode != "missing lifecycle child" {
					run := "52345678-1234-1234-1234-123456789abc"
					for _, event := range []map[string]any{{"kind": "started"}, {"kind": "model_response_created"}, {"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "quantity": map[string]any{"reported": true, "unit": "tokens", "input_tokens": 13, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}}, {"kind": "model_completed", "model": model, "usage": usage}, {"kind": "terminal", "terminal": "completed"}} {
						child += record(museUsageChild, run, event)
					}
				}
			}
			parent += `{"schema_version":1,"stream":{"kind":"session","id":"` + museUsageSession + `"},"payload_type":"session.end","payload":{"record":{"exit_reason":"clean"}}}` + "\n"
			path := filepath.Join(home, ".local/share/muse/sessions/2026/10/17", museUsageSession, "session.jsonl")
			files := map[string]string{path: parent}
			if child != "" {
				files[filepath.Join(filepath.Dir(path), "subagent", museUsageChild, "session.jsonl")] = child
			}
			for name, body := range files {
				if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stdout := filepath.Join(home, "stdout")
			if err := os.WriteFile(stdout, []byte(`{"schema_version":1,"stream":{"kind":"session","id":"`+museUsageSession+`"},"payload_type":"run.lifecycle.started"}`+"\n"+`{"schema_version":1,"stream":{"kind":"session","id":"`+museUsageSession+`"},"payload_type":"run.terminal.completed"}`+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			spec := ProcessSpec{Path: "/bin/cat", Args: []string{stdout}, museSessions: home, Evidence: &EvidenceConfig{Directory: output, Prefix: "native", Provider: Muse, Operation: "review", Secrets: []string{"private-model-secret"}}}
			if mode == "capture gap" {
				// The unsafe sibling sorts after the real session, so discovery
				// admits that session before the gap disables further discovery.
				if err := os.Symlink(filepath.Dir(path), filepath.Join(filepath.Dir(filepath.Dir(path)), museUsageChild)); err != nil {
					t.Fatal(err)
				}
			}
			result, err := (NativeRunner{}).Run(context.Background(), spec)
			result.Zero()
			if err != nil {
				t.Fatal(err)
			}
			index := readEvidenceIndex(t, output)
			u := index.MuseReviewUsage
			if u == nil {
				t.Fatal("usage unavailable in persisted evidence")
			}
			want := "complete"
			switch mode {
			case "missing child", "capture gap", "missing workflow child", "missing lifecycle child", "redacted child link":
				want = "partial"
			case "missing usage", "redacted", "unfinished call", "unreconciled":
				want = "unavailable"
			case "conflict", "overflow", "missing counter", "invalid child link":
				want = "invalid"
			}
			if u.Status != want || (u.Total != nil) != (want == "complete") {
				t.Fatalf("usage=%+v; want %s", u, want)
			}
			// Each degraded mode must withhold the total for its own documented
			// reason, not merely because some other check also failed.
			reason := map[string]string{"missing child": "child_session_usage_missing", "missing workflow child": "child_session_usage_missing", "missing lifecycle child": "child_session_usage_missing", "redacted child link": "accounting_redacted", "redacted": "accounting_redacted", "missing usage": "provider_usage_missing", "unfinished call": "session_incomplete", "conflict": "conflicting_record_id", "overflow": "invalid_usage", "missing counter": "invalid_usage", "invalid child link": "invalid_child_identity", "unreconciled": "provider_usage_unreconciled"}[mode]
			if reason != "" && !containsArg(u.Reasons, reason) || mode == "unreconciled" && (u.Observed != nil || u.RequestCount != 0) {
				t.Fatalf("usage=%+v; want reason %s", u, reason)
			}
			if mode == "capture gap" && (index.Complete || len(index.Gaps) == 0 || !containsArg(u.Reasons, "capture_incomplete")) {
				t.Fatalf("unsafe discovery did not preserve an explicit capture gap: complete=%v gaps=%v usage=%+v", index.Complete, index.Gaps, u)
			}
			n := int64(1)
			if child != "" {
				n = 2
			}
			if want == "complete" && (u.RequestCount != int(n) || *u.Total != (CodexTokenUsage{InputTokens: 13 * n, CachedInputTokens: 3 * n, OutputTokens: 7 * n, ReasoningOutputTokens: 2 * n, TotalTokens: 20 * n})) {
				t.Fatalf("wrong per-call totals: %+v", u)
			}
			if mode == "complete" || mode == "missing child" || mode == "workflow child" {
				if err := os.WriteFile(filepath.Join(output, "run-manifest.json"), []byte(`{"run_id":"abcdefghijklmnop","head_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600); err != nil {
					t.Fatal(err)
				}
				body, err := exec.Command("node", filepath.Join("..", "..", "scripts", "review-diagnostics.mjs"), output).CombinedOutput()
				if err != nil {
					t.Fatalf("offline reader rejected native accounting: %v %s", err, body)
				}
				var report struct {
					Captures []struct {
						Usage *MuseReviewUsage `json:"muse_review_usage"`
					} `json:"captures"`
				}
				if json.Unmarshal(body, &report) != nil || len(report.Captures) != 1 || report.Captures[0].Usage == nil || report.Captures[0].Usage.Status != want {
					t.Fatalf("offline accounting differs: %s", body)
				}
			}
		})
	}
}
