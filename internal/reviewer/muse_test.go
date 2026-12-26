package reviewer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func museEvent(typ, run, terminal, text string) string {
	data, _ := json.Marshal(map[string]any{"schema_version": 1, "payload_type": typ,
		"payload": map[string]any{"run_stream": map[string]string{"id": run}, "terminal": terminal, "text": text}})
	return string(data) + "\n"
}

func TestMuseReviewAcceptsOnlyItsCompletedNativeResult(t *testing.T) {
	const body = "## Native review\n\nKeep `value` and café intact.\n"
	started := museEvent("run.lifecycle.started", "main", "", "")
	completed := museEvent("run.terminal.completed", "main", "completed", body)
	for _, tc := range []struct {
		name, stream string
		want         Classification
	}{
		{"completed", started + museEvent("run.output.delta", "main", "", "earlier commentary") + completed, Success},
		{"child result ignored", started + museEvent("run.terminal.completed", "child", "completed", "child commentary") + completed, Success},
		{"missing terminal", started + museEvent("run.output.delta", "main", "", body), InvalidOutput},
		{"child cannot complete parent", started + museEvent("run.terminal.completed", "child", "completed", body), InvalidOutput},
		{"native failure", started + museEvent("run.terminal.failed", "main", "failed", body), NativeFailed},
		{"duplicate result", started + completed + completed, InvalidOutput},
		{"malformed stream", started + "broken\n" + completed, InvalidOutput},
		{"empty result", started + museEvent("run.terminal.completed", "main", "completed", ""), InvalidOutput},
		{"credential result", started + museEvent("run.terminal.completed", "main", "completed", "sk-ant-api03-"+strings.Repeat("A", 24)), CredentialDetected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, root := testRequest(t)
			runner := &captureRunner{stdout: []byte(tc.stream)}
			adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
			err := adapter.Review(context.Background(), req)
			if Classify(err) != tc.want {
				t.Fatalf("classification=%s err=%v", Classify(err), err)
			}
			output, readErr := os.ReadFile(req.OutputPath)
			if tc.want == Success {
				if readErr != nil || string(output) != body {
					t.Fatalf("native prose changed: %q, %v", output, readErr)
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatalf("failed review published output: %v", readErr)
			}
		})
	}
}

