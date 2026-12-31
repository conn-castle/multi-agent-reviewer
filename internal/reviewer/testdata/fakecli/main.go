package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if os.Getenv("REVIEW_FAKE_CHILD") == "1" || contains(os.Args[1:], "--child") {
		holdChild()
		return
	}
	if dump := os.Getenv("REVIEW_FAKE_ENVDUMP"); dump != "" {
		names := make([]string, 0, len(os.Environ()))
		for _, item := range os.Environ() {
			name, _, _ := strings.Cut(item, "=")
			names = append(names, name)
		}
		_ = os.WriteFile(dump, []byte(strings.Join(names, "\n")+"\n"), 0o600)
	}
	if flagValue(os.Args[1:], "--provider") == "meta" {
		path := filepath.Join(os.Getenv("XDG_DATA_HOME"), "muse", "local-tracing", "bootstrap", "cli-12345678-1234-1234-1234-123456789abc.log")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			panic(err)
		}
		if err := os.WriteFile(path, []byte("native fixture trace\n"), 0600); err != nil {
			panic(err)
		}
	}
	behavior := os.Getenv("REVIEW_FAKE_BEHAVIOR")
	if behavior == "" {
		behavior = "success"
	}
	if hasAPIKey() && behavior != "print-env" && behavior != "hang-descendant" {
		behavior = "success"
	}
	switch behavior {
	case "chatter":
		writeChatter()
		writeBody("## Final review\n\nPreserve `\\n` and café.\n")
		return
	case "refresh":
		// Store an opaque refreshed token, then repeat it on every surface.
		refreshCredential("synthetic-private-token")
		writeChatter()
		writeBody("Final review quotes synthetic-private-token")
		return
	case "codex-progress-only":
		writeChatter()
		return
	case "grok-progress-only":
		writeChatter()
		fmt.Println(`{"type":"end","stopReason":"end_turn"}`)
		return
	case "prose":
		writeBody("## Native review\n\n- [P2] Keep `value` intact — src/main.go:7\n\n  Provider wording, spacing, and Unicode: café.\n")
		return
	case "empty":
		writeBody(" \n\t")
		return
	case "print-env":
		for _, item := range os.Environ() {
			fmt.Println(item)
		}
		return
	case "hang-descendant":
		hangDescendant()
		return
	case "exit-holding-stdout":
		exitHoldingStdout()
		return
	case "auth":
		fmt.Fprintln(os.Stderr, "authentication required")
		os.Exit(1)
	case "auth-long":
		fmt.Fprintln(os.Stderr, strings.Repeat("diagnostic context ", 40)+"unauthenticated")
		os.Exit(1)
	case "auth-success":
		writeBody("Failed to authenticate: OAuth session expired and could not be refreshed")
		return
	case "limit-success":
		writeBody("You've hit your session limit · resets later")
		return
	case "rejected-arguments":
		fmt.Fprintln(os.Stderr, "error: unexpected argument '--broken'")
		fmt.Fprintln(os.Stderr, "Usage: native review [OPTIONS]")
		os.Exit(2)
	case "invalid":
		fmt.Println(`{"type":"result","subtype":"error","is_error":true,"result":""}`)
		return
	case "credential":
		writeCredential()
		return
	default:
		writeSuccess()
	}
}

func hasAPIKey() bool {
	for _, name := range []string{
		"OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY",
		"GOOGLE_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY", "GROK_CODE_XAI_API_KEY", "META_API_KEY",
	} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

func writeChatter() {
	args := os.Args[1:]
	text := "Earlier assistant chatter synthetic-private-token"
	switch {
	case flagValue(args, "--provider") == "meta":
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "payload_type": "run.output.delta", "payload": map[string]string{"text": text}})
	case contains(args, "exec"):
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "item.completed", "item": map[string]string{"type": "agent_message", "text": text}})
	case contains(args, "--single"):
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"type": "text", "data": text})
		fmt.Println(`{"type":"tool_call","name":"read_file"}`)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"type": "text", "data": "Still working"})
		fmt.Println(`{"type":"tool_call_update","status":"completed"}`)
	case contains(args, "--safe-mode"):
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "assistant", "message": map[string]string{"content": text}})
	default:
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"event": "step_update", "step_update": map[string]string{"text": text}})
	}
	for _, flag := range []string{"--debug-file", "--log-file"} {
		if path := flagValue(args, flag); path != "" {
			if err := os.WriteFile(path, []byte("native diagnostic synthetic-private-token\n"), 0o600); err != nil {
				panic(err)
			}
		}
	}
	fmt.Fprintln(os.Stderr, "diagnostic synthetic-private-token")
}

