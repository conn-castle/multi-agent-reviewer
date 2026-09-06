package normalize

import (
	"bytes"
	"context"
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
	composed, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("native review body\n")},
	}, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, composed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schema, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &recordingNormalizeRunner{body: []byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[]}`)}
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
		Operation:  OpDraft,
	})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(runner.spec.Args, "\n")
	for _, config := range []string{"approval_policy=never", "sandbox_mode=danger-full-access"} {
		if !strings.Contains(args, "-c\n"+config) {
			t.Fatalf("normalizer missing unattended execution config %s", config)
		}
	}
	if strings.Contains(args, "--sandbox\nread-only") {
		t.Fatal("normalizer overrides YOLO permissions")
	}
	if !strings.Contains(args, "--skip-git-repo-check") {
		t.Fatalf("missing no-repository mode: %s", args)
	}
	if !strings.Contains(args, "--output-schema\n"+schema) {
		t.Fatalf("missing output schema: %s", args)
	}
	if !strings.Contains(args, "LEFT") && !strings.Contains(string(runner.spec.Stdin), "LEFT") {
		t.Fatal("missing LEFT/RIGHT guidance")
	}
	if !bytes.HasPrefix(runner.spec.Stdin, []byte(Instruction)) {
		t.Fatal("Codex prompt did not use the retained instruction bytes")
	}
	if !strings.Contains(string(runner.spec.Stdin), "native review body") {
		t.Fatal("native review was not provided on stdin")
	}
	if !strings.Contains(string(runner.spec.Stdin), "### Codex") {
		t.Fatal("provider source label was not provided on stdin")
	}
	if !strings.Contains(string(runner.spec.Stdin), "diff --git") {
		t.Fatal("reviewed diff was not provided on stdin")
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
	if !strings.Contains(string(body), "APPROVE") {
		t.Fatalf("body=%s", body)
	}
}

func TestCodexNormalizeClassifiesAuthFailure(t *testing.T) {
	root := t.TempDir()
	composed, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("review\n")},
	}, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		InputPath:  writeFile(t, root, "model-input", string(composed)),
		SchemaPath: writeFile(t, root, "schema.json", `{"type":"object"}`),
		OutputPath: filepath.Join(root, "out.json"),
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
		Operation:  OpDraft,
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
	composed, err := ComposeModelInput([]ProviderSource{
		{Provider: reviewer.Codex, Classification: string(reviewer.Success), Body: []byte("native review body\n")},
	}, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		InputPath:  writeFile(t, root, "model-input", string(composed)),
		SchemaPath: writeFile(t, root, "schema.json", `{"type":"object"}`),
		OutputPath: filepath.Join(root, "out.json"),
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
		Operation:  OpDraft,
	}
	first := &recordingNormalizeRunner{body: []byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[]}`), writeHistory: true}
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
	r.spec = spec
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
	path := ""
	for i, arg := range spec.Args {
		if arg == "--output-last-message" && i+1 < len(spec.Args) {
			path = spec.Args[i+1]
		}
	}
	if path == "" {
		return reviewer.ProcessResult{}, &reviewer.Error{Classification: reviewer.LaunchFailed, Message: "missing last-message path"}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return reviewer.ProcessResult{}, err
	}
	if err := os.WriteFile(path, r.body, 0o600); err != nil {
		return reviewer.ProcessResult{}, err
	}
	return reviewer.ProcessResult{}, nil
}

type failingRunner struct {
	stderr []byte
}

func (r failingRunner) Run(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	return reviewer.ProcessResult{ExitCode: 1, Stderr: r.stderr}, &reviewer.Error{Classification: reviewer.NativeFailed, Message: "native process exited nonzero"}
}
