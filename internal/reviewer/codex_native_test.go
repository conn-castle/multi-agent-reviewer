package reviewer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// This qualification uses the pinned CLI, its actual review --base harness and
// a loopback Responses fixture. There is no subscription/account/model call.
// Opt in with MAR_CODEX_REVIEW_NATIVE_BINARY=/absolute/path/to/pinned/codex.
func TestCodexNativeReviewSessionAccounting(t *testing.T) {
	binary := os.Getenv("MAR_CODEX_REVIEW_NATIVE_BINARY")
	if binary == "" {
		t.Skip("set MAR_CODEX_REVIEW_NATIVE_BINARY to qualify the pinned native review boundary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	wantVersion := "codex-cli " + install.EmbeddedNativeRecipe().Providers[Codex].Version
	version, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil || strings.TrimSpace(string(version)) != wantVersion {
		t.Fatalf("requires pinned %s: %q %v", wantVersion, version, err)
	}
	req, root := testRequest(t)
	req.BaseCommit = req.HeadCommit
	if err := os.CopyFS(req.CheckoutPath, fstest.MapFS{
		"price.py":                              {Data: []byte("def discount(price, percent):\n    return price * (1 - percent)\n")},
		"AGENTS.override.md":                    {Data: []byte("mar-test-override")},
		".agents/skills/mar-test-repo/SKILL.md": {Data: []byte("---\nname: mar-test-repo\ndescription: mar-test-skill\n---\nmar-test-body\n")},
		".codex/skills/mar-test-codex/SKILL.md": {Data: []byte("---\nname: mar-test-codex\ndescription: mar-test-skill\n---\nmar-test-body\n")},
	}); err != nil {
		t.Fatal(err)
	}
	req.HeadCommit = initGitCheckout(t, req.CheckoutPath) // isolated synthetic Git fixture only
	req.Model = "gpt-6.1-sol"
	req.Reasoning = "medium"
	var mu sync.Mutex
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected fixture request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		var request map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, TransportLimitBytes)).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		requests = append(requests, request)
		mu.Unlock()
		text := `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"Synthetic review complete.","overall_confidence_score":1.0}`
		item := map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
		events := []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_fixture", "status": "in_progress", "output": []any{}}},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "resp_fixture", "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 100, "input_tokens_details": map[string]int{"cached_tokens": 40}, "output_tokens": 20, "output_tokens_details": map[string]int{"reasoning_tokens": 5}, "total_tokens": 120}}},
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			b, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], b)
		}
	}))
	defer server.Close()
	var credential *syscall.Credential
	if os.Geteuid() == 0 {
		credential = &syscall.Credential{Uid: NativeUID, Gid: NativeUID}
		for _, path := range []string{filepath.Dir(root), root} {
			if err := os.Chmod(path, 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	auth := filepath.Join(root, "credentials")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"OPENAI_API_KEY":"synthetic-loopback-only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyCredential(auth, credential); err != nil {
		t.Fatal(err)
	}
	if err := applyCredential(filepath.Join(auth, "auth.json"), credential); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(root, "runtime") // same exact paths in both model-visible requests
	var outputs []string
	for _, ephemeral := range []bool{true, false} {
		dir := filepath.Join(root, fmt.Sprintf("evidence-%t", ephemeral))
		req.OutputPath = filepath.Join(root, fmt.Sprintf("output-%t", ephemeral))
		cfg := Config{Binary: binary, AuthSource: auth, Runtime: runtime, Credential: credential, Runner: codexLoopbackRunner{server.URL, ephemeral}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Model: req.Model, Reasoning: req.Reasoning, Operation: "review"}}
		if err := (CodexReviewer{cfg}).Review(ctx, req); err != nil {
			t.Fatalf("native review ephemeral=%v: %v", ephemeral, err)
		}
		body, err := os.ReadFile(req.OutputPath)
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, string(body))
		index := readEvidenceIndex(t, dir)
		u := index.CodexReviewUsage
		if !index.Complete || u == nil {
			t.Fatalf("capture ephemeral=%v: %+v", ephemeral, index)
		}
		if ephemeral {
			if u.Status != "unavailable" || u.Total != nil {
				t.Fatalf("outer zero invented usage: %+v", u)
			}
		} else {
			want := CodexTokenUsage{100, 40, 0, 20, 5, 120}
			if u.Status != "complete" || u.Total == nil || *u.Total != want || u.RequestCount != 1 {
				t.Fatalf("retained session accounting: %+v", u)
			}

		}
	}
	entries, err := os.ReadDir(auth)
	if err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
		t.Fatal("session files escaped to shared credentials")
	}
	if credential != nil {
		count := 0
		err := filepath.WalkDir(filepath.Join(runtime, "auth", "sessions"), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasSuffix(path, ".jsonl") {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if info.Sys().(*syscall.Stat_t).Uid != NativeUID {
					t.Fatal("native session was not owned by the isolated UID")
				}
				count++
			}
			return nil
		})
		if err != nil || count != 2 {
			t.Fatalf("isolated parent/child persistence: files=%d err=%v", count, err)
		}
	}
	if !reflect.DeepEqual(outputs, []string{"Synthetic review complete.", "Synthetic review complete."}) {
		t.Fatalf("native output changed: %q", outputs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("native requests = %d, want exactly one per review", len(requests))
	}
	// Compare every model-visible field, including instructions, prompt and tools.
	// Only native transport item IDs and session/cache metadata are nondeterministic.
	for _, request := range requests {
		if body := fmt.Sprint(request); strings.Contains(body, "mar-test-") || strings.Contains(body, "<skills_instructions>") {
			t.Fatal("Codex included repository instructions or skills in the model request")
		}
		delete(request, "client_metadata")
		delete(request, "prompt_cache_key")
		for _, item := range request["input"].([]any) {
			delete(item.(map[string]any), "id")
		}
	}
	if !reflect.DeepEqual(requests[0], requests[1]) {
		a, _ := json.Marshal(requests[0])
		b, _ := json.Marshal(requests[1])
		t.Fatalf("persistence changed model-visible request:\nephemeral: %s\nretained: %s", a, b)
	}
	if !strings.Contains(fmt.Sprint(requests[1]["input"]), req.BaseCommit) {
		t.Fatal("native review prompt lost the production --base target")
	}
	t.Log("pinned native review --base: identical model-visible requests, unchanged output, reconciled 100/40/20 token fixture")
}

type codexLoopbackRunner struct {
	url       string
	ephemeral bool
}

func (r codexLoopbackRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	at := argIndex(spec.Args, "review")
	overrides := []string{"-c", `model_provider="fixture"`, "-c", `model_providers.fixture.name="fixture"`, "-c", `model_providers.fixture.wire_api="responses"`, "-c", "model_providers.fixture.base_url=" + tomlQuoted(r.url+"/v1"), "-c", "model_providers.fixture.supports_websockets=false", "-c", "model_providers.fixture.request_max_retries=0", "-c", "model_providers.fixture.stream_max_retries=0"}
	if r.ephemeral {
		overrides = append(overrides, "--ephemeral")
	}
	spec.Args = append(append(append([]string{}, spec.Args[:at]...), overrides...), spec.Args[at:]...)
	return (NativeRunner{}).Run(ctx, spec)
}