func refreshCredential(token string) {
	for home, name := range map[string]string{"CODEX_HOME": "auth.json", "CLAUDE_CONFIG_DIR": ".credentials.json", "GROK_AUTH_PATH": "", "XDG_CONFIG_HOME": "muse/auth.json", "JETSKI_APP_DATA_DIR": "antigravity-oauth-token"} {
		if root := os.Getenv(home); root != "" {
			if err := os.WriteFile(filepath.Join(root, name), []byte(`{"access_token":"`+token+`"}`), 0o600); err != nil {
				panic(err)
			}
		}
	}
}

func writeSuccess() {
	writeBody("native review")
}

func writeBody(body string) {
	args := os.Args[1:]
	switch {
	case contains(args, "--provider") && flagValue(args, "--provider") == "meta":
		fmt.Println(`{"schema_version":1,"payload_type":"run.lifecycle.started","payload":{"run_stream":{"id":"fixture-main"}}}`)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "payload_type": "run.terminal.completed", "payload": map[string]any{"run_stream": map[string]string{"id": "fixture-main"}, "terminal": "completed", "text": body}})
	case contains(args, "review") && contains(args, "exec"):
		path := flagValue(args, "--output-last-message")
		if path == "" {
			os.Exit(2)
		}
		_ = os.WriteFile(path, []byte(body+"\n"), 0o600)
	case contains(args, "--output-format") && contains(args, "stream-json") && !contains(args, "--safe-mode"):
		fmt.Println(`{"event":"init"}`)
		encoded, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]string{"status": "SUCCESS", "response": body}})
		fmt.Println(string(encoded))
	case contains(args, "--single"):
		if os.Getenv("REVIEW_FAKE_BEHAVIOR") == "chatter" {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"type": "text", "data": body})
			fmt.Println(`{"type":"usage","usage":{}}`)
			fmt.Println(`{"type":"end","stopReason":"end_turn"}`)
			return
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{
			"stopReason": "end_turn",
			"text":       body,
		})
	default:
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"type":     "result",
			"subtype":  "success",
			"is_error": false,
			"result":   body,
		})
	}
}

func writeCredential() {
	if flagValue(os.Args[1:], "--provider") == "meta" {
		writeBody("token sk-ant-api03-" + strings.Repeat("A", 24))
		return
	}
	secret := "sk-ant-api03-" + strings.Repeat("A", 24)
	args := os.Args[1:]
	switch {
	case contains(args, "review") && contains(args, "exec"):
		path := flagValue(args, "--output-last-message")
		_ = os.WriteFile(path, []byte("token "+secret+"\n"), 0o600)
	case contains(args, "stream-json") && !contains(args, "--safe-mode"):
		fmt.Println(`{"event":"result","result":{"status":"SUCCESS","response":"token ` + secret + `"}}`)
	case contains(args, "--single"):
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"stopReason": "end_turn", "text": "token " + secret})
	default:
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"type": "result", "subtype": "success", "is_error": false, "result": "token " + secret,
		})
	}
}

func hangDescendant() {
	cmd := exec.Command(os.Args[0], "--child")
	cmd.Env = append(os.Environ(), "REVIEW_FAKE_BEHAVIOR=child-hold", "REVIEW_FAKE_CHILD=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: false}
	if err := cmd.Start(); err != nil {
		os.Exit(2)
	}
	_ = cmd.Wait()
}

func exitHoldingStdout() {
	cmd := exec.Command(os.Args[0], "--child")
	cmd.Env = append(os.Environ(), "REVIEW_FAKE_BEHAVIOR=child-hold", "REVIEW_FAKE_CHILD=1")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: false}
	if err := cmd.Start(); err != nil {
		os.Exit(2)
	}
	if pidFile := os.Getenv("REVIEW_FAKE_CHILD_PID"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", cmd.Process.Pid)), 0o600)
	}
	fmt.Println("native review")
}

func holdChild() {
	signal.Ignore(syscall.SIGTERM)
	ready := os.Getenv("REVIEW_FAKE_READY")
	pidFile := os.Getenv("REVIEW_FAKE_CHILD_PID")
	if pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", os.Getpid())), 0o600)
	}
	if ready != "" {
		_ = os.WriteFile(ready, []byte("ready"), 0o600)
	}
	time.Sleep(30 * time.Second)
}

func contains(args []string, item string) bool {
	for _, arg := range args {
		if arg == item {
			return true
		}
	}
	return false
}

func flagValue(args []string, name string) string {
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(arg, name+"=") {
			return strings.TrimPrefix(arg, name+"=")
		}
	}
	return ""
}
