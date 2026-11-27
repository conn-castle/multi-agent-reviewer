package reviewer

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const usageParent = "11111111-1111-1111-1111-111111111111"
const usageChild = "22222222-2222-2222-2222-222222222222"
const usageTurn = "33333333-3333-3333-3333-333333333333"
const usageRoot = "44444444-4444-4444-4444-444444444444"

func usageRecord(kind string, payload any) map[string]any {
	return map[string]any{"type": kind, "payload": payload}
}
func usageMeta(id, parent string) map[string]any {
	source := any("exec")
	if parent != "" {
		source = map[string]string{"subagent": "review"}
	}
	return usageRecord("session_meta", map[string]any{"id": id, "parent_thread_id": parent, "source": source})
}
func usageTokens(input, cached, output, reasoning int64) map[string]any {
	return map[string]any{"input_tokens": input, "cached_input_tokens": cached, "cache_write_input_tokens": int64(0), "output_tokens": output, "reasoning_output_tokens": reasoning, "total_tokens": input + output}
}
func usageRequest(id string, usage, total map[string]any) map[string]any {
	return usageRecord("token_usage_record", map[string]any{"response_id": id, "thread_id": usageChild, "turn_id": usageTurn, "root_turn_id": usageRoot, "session_id": usageParent, "usage": usage, "thread_token_usage": total})
}
func usageEvent(kind string) map[string]any {
	return usageRecord("event_msg", map[string]any{"type": kind, "turn_id": usageTurn, "root_turn_id": usageRoot})
}
func usageFixture() ([]map[string]any, []map[string]any) {
	parent := []map[string]any{usageMeta(usageParent, ""), usageEvent("task_started"), usageEvent("task_complete")}
	parent[2]["payload"].(map[string]any)["turn_id"] = usageRoot
	child := []map[string]any{usageMeta(usageChild, usageParent), usageEvent("task_started"), usageRecord("turn_context", map[string]any{"turn_id": usageTurn, "model": "gpt-6.1-sol", "effort": "medium"}), usageRequest("resp_first", usageTokens(100, 40, 20, 5), usageTokens(100, 40, 20, 5)), usageRequest("resp_second", usageTokens(50, 20, 10, 2), usageTokens(150, 60, 30, 7)), usageRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": usageTokens(150, 60, 30, 7)}}), usageEvent("task_complete")}
	return parent, child
}
func writeUsageRecords(t *testing.T, path string, records []map[string]any, tail string) {
	t.Helper()
	var body strings.Builder
	for _, r := range records {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		body.Write(b)
		body.WriteByte('\n')
	}
	body.WriteString(tail)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

type usageFixtureRunner struct {
	t             *testing.T
	parent, child []map[string]any
	tail          string
	truncate      bool
	fail          bool
	retry         bool
	toolOutput    bool
	prepare       func(auth, child string)
}

func (r usageFixtureRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	r.t.Helper()
	auth := envValue(spec, "CODEX_HOME")
	date := filepath.Join(auth, "sessions", "2026", "10", "16")
	parent := filepath.Join(date, "rollout-2026-10-16T12-00-00-"+usageParent+".jsonl")
	child := filepath.Join(date, "rollout-2026-10-16T12-00-00-"+usageChild+".jsonl")
	if r.parent != nil {
		writeUsageRecords(r.t, parent, r.parent, "")
	}
	if r.child != nil {
		writeUsageRecords(r.t, child, r.child, r.tail)
	}
	if r.prepare != nil {
		r.prepare(auth, child)
	}
	last := spec.Args[argIndex(spec.Args, "--output-last-message")+1]
	spec.Path = "/bin/sh"
	script := `printf '%s\n' '{"type":"thread.started","thread_id":"` + usageParent + `"}'`
	if r.toolOutput {
		script += `; printf '%s\n' '{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"synthetic-private-credential"}}'`
	}
	if r.retry {
		script += `; printf '%s\n' '{"type":"error","message":"Reconnecting... 1/5"}'`
	}
	script += `; printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":0,"output_tokens":0}}'; printf 'native review unchanged' > "$1"`
	if r.truncate {
		script += `; sleep 2; : > "$2"; sleep 2`
	}
	if r.fail {
		script += `; exit 1`
	}
	spec.Args = []string{"-c", script, "sh", last, child}
	return (NativeRunner{}).Run(ctx, spec)
}

// Exercise the public native reviewer boundary and its persisted index/chunks.
// Expected usage comes from the two independent response fixtures, not outer zeros.
func TestCodexReviewUsageEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "unexpected sessions", "missing parent", "missing final counter", "stale counter interrupted", "stale counter completed", "stale zero counter", "duplicate", "genuine zero", "missing sessions", "missing counters", "conflicting response", "mismatched totals", "foreign request", "incomplete turn", "native error", "truncated record", "truncated file", "redaction", "multiple children", "file symlink", "oversize record", "pending later turn", "late zero response", "wrong task completion", "raw context", "cache writes", "negative cache writes", "cache writes exceed input", "overflow cache writes", "overflow accumulation", "stream retry", "stdout retry"} {
		t.Run(mode, func(t *testing.T) {
			parent, child := usageFixture()
			tail := ""
			want := "complete"
			observed := true
			switch mode {
			case "cache writes":
				child[3]["payload"].(map[string]any)["usage"].(map[string]any)["cache_write_input_tokens"] = int64(10)
				child[3]["payload"].(map[string]any)["thread_token_usage"].(map[string]any)["cache_write_input_tokens"] = int64(10)
				child[4]["payload"].(map[string]any)["usage"].(map[string]any)["cache_write_input_tokens"] = int64(5)
				child[4]["payload"].(map[string]any)["thread_token_usage"].(map[string]any)["cache_write_input_tokens"] = int64(15)
				child[5]["payload"].(map[string]any)["info"].(map[string]any)["total_token_usage"].(map[string]any)["cache_write_input_tokens"] = int64(15)
			case "negative cache writes", "cache writes exceed input", "overflow cache writes":
				value := any(int64(-1))
				if mode == "cache writes exceed input" {
					value = int64(61) // 100 input minus 40 cached leaves at most 60.
				}
				if mode == "overflow cache writes" {
					value = json.Number("9223372036854775808")
				}
				child[3]["payload"].(map[string]any)["usage"].(map[string]any)["cache_write_input_tokens"] = value
				want = "invalid"
			case "overflow accumulation":
				// Each response fits int64 and has internally valid counters;
				// their aggregate cannot be represented and must never wrap.
				large := usageTokens(math.MaxInt64, 0, 0, 0)
				large["cache_write_input_tokens"] = int64(math.MaxInt64)
				child[3] = usageRequest("resp_first", large, large)
				child[4] = usageRequest("resp_second", large, large)
				child[5]["payload"].(map[string]any)["info"].(map[string]any)["total_token_usage"] = large
				want, observed = "invalid", false
			case "stream retry":
				child = slices.Insert(child, 6, usageEvent("stream_error"))
				want = "partial"
			case "stdout retry":
				want = "partial"
			case "unexpected sessions":
				want = "partial"
			case "missing parent":
				parent = nil
				want = "partial"
			case "missing final counter":
				child = append(child[:5], child[6:]...)
				want = "partial"
			case "stale counter interrupted", "stale counter completed", "stale zero counter":
				counter := usageRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": usageTokens(100, 40, 20, 5)}})
				child = append(child[:4], counter, child[4])
				want = "partial"
				if mode == "stale counter completed" || mode == "stale zero counter" {
					if mode == "stale zero counter" {
						child[5] = usageRequest("resp_second", usageTokens(0, 0, 0, 0), usageTokens(100, 40, 20, 5))
					}
					child = append(child, usageEvent("task_complete"))
				}
			case "duplicate":
				child = append(child[:5], append([]map[string]any{child[4]}, child[5:]...)...)
			case "genuine zero":
				child = append(child[:3], usageRequest("resp_zero", usageTokens(0, 0, 0, 0), usageTokens(0, 0, 0, 0)), usageRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": usageTokens(0, 0, 0, 0)}}), usageEvent("task_complete"))
			case "missing sessions":
				parent = nil
				child = nil
				want = "unavailable"
				observed = false
			case "missing counters":
				delete(child[3]["payload"].(map[string]any)["usage"].(map[string]any), "cached_input_tokens")
				want = "invalid"
			case "conflicting response":
				child[4]["payload"].(map[string]any)["response_id"] = "resp_first"
				want = "invalid"
			case "mismatched totals":
				child[5]["payload"].(map[string]any)["info"].(map[string]any)["total_token_usage"] = usageTokens(151, 60, 30, 7)
				want = "invalid"
			case "foreign request":
				child[3]["payload"].(map[string]any)["session_id"] = "55555555-5555-5555-5555-555555555555"
				want = "invalid"
			case "incomplete turn":
				child = child[:6]
				want = "partial"
			case "native error":
				want = "partial"
			case "truncated record":
				tail = `{"type":"token_usage_record"`
				want = "invalid"
			case "truncated file":
				want = "partial"
			case "file symlink":
				want = "unavailable"
				observed = false
			case "oversize record":
				want = "partial"
				tail = `{"type":"response_item","payload":{"text":"` + strings.Repeat("x", diagnosticRecordScan+1) + `"}}` + "\n"
			case "late zero response":
				child = append(child, usageRequest("resp_late", usageTokens(0, 0, 0, 0), usageTokens(150, 60, 30, 7)))
				want = "partial"
			case "wrong task completion":
				child[6]["payload"].(map[string]any)["turn_id"] = usageRoot
				want = "partial"
			case "raw context":
				child[2]["payload"].(map[string]any)["effort"] = "unindexed-effort-fixture"
				delete(child[3]["payload"].(map[string]any), "thread_token_usage")
			case "pending later turn":
				child = append(child, usageRecord("event_msg", map[string]any{"type": "task_started", "turn_id": "88888888-8888-8888-8888-888888888888", "root_turn_id": usageRoot}))
				want = "partial"
			case "redaction":
				child = append(child, usageRecord("event_msg", map[string]any{"type": "item_completed", "item": map[string]any{"text": "synthetic-private-credential"}}))
				child = append(child, usageRecord("response_item", map[string]any{"type": "message", "text": "synthetic-private-credential", "access_token": "not-for-evidence"}))
				child = append(child, usageRecord("response_item", map[string]any{"type": "reasoning", "encrypted_content": "OPAQUE-REASONING-FIXTURE"}))
			}
			req, root := testRequest(t)
			req.Model = "gpt-6.1-sol"
			req.Reasoning = "medium"
			dir := filepath.Join(root, "evidence")
			runner := usageFixtureRunner{t: t, parent: parent, child: child, tail: tail, truncate: mode == "truncated file", fail: mode == "native error", retry: mode == "stdout retry", toolOutput: mode == "redaction"}
			if mode == "unexpected sessions" || mode == "multiple children" || mode == "file symlink" {
				runner.prepare = func(auth, path string) {
					switch mode {
					case "unexpected sessions":
						other := "55555555-5555-5555-5555-555555555555"
						foreign := "66666666-6666-6666-6666-666666666666"
						writeUsageRecords(t, strings.ReplaceAll(path, usageChild, other), []map[string]any{usageMeta(other, ""), usageRecord("unrelated", map[string]any{"text": "UNRELATED_SESSION"})}, "")
						writeUsageRecords(t, strings.ReplaceAll(path, usageChild, foreign), []map[string]any{usageMeta(foreign, other), usageRecord("unrelated", map[string]any{"text": "FOREIGN_CHILD"})}, "")
					case "multiple children":
						b, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						id := "77777777-7777-7777-7777-777777777777"
						b = []byte(strings.ReplaceAll(strings.ReplaceAll(string(b), usageChild, id), "resp_", "resp_other_"))
						if err := os.WriteFile(strings.ReplaceAll(path, usageChild, id), b, 0600); err != nil {
							t.Fatal(err)
						}
					case "file symlink":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(filepath.Join(auth, "auth.json"), path); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "credentials"), Runtime: filepath.Join(root, "runtime"), Runner: runner, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Operation: "review", Secrets: []string{"synthetic-private-credential"}}})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := adapter.Review(ctx, req)
			if (err != nil) != (mode == "native error") {
				t.Fatalf("native outcome changed: %v", err)
			}
			index := readEvidenceIndex(t, dir)
			u := index.CodexReviewUsage
			if u == nil || u.Status != want || (u.Observed != nil) != observed {
				t.Fatalf("accounting = %+v, want %s observed=%v", u, want, observed)
			}
			if mode == "stream retry" || mode == "stdout retry" {
				output, err := os.ReadFile(req.OutputPath)
				if err != nil || string(output) != "native review unchanged" || !index.Complete || u.Observed == nil || *u.Observed != (CodexTokenUsage{150, 60, 0, 30, 7, 180}) || !slices.Contains(u.Reasons, "native_review_incomplete") {
					t.Fatalf("retry changed review output/capture or hid unknown request usage: output=%q err=%v capture=%v usage=%+v", output, err, index.Complete, u)
				}
			}
			if mode == "negative cache writes" || mode == "cache writes exceed input" || mode == "overflow cache writes" {
				if !slices.Contains(u.Reasons, "invalid_usage") || u.Observed == nil || *u.Observed != (CodexTokenUsage{50, 20, 0, 10, 2, 60}) {
					t.Fatalf("bad cache-write counters accepted or independent response lost: %+v", u)
				}
			}
			if mode == "overflow accumulation" && !slices.Contains(u.Reasons, "usage_overflow") {
				t.Fatalf("aggregate overflow not diagnosed: %+v", u)
			}
			if mode == "stale zero counter" {
				if u.Observed == nil || *u.Observed != (CodexTokenUsage{100, 40, 0, 20, 5, 120}) || !slices.Contains(u.Reasons, "session_usage_incomplete") {
					t.Fatalf("stale counter accepted as final or observed usage lost: %+v", u)
				}
			}
			if want == "complete" {
				expected := CodexTokenUsage{150, 60, 0, 30, 7, 180}
				if mode == "multiple children" {
					expected = CodexTokenUsage{300, 120, 0, 60, 14, 360}
				}
				if mode == "genuine zero" {
					expected = CodexTokenUsage{}
				}
				if mode == "cache writes" {
					expected = CodexTokenUsage{150, 60, 15, 30, 7, 180}
				}
				if u.Total == nil || *u.Total != expected {
					t.Fatalf("total = %+v, want %+v", u.Total, expected)
				}
			} else if u.Total != nil || len(u.Reasons) == 0 {
				t.Fatalf("unknown accounting reported complete: %+v", u)
			}
			var native strings.Builder
			for _, chunk := range index.Chunks {
				if strings.HasPrefix(chunk.Stream, "diagnostic-") {
					b, e := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
					if e != nil {
						t.Fatal(e)
					}
					native.Write(b)
				}
			}
			for _, forbidden := range []string{"UNRELATED_SESSION", "FOREIGN_CHILD", "synthetic-private-credential", "not-for-evidence"} {
				if strings.Contains(native.String(), forbidden) {
					t.Fatalf("captured excluded content %s", forbidden)
				}
			}
			if mode == "raw context" && !strings.Contains(native.String(), "unindexed-effort-fixture") {
				t.Fatal("raw turn context lost")
			}
			if mode == "redaction" && !strings.Contains(native.String(), "OPAQUE-REASONING-FIXTURE") {
				t.Fatal("discarded protected raw session records")
			}
			if mode == "redaction" && !strings.Contains(native.String(), "[REDACTED]") {
				t.Fatal("did not preserve redacted raw session evidence")
			}
			if mode == "truncated file" && (index.Complete || index.Gap == "") {
				t.Fatalf("truncation hidden: %+v", index)
			}
		})
	}
}