func TestMuseRequiresBrowserCredentialsBeforeLaunching(t *testing.T) {
	req, root := testRequest(t)
	runner := &captureRunner{}
	adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
	if err := os.WriteFile(filepath.Join(root, "auth", "auth.json"), []byte(`{"schema_version":1,"providers":{"meta":{"api_key":"synthetic-key"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Review(context.Background(), req); Classify(err) != AuthenticationRequired || runner.spec.Path != "" {
		t.Fatalf("API-key billing was allowed: %v", err)
	}
}

func TestMuseNativeCommandContract(t *testing.T) {
	req, root := testRequest(t)
	req.Model, req.Reasoning = "muse-spark", "high"
	runner := &captureRunner{stdout: []byte(museEvent("run.lifecycle.started", "main", "", "") + museEvent("run.terminal.completed", "main", "completed", "native review"))}
	adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	args := runner.spec.Args
	if len(args) == 0 || args[0] != "exec" || runner.spec.Path != "/bin/true" || runner.spec.Dir != req.CheckoutPath {
		t.Fatalf("unexpected Muse invocation: %+v", runner.spec)
	}
	for flag, want := range map[string]string{
		"--provider": "meta", "--workspace": req.CheckoutPath,
		"--model": req.Model, "--reasoning-effort": req.Reasoning, "--worktree": "off",
	} {
		if got := argValue(args, flag); got != want {
			t.Errorf("%s=%q, want %q", flag, got, want)
		}
	}
	if containsArg(args, "--no-session-log") || containsArg(args, "--yolo") || containsArg(args, "--trust-workspace") {
		t.Fatalf("Muse must log sessions and leave the workspace untrusted: %v", args)
	}
	for _, flag := range []string{"--json", "--no-foreign-personal-context", "--user-input-auto-resolve", "--disable-approval", "--disable-sandbox"} {
		if !containsArg(args, flag) {
			t.Errorf("missing headless flag %s: %v", flag, args)
		}
	}
	prompt := args[len(args)-1]
	if !strings.Contains(prompt, req.BaseCommit+"..."+req.HeadCommit) || containsArg(args, "--add-dir") || strings.Contains(prompt, "README") {
		t.Fatalf("unexpected review prompt or context dependency: %v", args)
	}
	for name, want := range map[string]string{
		"MUSE_NO_AUTO_UPDATE": "1", "TBH_CREDENTIAL_BACKEND": "file", "TBH_DISABLE_TELEMETRY": "1",
	} {
		if got := envValue(runner.spec, name); got != want {
			t.Errorf("%s=%q, want %q", name, got, want)
		}
	}
	home := envValue(runner.spec, "HOME")
	configHome := envValue(runner.spec, "XDG_CONFIG_HOME")
	if !strings.HasPrefix(home, filepath.Join(root, "runtime")+string(os.PathSeparator)) || configHome != filepath.Dir(home) {
		t.Fatalf("Muse settings escaped invocation: HOME=%q XDG_CONFIG_HOME=%q", home, configHome)
	}
	if got := envValue(runner.spec, "XDG_DATA_HOME"); got != filepath.Join(home, ".local", "share") {
		t.Fatalf("Muse sessions escaped invocation: XDG_DATA_HOME=%q", got)
	}
}

// These unchanged lifecycle events were captured from pinned Muse against a
// loopback parallel workflow. It completes the original parent turn empty,
// then resumes that same parent session under a new command/run identity.
func TestMuseReviewUsesCompletedOwnedWorkflowContinuation(t *testing.T) {
	raw, err := os.ReadFile("testdata/muse-workflow-parent-turns.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, name := range []string{"captured completed continuation", "foreign child session", "unlinked continuation", "unfinished continuation", "failed continuation", "duplicate terminal", "wrong client", "wrong run identity"} {
		t.Run(name, func(t *testing.T) {
			stream := append([]string(nil), lines...)
			change := func(index int, apply func(map[string]any)) {
				var event map[string]any
				if err := json.Unmarshal([]byte(stream[index]), &event); err != nil {
					t.Fatal(err)
				}
				apply(event)
				encoded, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				stream[index] = string(encoded)
			}
			want := InvalidOutput
			switch name {
			case "captured completed continuation":
				want = Success
			case "foreign child session":
				// Preserve initial empty parent completion, but all later events belong
				// to a child. Its nonempty completed result cannot finish the parent.
				for i := 4; i < len(stream); i++ {
					change(i, func(e map[string]any) { e["stream"].(map[string]any)["id"] = "foreign-child" })
				}
			case "unlinked continuation":
				stream = append(stream[:5], stream[6:]...)
			case "unfinished continuation":
				stream = stream[:len(stream)-1]
			case "failed continuation":
				want = NativeFailed
				change(len(stream)-1, func(e map[string]any) {
					e["payload_type"] = "run.terminal.failed"
					e["payload"].(map[string]any)["terminal"] = "failed"
				})
			case "duplicate terminal":
				stream = append(stream, stream[len(stream)-1])
			case "wrong client":
				change(4, func(e map[string]any) { e["payload"].(map[string]any)["client_id"] = "unrelated" })
			case "wrong run identity":
				change(6, func(e map[string]any) {
					e["payload"].(map[string]any)["run_stream"].(map[string]any)["id"] = "unowned-run"
				})
			}
			req, root := testRequest(t)
			runner := &captureRunner{stdout: []byte(strings.Join(stream, "\n") + "\n")}
			adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
			err := adapter.Review(context.Background(), req)
			if Classify(err) != want {
				t.Fatalf("classification=%s want=%s: %v", Classify(err), want, err)
			}
			body, err := os.ReadFile(req.OutputPath)
			if want == Success {
				if err != nil || string(body) != "Controlled workflow completed." {
					t.Fatalf("wrong final parent body %q: %v", body, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("incomplete or unowned review published")
			}
		})
	}
}
