package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const sampleDiff = `diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,3 +1,3 @@
 context
-deleted
+added
 context
`

func TestCodexNormalizeCommandUsesSchemaAndNoRepository(t *testing.T) {
	root := t.TempDir()
	input := filepath.Join(root, "model-input")
	schema := filepath.Join(root, "schema.json")
	output := filepath.Join(root, "normalized-output")
	auth := filepath.Join(root, "auth")
	runtime := filepath.Join(root, "runtime")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	composed, err := findingModelInput(map[string]any{"provider": "codex", "lines": []string{"native review body\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, composed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schema, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &recordingNormalizeRunner{body: []byte(`{"segments":[{"start_line":1,"kind":"finding"}]}`)}
	adapter := NewCodex(reviewer.Config{
		Binary:     "/bin/true",
		AuthSource: auth,
		Runtime:    runtime,
		Runner:     runner,
	})
	err = adapter.Normalize(context.Background(), Request{
		InputPath:  input,
		SchemaPath: schema,
		OutputPath: output,
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
		Operation:  OpExtract,
	})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(runner.spec.Args, "\n")
	if !strings.Contains(args, "dispatch\nstart\n--agent\ncodex") {
		t.Fatalf("not an Agent Layer start: %s", args)
	}
	if strings.Contains(args, "--output-schema") {
		t.Fatalf("extraction still requires final JSON: %s", args)
	}
	if !bytes.HasPrefix(runner.spec.Stdin, []byte(extractionInstruction)) {
		t.Fatal("Codex prompt did not use the retained instruction bytes")
	}
	if strings.Contains(string(runner.spec.Stdin), "native review body") {
		t.Fatal("native review should be read as Markdown, not appended to instructions")
	}
	if envValue(runner.spec.ExtraEnv, "MAR_FINDINGS_SOURCE") == "" {
		t.Fatal("source file missing")
	}
	if strings.Contains(string(runner.spec.Stdin), "diff --git") {
		t.Fatal("extraction should receive only its source")
	}
	if runner.spec.Dir == "" || strings.Contains(runner.spec.Dir, "checkout") {
		t.Fatalf("workdir=%q", runner.spec.Dir)
	}
	if got := envValue(runner.spec.ExtraEnv, "CODEX_HOME"); got == auth || got == "" {
		t.Fatalf("CODEX_HOME should be projected, got %q", got)
	}
	body, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "selections") {
		t.Fatalf("body=%s", body)
	}
}

func TestCodexNormalizeClassifiesAuthFailure(t *testing.T) {
	root := t.TempDir()
	composed, err := findingModelInput(map[string]any{"provider": "codex", "lines": []string{"review\n"}})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		InputPath:  writeFile(t, root, "model-input", string(composed)),
		SchemaPath: writeFile(t, root, "schema.json", `{"type":"object"}`),
		OutputPath: filepath.Join(root, "out.json"),
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
		Operation:  OpExtract,
	}
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := failingRunner{stderr: []byte("authentication required")}
	adapter := NewCodex(reviewer.Config{
		Binary:     "/bin/true",
		AuthSource: auth,
		Runtime:    filepath.Join(root, "runtime"),
		Runner:     runner,
	})
	err = adapter.Normalize(context.Background(), req)
	if reviewer.Classify(err) != reviewer.AuthenticationRequired {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestNormalizeStartsFreshOnSequentialInvocations(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	runtime := filepath.Join(root, "runtime")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	composed, err := findingModelInput(map[string]any{"provider": "codex", "lines": []string{"native review body\n"}})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		InputPath:  writeFile(t, root, "model-input", string(composed)),
		SchemaPath: writeFile(t, root, "schema.json", `{"type":"object"}`),
		OutputPath: filepath.Join(root, "out.json"),
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
		Operation:  OpExtract,
	}
	first := &recordingNormalizeRunner{body: []byte(`{"segments":[{"start_line":1,"kind":"finding"}]}`), writeHistory: true}
	cfg := reviewer.Config{Binary: "/bin/true", AuthSource: auth, Runtime: runtime, Runner: first}
	if err := NewCodex(cfg).Normalize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	second := &recordingNormalizeRunner{body: first.body, inspect: true}
	cfg.Runner = second
	req.OutputPath = filepath.Join(root, "out2.json")
	if err := NewCodex(cfg).Normalize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if second.sawHistory {
		t.Fatal("normalizer inherited prior history")
	}
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func envValue(env []reviewer.EnvAssignment, name string) string {
	for _, item := range env {
		if item.Name == name {
			return item.Value
		}
	}
	return ""
}

type recordingNormalizeRunner struct {
	spec         reviewer.ProcessSpec
	body         []byte
	writeHistory bool
	inspect      bool
	sawHistory   bool
}

func (r *recordingNormalizeRunner) Run(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	if spec.Args[1] == "start" {
		prompt, _ := os.ReadFile(argument(spec.Args, "--prompt-file"))
		r.spec = spec
		r.spec.Stdin = prompt
	}
	if argument(spec.Args, "--output-schema") == "" {
		if err := saveTestFinding(envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE"), envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE")); err != nil {
			return reviewer.ProcessResult{}, err
		}
	}
	auth := envValue(spec.ExtraEnv, "CODEX_HOME")
	if r.inspect {
		if _, err := os.Stat(filepath.Join(auth, "history.jsonl")); err == nil {
			r.sawHistory = true
		}
	}
	if r.writeHistory && auth != "" {
		if err := os.WriteFile(filepath.Join(auth, "history.jsonl"), []byte("learned-instructions"), 0o600); err != nil {
			return reviewer.ProcessResult{}, err
		}
	}
	id := "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(spec.Dir, ".agent-layer/tmp/runs", id, "result.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return reviewer.ProcessResult{}, err
	}
	if err := os.WriteFile(path, r.body, 0600); err != nil {
		return reviewer.ProcessResult{}, err
	}
	record, _ := json.Marshal(map[string]any{"id": id, "state": "completed", "provider_launch_intent": true})
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "dispatch.json"), record, 0600); err != nil {
		return reviewer.ProcessResult{}, err
	}
	for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte("fixture\n"), 0600); err != nil {
			return reviewer.ProcessResult{}, err
		}
	}
	body, _ := json.Marshal(dispatchObservation{Handle: "test-native-normalize", Invocation: id, State: "completed", Stopped: true, ResultPath: path})
	return reviewer.ProcessResult{Stdout: body}, nil
}

type failingRunner struct {
	stderr []byte
}

func (r failingRunner) Run(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	return reviewer.ProcessResult{ExitCode: 1, Stderr: r.stderr}, &reviewer.Error{Classification: reviewer.NativeFailed, Message: "native process exited nonzero"}
}