// Admission is tested through persisted evidence: incomplete and foreign headers
// cannot copy bodies, and a fresh probe can admit a header completed later.
func TestCodexSessionAdmissionEvidence(t *testing.T) {
	for _, mode := range []string{"unfinished", "completed later", "rewritten foreign", "overlong", "budget"} {
		t.Run(mode, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			parent, child := usageFixture()
			day := filepath.Join(root, "sessions/1999/01/02")
			path := func(id string) string { return filepath.Join(day, "rollout-1999-01-02T12-00-00-"+id+".jsonl") }
			writeUsageRecords(t, path(usageParent), parent, "")
			writeUsageRecords(t, path(usageChild), child, "")
			original, err := os.ReadFile(path(usageChild))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path(usageChild), original[:40], 0600); err != nil {
				t.Fatal(err)
			}
			c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Operation: "review"})
			c.codex = newCodexReviewCapture()
			c.stream("stdout").Write([]byte(`{"type":"thread.started","thread_id":"` + usageParent + `"}` + "\n" + `{"type":"turn.completed"}` + "\n"))
			// Use the actual discovery lifecycle, including a non-current date directory.
			stop := c.followCodexSessions(root)
			switch mode {
			case "completed later", "budget":
				if err := os.WriteFile(path(usageChild), original, 0600); err != nil {
					t.Fatal(err)
				}
				if mode == "budget" {
					c.mu.Lock()
					c.diagnosticBytes = diagnosticByteLimit - 16
					c.mu.Unlock()
				}
			case "rewritten foreign":
				writeUsageRecords(t, path(usageChild), []map[string]any{usageMeta(usageChild, "55555555-5555-5555-5555-555555555555")}, "EXCLUDED_PRIVATE_BODY\n")
			case "overlong":
				if err := os.WriteFile(path(usageChild), []byte(strings.Repeat("x", 65537)+"\nEXCLUDED_PRIVATE_BODY\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stop()
			c.finish(ProcessResult{}, nil)
			index := readEvidenceIndex(t, dir)
			u := index.CodexReviewUsage
			if mode == "completed later" {
				if !index.Complete || u.Status != "complete" || u.Total == nil || u.Total.TotalTokens != 180 {
					t.Fatalf("completed header lost: %+v %+v", index, u)
				}
			} else if u.Total != nil || u.Status == "complete" {
				t.Fatalf("excluded or incomplete header certified: %+v", u)
			}
			if mode == "unfinished" || mode == "overlong" || mode == "budget" {
				if index.Complete || index.Gap == "" {
					t.Fatal("missing capture gap")
				}
			}
			for _, chunk := range index.Chunks {
				b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(b), "EXCLUDED_PRIVATE_BODY") {
					t.Fatal("excluded body retained")
				}
			}
		})
	}
}

