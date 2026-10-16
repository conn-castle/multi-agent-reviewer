package reviewer

import (
	"context"
	"encoding/json"
	"fmt"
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
	for _, mode := range []string{"complete", "unexpected sessions", "missing parent", "missing parent roots", "contradictory root", "missing final counter", "stale counter interrupted", "stale counter completed", "stale zero counter", "duplicate", "genuine zero", "missing sessions", "missing counters", "missing context", "conflicting response", "mismatched totals", "foreign request", "incomplete turn", "native error", "truncated record", "truncated file", "redaction", "model changes", "multiple children", "file symlink", "directory symlink", "unreadable session", "oversize record", "contradictory duplicate", "pending later turn", "request limit", "cache writes", "negative cache writes", "cache writes exceed input", "overflow cache writes", "overflow accumulation", "stream retry", "stdout retry"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "unreadable session" && os.Geteuid() == 0 {
				t.Skip("root can read mode-000 files; UID handoff is covered by native container qualification")
			}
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
				child = append(child[:6], usageEvent("stream_error"), child[6])
				want = "partial"
			case "stdout retry":
				want = "partial"
			case "unexpected sessions":
				want = "partial"
			case "missing parent":
				parent = nil
				want = "partial"
			case "missing parent roots":
				parent = parent[:1]
				want = "partial"
			case "contradictory root":
				parent[1]["payload"].(map[string]any)["root_turn_id"] = usageTurn
				parent[2]["payload"].(map[string]any)["root_turn_id"] = usageTurn
				want = "invalid"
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
			case "missing context":
				child = append(child[:2], child[3:]...)
				want = "invalid"
				observed = false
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
			case "model changes":
				child = append(child[:4], append([]map[string]any{usageRecord("turn_context", map[string]any{"turn_id": usageTurn, "model": "gpt-6-luna", "effort": "low"})}, child[4:]...)...)
			case "file symlink", "directory symlink", "unreadable session":
				want = "unavailable"
				observed = false
			case "oversize record":
				want = "partial"
				tail = `{"type":"response_item","payload":{"text":"` + strings.Repeat("x", diagnosticRecordScan+1) + `"}}` + "\n"
			case "contradictory duplicate":
				bad := usageRequest("resp_first", usageTokens(100, 40, 20, 5), usageTokens(101, 40, 20, 5))
				child = append(child[:4], append([]map[string]any{bad}, child[4:]...)...)
				want = "invalid"
			case "pending later turn":
				child = append(child, usageRecord("event_msg", map[string]any{"type": "task_started", "turn_id": "88888888-8888-8888-8888-888888888888", "root_turn_id": usageRoot}))
				want = "partial"
			case "request limit":
				child = child[:3]
				for i := 0; i < 4097; i++ {
					child = append(child, usageRequest(fmt.Sprintf("resp_limit_%d", i), usageTokens(0, 0, 0, 0), usageTokens(0, 0, 0, 0)))
				}
				child = append(child, usageRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": usageTokens(0, 0, 0, 0)}}), usageEvent("task_complete"))
				want = "invalid"
			case "redaction":
				child = append(child, usageRecord("response_item", map[string]any{"type": "message", "text": "synthetic-private-credential", "access_token": "not-for-evidence"}))
				child = append(child, usageRecord("response_item", map[string]any{"type": "reasoning", "encrypted_content": "OPAQUE-REASONING-FIXTURE"}))
			}
			req, root := testRequest(t)
			req.Model = "gpt-6.1-sol"
			req.Reasoning = "medium"
			dir := filepath.Join(root, "evidence")
			runner := usageFixtureRunner{t: t, parent: parent, child: child, tail: tail, truncate: mode == "truncated file", fail: mode == "native error", retry: mode == "stdout retry"}
			if mode == "unexpected sessions" || mode == "multiple children" || mode == "file symlink" || mode == "directory symlink" || mode == "unreadable session" {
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
					case "directory symlink":
						day := filepath.Dir(path)
						if err := os.Rename(day, day+".original"); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(day+".original", day); err != nil {
							t.Fatal(err)
						}
					case "unreadable session":
						if err := os.Chmod(path, 0000); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "credentials"), Runtime: filepath.Join(root, "runtime"), Runner: runner, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Operation: "review", Secrets: []string{"synthetic-private-credential"}}})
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
				if err != nil || string(output) != "native review unchanged" || !index.Complete || u.Observed == nil || *u.Observed != (CodexTokenUsage{150, 60, 0, 30, 7, 180}) || !slices.Contains(u.Reasons, "native_request_failure") || !slices.Contains(u.Reasons, "native_review_incomplete") {
					t.Fatalf("retry changed review output/capture or hid unknown request usage: output=%q err=%v capture=%v usage=%+v", output, err, index.Complete, u)
				}
			}
			if mode == "negative cache writes" || mode == "cache writes exceed input" || mode == "overflow cache writes" {
				if !slices.Contains(u.Reasons, "invalid_request_usage") || u.Observed == nil || *u.Observed != (CodexTokenUsage{50, 20, 0, 10, 2, 60}) {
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
			if mode == "missing parent" || mode == "missing parent roots" || mode == "missing final counter" || mode == "stale counter interrupted" || mode == "stale counter completed" || mode == "contradictory root" || mode == "unexpected sessions" {
				if u.Observed == nil || *u.Observed != (CodexTokenUsage{150, 60, 0, 30, 7, 180}) {
					t.Fatalf("lost observed usage: %+v", u)
				}
				reason := map[string]string{"missing parent": "parent_session_missing", "missing parent roots": "request_root_missing", "missing final counter": "session_usage_missing", "stale counter interrupted": "session_usage_incomplete", "stale counter completed": "session_usage_incomplete", "contradictory root": "request_root_mismatch", "unexpected sessions": "unaccounted_session"}[mode]
				if !slices.Contains(u.Reasons, reason) {
					t.Fatalf("missing %s: %+v", reason, u)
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
			if mode == "model changes" {
				if u.Requests[0].Model != "gpt-6.1-sol" || u.Requests[1].Model != "gpt-6-luna" || u.Requests[1].Reasoning != "low" {
					t.Fatalf("lost per-request model identity: %+v", u.Requests)
				}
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

// Drive the production scanner without wall-clock sleeps, then inspect the
// persisted public evidence. The small remaining allowance detects repeated
// header charges and double charging of admitted headers.
func TestCodexSessionAdmissionEvidence(t *testing.T) {
	for _, mode := range []string{"rejected", "incremental", "unfinished", "replacement", "mutation", "budget"} {
		t.Run(mode, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			parent, child := usageFixture()
			day := filepath.Join(root, "sessions/2026/10/16")
			path := func(id string) string { return filepath.Join(day, "rollout-2026-10-16T12-00-00-"+id+".jsonl") }
			writeUsageRecords(t, path(usageParent), parent, "")
			writeUsageRecords(t, path(usageChild), child, "")
			extraID := "55555555-5555-5555-5555-555555555555"
			writeUsageRecords(t, path(extraID), []map[string]any{usageMeta(extraID, "")}, "EXCLUDED_PRIVATE_BODY\n")
			extra, err := os.ReadFile(path(extraID))
			if err != nil {
				t.Fatal(err)
			}
			header := extra[:strings.IndexByte(string(extra), '\n')+1]
			if mode == "incremental" || mode == "unfinished" {
				if err := os.WriteFile(path(extraID), header[:20], 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Operation: "review"})
			c.codex = newCodexReviewCapture()
			c.stream("stdout").Write([]byte(`{"type":"thread.started","thread_id":"` + usageParent + `"}` + "\n" + `{"type":"turn.completed"}` + "\n"))
			var selectedBytes int64
			for _, id := range []string{usageParent, usageChild} {
				b, err := os.ReadFile(path(id))
				if err != nil {
					t.Fatal(err)
				}
				selectedBytes += int64(len(b))
			}
			allowance := selectedBytes + int64(len(header)) + 64
			if mode == "budget" {
				allowance = 16
			}
			initial := int64(diagnosticByteLimit) - allowance
			c.diagnosticBytes = initial
			scopes := c.openDiagnosticScopes([]DiagnosticSource{{Root: root, Path: "sessions/2026/10/16", Pattern: codexRolloutName, Stream: "diagnostic", Optional: true, codexReview: true}}, 0)
			scan := func(final bool) {
				for _, s := range scopes {
					c.scanDiagnosticScope(s, 0, final)
				}
			}
			scan(false)
			first := c.diagnosticBytes
			for i := 0; i < 1000; i++ {
				scan(false)
			}
			if c.diagnosticBytes != first {
				t.Errorf("unchanged scans spent %d extra bytes", c.diagnosticBytes-first)
			}
			switch mode {
			case "incremental":
				f, err := os.OpenFile(path(extraID), os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.Write(header[20:])
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			case "replacement":
				if err := os.Rename(path(extraID), path(extraID)+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path(extraID), header, 0600); err != nil {
					t.Fatal(err)
				}
			case "mutation":
				if err := os.Truncate(path(extraID), 0); err != nil {
					t.Fatal(err)
				}
			}
			scan(true)
			if mode == "rejected" || mode == "incremental" {
				if spent := c.diagnosticBytes - initial; spent != selectedBytes+int64(len(header)) {
					t.Errorf("spent %d, want exactly selected records plus excluded header %d", spent, selectedBytes+int64(len(header)))
				}
			}
			c.closeDiagnosticScopes(scopes)
			c.finish(ProcessResult{}, nil)
			index := readEvidenceIndex(t, dir)
			u := index.CodexReviewUsage
			if u == nil || u.Total != nil || u.Status == "complete" || u.Status == "invalid" {
				t.Fatalf("unexpected accounting %+v", u)
			}
			if mode == "rejected" || mode == "incremental" {
				if !index.Complete || u.Status != "partial" || !slices.Contains(u.Reasons, "unaccounted_session") {
					t.Fatalf("lost completed exclusion: %+v %+v", index, u)
				}
			} else if index.Complete || index.Gap == "" {
				t.Fatalf("missing explicit gap: %+v", index)
			}
			for _, chunk := range index.Chunks {
				b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(b), "EXCLUDED_PRIVATE_BODY") {
					t.Fatal("captured excluded session contents")
				}
			}
		})
	}
}

func TestCodexUnfinishedSessionHeaderEvidence(t *testing.T) {
	for _, mode := range []string{"append only", "incremental append", "rewrite and grow"} {
		t.Run(mode, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			parent, child := usageFixture()
			day := filepath.Join(root, "sessions/2026/10/16")
			path := func(id string) string { return filepath.Join(day, "rollout-2026-10-16T12-00-00-"+id+".jsonl") }
			writeUsageRecords(t, path(usageParent), parent, "")
			writeUsageRecords(t, path(usageChild), child, "")
			original, err := os.ReadFile(path(usageChild))
			if err != nil {
				t.Fatal(err)
			}
			end := strings.IndexByte(string(original), '\n')
			prefix := original[:end]
			if mode == "incremental append" {
				prefix = prefix[:40]
			}
			if err := os.WriteFile(path(usageChild), prefix, 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path(usageChild))
			if err != nil {
				t.Fatal(err)
			}
			c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Operation: "review"})
			c.codex = newCodexReviewCapture()
			c.stream("stdout").Write([]byte(`{"type":"thread.started","thread_id":"` + usageParent + `"}` + "\n" + `{"type":"turn.completed"}` + "\n"))
			parentBytes, err := os.ReadFile(path(usageParent))
			if err != nil {
				t.Fatal(err)
			}
			// Leave only enough allowance for each emitted byte once. Prefix
			// verification must not spend that allowance a second time.
			initial := int64(diagnosticByteLimit - len(parentBytes) - len(original))
			c.diagnosticBytes = initial
			scopes := c.openDiagnosticScopes([]DiagnosticSource{{Root: root, Path: "sessions/2026/10/16", Pattern: codexRolloutName, Stream: "diagnostic", Optional: true, codexReview: true}}, 0)
			scan := func(final bool) {
				for _, s := range scopes {
					c.scanDiagnosticScope(s, 0, final)
				}
			}
			unchanged := func() {
				spent := c.diagnosticBytes
				for i := 0; i < 100; i++ {
					scan(false)
				}
				if c.diagnosticBytes != spent {
					t.Fatal("unchanged header spent the byte budget again")
				}
			}
			scan(false)
			unchanged()
			appendBytes := func(b []byte) {
				f, err := os.OpenFile(path(usageChild), os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.Write(b)
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "incremental append" {
				appendBytes(original[len(prefix):end])
				scan(false)
				unchanged()
			}
			if mode == "rewrite and grow" {
				foreign := strings.Replace(string(original[:end]), usageParent, "55555555-5555-5555-5555-555555555555", 1)
				if len(foreign) != end {
					t.Fatal("fixture did not preserve metadata length")
				}
				body, err := json.Marshal(usageRecord("response_item", map[string]any{"type": "message", "text": "FOREIGN_SESSION_BODY"}))
				if err != nil {
					t.Fatal(err)
				}
				// WriteFile truncates/rewrites the same inode and grows it before
				// another scan can observe the intermediate state.
				if err := os.WriteFile(path(usageChild), append([]byte(foreign+"\n"), append(body, '\n')...), 0600); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(path(usageChild))
				if err != nil {
					t.Fatal(err)
				}
				if !os.SameFile(before, after) || after.Size() <= before.Size() {
					t.Fatal("fixture did not rewrite and grow the same inode")
				}
			} else {
				appendBytes(original[end:])
			}
			scan(true)
			spent := c.diagnosticBytes - initial
			c.closeDiagnosticScopes(scopes)
			c.finish(ProcessResult{}, nil)
			index := readEvidenceIndex(t, dir)
			var retained strings.Builder
			for _, chunk := range index.Chunks {
				if strings.HasPrefix(chunk.Stream, "diagnostic-") {
					b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
					if err != nil {
						t.Fatal(err)
					}
					retained.Write(b)
				}
			}
			if strings.Contains(retained.String(), "FOREIGN_SESSION_BODY") {
				t.Error("foreign session body entered protected evidence through stale cached metadata")
			}
			if mode == "rewrite and grow" {
				if index.Complete || !strings.Contains(index.Gap, "metadata prefix changed") {
					t.Errorf("missing explicit prefix mutation gap: %+v", index)
				}
				if strings.Contains(retained.String(), usageChild) {
					t.Error("mutated child metadata entered evidence")
				}
			} else {
				if !index.Complete || index.CodexReviewUsage == nil || index.CodexReviewUsage.Status != "complete" || index.CodexReviewUsage.Total == nil || index.CodexReviewUsage.Total.TotalTokens != 180 {
					t.Errorf("append-only session lost accounting: %+v %+v", index, index.CodexReviewUsage)
				}
				if spent != int64(len(parentBytes)+len(original)) {
					t.Errorf("spent %d bytes, want each source byte once: %d", spent, len(parentBytes)+len(original))
				}
				if !strings.Contains(retained.String(), usageChild) {
					t.Error("append-only child missing from retained evidence")
				}
			}
		})
	}
}

func TestCodexReviewPEMAccountingEvidence(t *testing.T) {
	for _, mode := range []string{"control", "medium", "high", "xhigh", "minimal", "none", "native error", "known secret", "known model", "known response", "known parent", "known child", "known root", "known record type", "known error", "malformed counters", "malformed context", "malformed sanitized request", "unknown effort", "malformed cumulative"} {
		t.Run(mode, func(t *testing.T) {
			parent, child := usageFixture()
			effort := mode
			if mode == "control" || mode == "native error" || strings.HasPrefix(mode, "known ") || strings.HasPrefix(mode, "malformed ") || mode == "unknown effort" {
				effort = "medium"
			}
			child[2]["payload"].(map[string]any)["effort"] = effort
			marker := "no key material here"
			if mode != "control" {
				marker = "testdata/key.pem:1:-----BEGIN PRIVATE KEY-----"
			}
			// Keep the active PEM state across a different free-text path and across
			// accounting metadata; all of these payload strings must stay screened.
			inserted := []map[string]any{usageRecord("response_item", map[string]any{"type": "function_call_output", "output": marker})}
			child = append(child[:2], append(inserted, child[2:]...)...)
			if mode != "control" {
				child = append(child, usageRecord("response_item", map[string]any{"type": "message", "text": "QUJDREVGR0hJSktMTU5PUA=="}), usageRecord("response_item", map[string]any{"type": "message", "text": "CDEF"}), usageRecord("response_item", map[string]any{"type": "message", "text": "-----END PRIVATE KEY-----"}))
			}
			if mode == "native error" || mode == "known error" {
				child = append(child[:4], append([]map[string]any{usageRecord("event_msg", map[string]any{"type": "error", "model": map[string]any{"untrusted": "CDEF"}})}, child[4:]...)...)
			}
			req, root := testRequest(t)
			req.Model = "gpt-6.1-sol"
			req.Reasoning = effort
			dir := filepath.Join(root, "evidence")
			cfg := &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Operation: "review"}
			switch mode {
			case "known secret":
				cfg.Secrets = []string{"medium"}
			case "known model":
				cfg.Secrets = []string{"gpt-6.1-sol"}
			case "known response":
				cfg.Secrets = []string{"resp_first"}
			case "known parent":
				cfg.Secrets = []string{usageParent}
			case "known child":
				cfg.Secrets = []string{usageChild}
			case "known root":
				cfg.Secrets = []string{usageRoot}
			case "known record type":
				cfg.Secrets = []string{"token_usage_record"}
			case "known error":
				cfg.Secrets = []string{"error"}
			case "malformed counters":
				cfg.Secrets = []string{"medium"}
				delete(child[4]["payload"].(map[string]any)["usage"].(map[string]any), "cached_input_tokens")
			case "malformed sanitized request":
				cfg.Secrets = []string{"resp_first"}
				delete(child[4]["payload"].(map[string]any)["usage"].(map[string]any), "cached_input_tokens")
			case "unknown effort":
				child[3]["payload"].(map[string]any)["effort"] = "UNAPPROVEDEFFORT"
			case "malformed cumulative":
				delete(child[4]["payload"].(map[string]any)["thread_token_usage"].(map[string]any), "cached_input_tokens")
			case "malformed context":
				child[3]["payload"].(map[string]any)["effort"] = 123
			}
			if mode != "control" {
				child[3]["payload"].(map[string]any)["untrusted_label"] = "CDEF"
			}
			adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "credentials"), Runtime: filepath.Join(root, "runtime"), Runner: usageFixtureRunner{t: t, parent: parent, child: child}, Evidence: cfg})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			index := readEvidenceIndex(t, dir)
			u := index.CodexReviewUsage
			if strings.HasPrefix(mode, "malformed ") {
				if u.Status != "invalid" {
					t.Fatalf("native corruption was hidden: %+v", u)
				}
				if mode == "malformed cumulative" && (u.Observed == nil || u.Observed.TotalTokens != 180) {
					t.Fatalf("valid response usage erased by invalid cumulative data: %+v", u)
				}
			} else if strings.HasPrefix(mode, "known ") {
				if u.Status == "complete" || u.Status == "invalid" || u.Total != nil {
					t.Fatalf("sanitized accounting misclassified: %+v", u)
				}
				b, _ := json.Marshal(u)
				for _, secret := range cfg.Secrets {
					if strings.Contains(string(b), secret) {
						t.Fatal("known credential entered derived accounting")
					}
				}
				expected := int64(180)
				if mode == "known response" {
					expected = 60
				}
				if mode == "known secret" || mode == "known model" || mode == "known response" || mode == "known error" {
					if u.Status != "partial" || u.Observed == nil || u.Observed.TotalTokens != expected {
						t.Fatalf("valid observed usage lost: %+v", u)
					}
				}
			} else if mode == "unknown effort" {
				if u.Status != "partial" || u.Observed == nil || u.Observed.TotalTokens != 180 {
					t.Fatalf("unknown metadata was exempted or valid counters lost: %+v", u)
				}
				b, _ := json.Marshal(u)
				if strings.Contains(string(b), "UNAPPROVEDEFFORT") {
					t.Fatal("arbitrary effort entered index")
				}
			} else if mode == "native error" {
				if u.Status != "partial" || !strings.Contains(strings.Join(u.Reasons, ","), "native_request_failure") {
					t.Fatalf("native error lost: %+v", u)
				}
			} else if u.Status != "complete" || u.Total == nil || u.Total.TotalTokens != 180 {
				t.Fatalf("honest accounting lost: %+v", u)
			}
			for _, chunk := range index.Chunks {
				b, e := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if e != nil {
					t.Fatal(e)
				}
				if strings.Contains(string(b), "QUJDREVGR0hJSktMTU5PUA==") || strings.Contains(string(b), "CDEF") {
					t.Fatal("private PEM continuation retained")
				}
				for _, secret := range cfg.Secrets {
					if strings.Contains(string(b), secret) {
						t.Fatal("known credential entered canonical evidence")
					}
				}
				if !SafeDiagnostic(b) {
					t.Fatal("retained evidence failed host screening")
				}
			}
		})
	}
}
