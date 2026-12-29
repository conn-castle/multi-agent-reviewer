package reviewer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

const museUsageSession = "12345678-1234-1234-1234-123456789abc"
const museUsageRunID = "32345678-1234-1234-1234-123456789abc"
const museUsageChild = "22345678-1234-1234-1234-123456789abc"

// Exercise accounting through the native process/evidence boundary, including
// session discovery, record screening, final drain and persisted index totals.
func TestMuseUsageEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "missing child", "missing usage", "missing counter", "unfinished call", "duplicate", "conflict", "overflow", "redacted", "capture gap", "gap before session", "workflow child", "missing workflow child", "missing lifecycle child", "redacted child link", "invalid child link", "unreconciled", "child summary", "child summary before completion", "unfinished parent with child summary", "child summary with child records", "invalid summary owner", "same-session owner", "child owner parent session", "unknown per-call owner", "malformed main owner", "workflow child registration before", "workflow child registration after", "workflow child registration missing", "workflow child registration unrelated", "workflow owner parent stream"} {
		t.Run(mode, func(t *testing.T) {
			home, output := t.TempDir(), t.TempDir()
			childSession := museUsageChild
			if mode == "workflow child registration after" {
				// This sibling session sorts before the parent, so usage is
				// captured before registration even though both files exist.
				childSession = "02345678-1234-1234-1234-123456789abc"
			}
			sequence := 0
			record := func(session, run string, event map[string]any) string {
				sequence++
				body, _ := json.Marshal(map[string]any{"schema_version": 1, "id": fmt.Sprintf("32345678-1234-1234-1234-%012d", sequence), "stream": map[string]string{"kind": "session", "id": session}, "payload_type": "runtime.session", "payload": map[string]any{"kind": "run", "run_id": run, "source_run_record_id": fmt.Sprintf("42345678-1234-1234-1234-%012d", sequence), "event": event}})
				return string(body) + "\n"
			}
			started := record(museUsageSession, museUsageRunID, map[string]any{"kind": "started"})
			created := record(museUsageSession, museUsageRunID, map[string]any{"kind": "model_response_created"})
			reported := mode != "missing usage"
			attributed := 13
			if mode == "unreconciled" {
				attributed = 14 // Provider attribution disagrees with the call's native usage.
			}
			attribution := record(museUsageSession, museUsageRunID, map[string]any{"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "quantity": map[string]any{"reported": reported, "unit": "tokens", "input_tokens": attributed, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}})
			if mode == "same-session owner" || mode == "unknown per-call owner" || mode == "malformed main owner" {
				ownerType, ownerID := "main_root", "main-root"
				if mode == "unknown per-call owner" {
					ownerType = "future_owner"
				}
				if mode == "malformed main owner" {
					ownerID = ""
				}
				attribution = record(museUsageSession, museUsageRunID, map[string]any{"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "owner": map[string]string{"owner_type": ownerType, "owner_id": ownerID, "requester_kind": "main", "run_id": museUsageRunID, "session_id": museUsageSession}, "quantity": map[string]any{"reported": true, "unit": "tokens", "input_tokens": 13, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}})
			}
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
			completed := record(museUsageSession, museUsageRunID, map[string]any{"kind": "model_completed", "model": model, "usage": usage})
			terminal := record(museUsageSession, museUsageRunID, map[string]any{"kind": "terminal", "terminal": "completed"})
			if mode == "unfinished call" || mode == "unfinished parent with child summary" {
				completed = ""
			}
			if mode == "workflow owner parent stream" {
				attribution = record(museUsageSession, museUsageRunID, map[string]any{"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "owner": map[string]string{"owner_type": "workflow_child", "owner_id": childSession, "requester_kind": "workflow", "run_id": museUsageRunID, "session_id": museUsageSession}, "quantity": map[string]any{"reported": true, "unit": "tokens", "input_tokens": 13, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}})
			}
			parent := started + created + attribution + completed + terminal
			if mode == "workflow owner parent stream" {
				parent += record(museUsageSession, museUsageRunID, map[string]any{"kind": "workflow_child_lifecycle", "session_stream": map[string]string{"kind": "session", "id": museUsageSession}})
			}
			// Sanitized 1.4.18 native shape: the summary names a reminder
			// child as owner, while session_id/run_id name the enclosing run.
			summary := ""
			if strings.Contains(mode, "child summary") || mode == "invalid summary owner" || mode == "child owner parent session" {
				ownerRun, ownerSession := museUsageRunID, museUsageRunID
				if mode == "child owner parent session" {
					ownerSession = museUsageSession
				}
				if mode == "invalid summary owner" {
					ownerRun = childSession
				}
				summary = record(museUsageSession, museUsageRunID, map[string]any{"kind": "goal_usage_attribution", "record": map[string]any{
					"schema_version": 1, "usage_id": "usage-synthetic-child", "usage_family": "provider",
					"goal_attribution": map[string]string{"mode": "none"},
					"owner":            map[string]string{"owner_type": "reminder_child", "owner_id": childSession, "requester_kind": "reminder", "run_id": ownerRun, "session_id": ownerSession},
					"quantity":         map[string]any{"reported": true, "unit": "tokens", "input_tokens": 52, "cached_tokens": 12, "output_tokens": 28, "reasoning_tokens": 8, "main_llm_steps": 0},
				}})
				if mode == "child summary before completion" || mode == "child owner parent session" {
					parent = started + created + attribution + summary + completed + terminal
				} else {
					parent += summary + summary // A replayed summary is not another call.
				}
			}
			if mode == "missing child" {
				parent += record(museUsageSession, museUsageRunID, map[string]any{"kind": "memory_reminder_child_session_linked", "child_session_id": childSession})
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
			case "workflow child registration before", "workflow child registration after", "workflow child registration missing", "workflow child registration unrelated", "workflow child", "missing workflow child", "missing lifecycle child", "redacted child link", "invalid child link", "child summary with child records":
				if mode != "missing lifecycle child" && mode != "workflow child registration missing" {
					id, subagent := childSession, "62345678-1234-1234-1234-123456789abc"
					if mode == "workflow child registration unrelated" {
						id = "82345678-1234-1234-1234-123456789abc"
					}
					if mode == "invalid child link" {
						id = "../" + childSession
					}
					if mode == "redacted child link" {
						subagent = "private-model-secret"
					}
					bound, _ := json.Marshal(map[string]any{"schema_version": 1, "id": "72345678-1234-1234-1234-123456789abc", "stream": map[string]string{"kind": "session", "id": museUsageSession}, "payload_type": "subagent.control.child_session_bound", "payload": map[string]any{"kind": "subagent_control", "record": map[string]any{"kind": "child_session_bound", "child_session_id": id, "storage_layout": "nested_session_v1", "subagent_id": subagent}}})
					parent += string(bound) + "\n"
				}
				// The parent's lifecycle usage summary repeats the child's call.
				if mode != "workflow child registration missing" {
					registered := childSession
					if mode == "workflow child registration unrelated" {
						registered = "82345678-1234-1234-1234-123456789abc"
					}
					parent += record(museUsageSession, museUsageRunID, map[string]any{"kind": "workflow_child_lifecycle", "status": "usage", "session_stream": map[string]string{"kind": "session", "id": registered}, "usage": usage})
				}
				if mode != "missing workflow child" && mode != "missing lifecycle child" {
					run := "52345678-1234-1234-1234-123456789abc"
					for _, event := range []map[string]any{{"kind": "started"}, {"kind": "model_response_created"}, {"kind": "goal_usage_attribution", "record": map[string]any{"usage_family": "provider", "quantity": map[string]any{"reported": true, "unit": "tokens", "input_tokens": 13, "cached_tokens": 3, "output_tokens": 7, "reasoning_tokens": 2}}}, {"kind": "model_completed", "model": model, "usage": usage}, {"kind": "terminal", "terminal": "completed"}} {
						if (mode == "workflow child" || strings.HasPrefix(mode, "workflow child registration")) && event["kind"] == "goal_usage_attribution" {
							event["record"].(map[string]any)["owner"] = map[string]string{"owner_type": "workflow_child", "owner_id": "62345678-1234-1234-1234-123456789abc", "requester_kind": "workflow", "run_id": run, "session_id": childSession}
						}
						child += record(childSession, run, event)
					}
				}
			}
			parent += `{"schema_version":1,"stream":{"kind":"session","id":"` + museUsageSession + `"},"payload_type":"session.end","payload":{"record":{"exit_reason":"clean"}}}` + "\n"
			path := filepath.Join(home, ".local/share/muse/sessions/2026/10/17", museUsageSession, "session.jsonl")
			files := map[string]string{path: parent}
			if child != "" {
				childPath := filepath.Join(filepath.Dir(path), "subagent", childSession, "session.jsonl")
				if strings.HasPrefix(mode, "workflow child registration") {
					childPath = filepath.Join(filepath.Dir(filepath.Dir(path)), childSession, "session.jsonl")
				}
				files[childPath] = child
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
			spec := ProcessSpec{Path: "/bin/cat", Args: []string{stdout}, museSessions: home, Evidence: &EvidenceConfig{Directory: output, Prefix: "output", Provider: Muse, Operation: "review", Secrets: []string{"private-model-secret"}}}
			checkOffline := mode == "complete" || mode == "missing child" || mode == "workflow child"
			var sealed SealedEvidence
			if checkOffline {
				spec.Evidence.Model, spec.Evidence.Reasoning = "fixture-model", "high"
				spec.Evidence.Sealed = &SealedCaptureConfig{Identity: testCaptureIdentity(), Result: &sealed}
			}
			if mode == "gap before session" {
				// A UUID directory sorts before session.jsonl in the same thread.
				if err := os.Symlink(home, filepath.Join(filepath.Dir(path), childSession)); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "capture gap" {
				// The unsafe sibling sorts after the real session, so discovery
				// admits that session before the gap disables further discovery.
				if err := os.Symlink(filepath.Dir(path), filepath.Join(filepath.Dir(filepath.Dir(path)), childSession)); err != nil {
					t.Fatal(err)
				}
			}
			result, err := (NativeRunner{}).Run(context.Background(), spec)
			result.Zero()
			if err != nil {
				t.Fatal(err)
			}
			var index EvidenceIndex
			if checkOffline {
				index = sealed.Metadata
			} else {
				index = readEvidenceIndex(t, output)
			}
			u := index.MuseReviewUsage
			if u == nil {
				t.Fatal("usage unavailable in persisted evidence")
			}
			want := "complete"
			switch mode {
			case "missing child", "capture gap", "missing workflow child", "missing lifecycle child", "redacted child link", "child summary", "child summary before completion":
				want = "partial"
			case "gap before session", "missing usage", "redacted", "unfinished call", "unreconciled", "unfinished parent with child summary":
				want = "unavailable"
			case "workflow child registration missing", "workflow child registration unrelated", "workflow owner parent stream", "conflict", "overflow", "missing counter", "invalid child link", "invalid summary owner", "child owner parent session", "unknown per-call owner", "malformed main owner":
				want = "invalid"
			}
			if (mode == "workflow child registration missing" || mode == "workflow child registration unrelated" || mode == "workflow owner parent stream") && !containsArg(u.Reasons, "invalid_usage_owner") {
				t.Fatalf("unregistered or parent owner certified: %+v", u)
			}
			if u.Status != want || (u.Total != nil) != (want == "complete") {
				t.Fatalf("usage=%+v; want %s", u, want)
			}
			if summary != "" && strings.Contains(mode, "child summary") {
				unfinished := mode == "unfinished parent with child summary"
				if containsArg(u.Reasons, "session_incomplete") != unfinished {
					t.Fatalf("child summary corrupted parent completion: %+v", u)
				}
				count := 1
				if unfinished {
					count = 0
				}
				if child != "" {
					count++
				}
				if u.RequestCount != count || (count > 0 && (u.Observed == nil || *u.Observed != (CodexTokenUsage{InputTokens: 13 * int64(count), CachedInputTokens: 3 * int64(count), OutputTokens: 7 * int64(count), ReasoningOutputTokens: 2 * int64(count), TotalTokens: 20 * int64(count)}))) {
					t.Fatalf("child aggregate was counted or replaced parent usage: %+v", u)
				}
				if child == "" && (u.Total != nil || !containsArg(u.Reasons, "child_session_usage_missing")) {
					t.Fatalf("missing child per-call records certified totals: %+v", u)
				}
			}
			if (mode == "invalid summary owner" || mode == "child owner parent session" || mode == "unknown per-call owner" || mode == "malformed main owner") && !containsArg(u.Reasons, "invalid_usage_owner") {
				t.Fatalf("invalid summary owner accepted: %+v", u)
			}
			if mode == "child owner parent session" && (u.RequestCount != 1 || u.Observed == nil || u.Observed.InputTokens != 13 || containsArg(u.Reasons, "provider_usage_unreconciled") || containsArg(u.Reasons, "session_incomplete")) {
				t.Fatalf("malformed child owner corrupted valid parent attribution: %+v", u)
			}
			if (mode == "unknown per-call owner" || mode == "malformed main owner") && (u.RequestCount != 0 || u.Observed != nil || u.Total != nil) {
				t.Fatalf("unsupported owned attribution certified a parent call: %+v", u)
			}
			// Each degraded mode must withhold the total for its own documented
			// reason, not merely because some other check also failed.
			reason := map[string]string{"missing child": "child_session_usage_missing", "missing workflow child": "child_session_usage_missing", "missing lifecycle child": "child_session_usage_missing", "redacted child link": "accounting_redacted", "redacted": "accounting_redacted", "missing usage": "provider_usage_missing", "unfinished call": "session_incomplete", "conflict": "conflicting_record_id", "overflow": "invalid_usage", "missing counter": "invalid_usage", "invalid child link": "invalid_child_identity", "unreconciled": "provider_usage_unreconciled"}[mode]
			if reason != "" && !containsArg(u.Reasons, reason) || mode == "unreconciled" && (u.Observed != nil || u.RequestCount != 0) {
				t.Fatalf("usage=%+v; want reason %s", u, reason)
			}
			if (mode == "capture gap" || mode == "gap before session") && (index.Complete || len(index.Gaps) == 0 || !containsArg(u.Reasons, "capture_incomplete")) {
				t.Fatalf("unsafe discovery did not preserve an explicit capture gap: complete=%v gaps=%v usage=%+v", index.Complete, index.Gaps, u)
			}
			n := int64(1)
			if child != "" {
				n = 2
			}
			if want == "complete" && (u.RequestCount != int(n) || *u.Total != (CodexTokenUsage{InputTokens: 13 * n, CachedInputTokens: 3 * n, OutputTokens: 7 * n, ReasoningOutputTokens: 2 * n, TotalTokens: 20 * n})) {
				t.Fatalf("wrong per-call totals: %+v", u)
			}
			if checkOffline {
				checkOfflineMuseUsage(t, sealed, want)
			}
		})
	}
}

// Encode the produced capture in the current Review envelope. The manifests
// package depends on reviewer, so this package test builds the outer envelope.
func checkOfflineMuseUsage(t *testing.T, capture SealedEvidence, status string) {
	t.Helper()
	const run = "abcdefghijklmnop"
	const path = "review/muse/muse/attempt000000001/result.json.gz"
	root := filepath.Join(t.TempDir(), "runs", run)
	write := func(name string, body []byte) {
		t.Helper()
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := []byte(fmt.Sprintf(`{"schema_version":"run-manifest.v2","run_id":%q,"head_commit":%q,"artifacts":[{"path":"checkout.tar.gz","size_bytes":0,"sha256":"%x"},{"path":"diff.patch","size_bytes":0,"sha256":"%x"}]}`, run, strings.Repeat("a", 40), sha256.Sum256(nil), sha256.Sum256(nil)))
	write("prepare/result.json.gz", testevidence.Preparation(t, manifest, []byte{}))
	write(path, testevidence.Gzip(t, map[string]any{
		"schema_version": "review-result.v1",
		"manifest": map[string]any{"schema_version": "provider-attempt-manifest.v3", "run_id": run, "provider": "muse",
			"provider_attempt_id": "attempt000000001", "model": "fixture-model", "reasoning": "high",
			"outcome": "failed", "classification": "invalid_output",
			"execution_evidence": map[string]any{"path": path, "complete": capture.Metadata.Complete}},
		"measurements": map[string]any{"events": []any{}}, "native_output": nil, "capture": capture,
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "node", filepath.Join("..", "..", "scripts", "review-diagnostics.mjs"), root).CombinedOutput()
	if err != nil {
		t.Fatalf("diagnostics refused the Muse capture: %v\n%s", err, output)
	}
	var report struct {
		Captures []struct {
			Path, Integrity string
			Usage           struct {
				Status          string
				Requests        int
				Observed, Total *CodexTokenUsage
				Models          []struct {
					Model    string
					Requests int
					Observed CodexTokenUsage
				}
			} `json:"muse_review_usage"`
		}
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Captures) != 1 || report.Captures[0].Path != path || report.Captures[0].Integrity != "verified" {
		t.Fatalf("wrong Muse capture: %s", output)
	}
	got, want := report.Captures[0].Usage, capture.Metadata.MuseReviewUsage
	if got.Status != status || got.Requests != want.RequestCount || got.Observed == nil || *got.Observed != *want.Observed ||
		(got.Total != nil) != (status == "complete") || got.Total != nil && *got.Total != *want.Total || len(got.Models) != len(want.Models) {
		t.Fatalf("wrong Muse usage projection: %s", output)
	}
	for i, model := range got.Models {
		w := want.Models[i]
		if model.Model != w.Model || model.Requests != w.RequestCount || model.Observed != w.Observed {
			t.Fatalf("wrong Muse model usage: %+v", model)
		}
	}
}