func TestCodexReviewScreenedAccountingEvidence(t *testing.T) {
	for _, mode := range []string{"control", "PEM", "response", "record type", "counter", "parent", "error type", "stdout error type", "tool type", "unknown type", "unknown event type", "malformed accounting"} {
		t.Run(mode, func(t *testing.T) {
			parent, child := usageFixture()
			req, root := testRequest(t)
			dir := filepath.Join(root, "evidence")
			cfg := &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Operation: "review"}
			switch mode {
			case "PEM":
				child = slices.Insert(child, 2, usageRecord("response_item", map[string]any{"type": "function_call_output", "output": "testdata/key.pem:1:-----BEGIN PRIVATE KEY-----"}))
				child = append(child, usageRecord("response_item", map[string]any{"text": "QUJDREVGR0hJSktMTU5PUA=="}), usageRecord("response_item", map[string]any{"text": "CDEF"}), usageRecord("response_item", map[string]any{"text": "-----END PRIVATE KEY-----"}))
			case "response":
				cfg.Secrets = []string{"resp_first"}
			case "record type":
				cfg.Secrets = []string{"token_usage_record"}
			case "counter":
				cfg.Secrets = []string{"cached_input_tokens"}
			case "parent":
				cfg.Secrets = []string{usageParent}
			case "error type":
				cfg.Secrets = []string{"error"}
				child = append(child, usageEvent("error"))
			case "stdout error type":
				cfg.Secrets = []string{"error"}
			case "tool type":
				cfg.Secrets = []string{"response_item"}
				child = append(child, usageRecord("response_item", map[string]any{"text": "tool output"}))
			case "unknown type", "unknown event type":
				cfg.Secrets = []string{"synthetic-private-credential"}
				kind := "future_native_record"
				if mode == "unknown event type" {
					kind = "event_msg"
				}
				child = append(child, usageRecord(kind, map[string]any{"type": "future_event", "text": cfg.Secrets[0]}))
			case "malformed accounting":
				cfg.Secrets = []string{"synthetic-private-credential"}
				child[3]["payload"] = cfg.Secrets[0]
			}
			adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "credentials"), Runtime: filepath.Join(root, "runtime"), Runner: usageFixtureRunner{t: t, parent: parent, child: child, retry: mode == "stdout error type"}, Evidence: cfg})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			index := readEvidenceIndex(t, dir)
			u := index.CodexReviewUsage
			if mode == "control" {
				if u.Status != "complete" || u.Total == nil || u.Total.TotalTokens != 180 {
					t.Fatalf("clean accounting: %+v", u)
				}
			} else if u.Status == "complete" || u.Total != nil {
				t.Fatalf("screened accounting certified: %+v", u)
			}
			if mode == "response" && (u.Observed == nil || u.Observed.TotalTokens != 60) {
				t.Fatalf("independent usage lost: %+v", u)
			}
			summary, _ := json.Marshal(u)
			for _, chunk := range index.Chunks {
				b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range append(cfg.Secrets, "QUJDREVGR0hJSktMTU5PUA==", "CDEF") {
					if strings.Contains(string(b), secret) || strings.Contains(string(summary), secret) {
						t.Fatal("screened value retained")
					}
				}
				if !SafeDiagnostic(b) {
					t.Fatal("retained evidence failed host screening")
				}
			}
		})
	}
}
