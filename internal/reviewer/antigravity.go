package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// AntigravityReviewer invokes `agy --print` and extracts the successful
// terminal stream-json result event.
type AntigravityReviewer struct {
	Config
}

func (r AntigravityReviewer) Review(ctx context.Context, req ReviewRequest) error {
	const provider = Antigravity
	if err := validateRequest(provider, req); err != nil {
		return err
	}
	binary, err := r.resolvedBinary(provider, "agy", "/opt/providers/antigravity/agy")
	if err != nil {
		return err
	}
	inv, err := openInvocation(provider, r.Config)
	if err != nil {
		return err
	}
	runtime := inv.projectedRuntime
	diagnosticPath := filepath.Join(runtime.Work, "native-debug.log")
	// Native CLI reads $HOME/.gemini/{antigravity-cli,config}. The workspace
	// auth dir uses that same layout under .agy. In containers, 1.1.25 uses
	// file-backed antigravity-oauth-token instead of Secret Service.
	geminiHome := filepath.Join(runtime.Home, ".gemini")
	_ = os.RemoveAll(geminiHome)
	if err := os.Symlink(runtime.Auth, geminiHome); err != nil {
		return inv.finish(classified(provider, "runtime", LaunchFailed, "could not project Antigravity home state"))
	}
	appData := runtime.Auth
	if nested := filepath.Join(runtime.Auth, "antigravity-cli"); isDir(nested) {
		appData = nested
	}
	// --mode plan has no effect while slash-command expansion is disabled.
	// Disposable containers plus mutation detection cover residual writes.
	args := []string{
		"--log-file", diagnosticPath,
		"--print", reviewInstruction(req),
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
	}
	args = append(args, addDirArgs(req.ContextPath)...)
	args = append(args,
		"--model", req.Model,
		"--effort", req.Reasoning,
		"--print-timeout", formatPrintTimeout(printTimeoutFor(ctx)),
	)
	spec := ProcessSpec{
		Path: binary,
		Args: args,
		Dir:  req.CheckoutPath,
		ExtraEnv: append([]EnvAssignment{
			{Name: "HOME", Value: runtime.Home},
			{Name: "JETSKI_APP_DATA_DIR", Value: appData},
			{Name: "TERM", Value: "dumb"},
			{Name: "NO_COLOR", Value: "1"},
			{Name: "AGY_CLI_DISABLE_AUTO_UPDATE", Value: "true"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential:      r.Credential,
		DiagnosticFiles: []string{diagnosticPath},
	}
	result, runErr := r.runner().Run(ctx, spec)
	if err := classifyNativeFailure(provider, "print", result, runErr); err != nil {
		result.zero()
		return inv.finish(err)
	}
	body, err := extractAntigravityResult(result.Stdout)
	result.zero()
	if err != nil {
		return inv.finish(err)
	}
	_, err = r.Config.writeOutput(provider, req.OutputPath, body)
	return inv.finish(err)
}

func printTimeoutFor(ctx context.Context) time.Duration {
	if ctx == nil {
		return DefaultTimeout
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return DefaultTimeout
	}
	remaining := time.Until(deadline) - 2*time.Second
	if remaining < time.Second {
		return time.Second
	}
	return remaining
}

func formatPrintTimeout(d time.Duration) string {
	seconds := int(d / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("%ds", seconds)
}

func extractAntigravityResult(stdout []byte) ([]byte, error) {
	lines := bytes.Split(stdout, []byte("\n"))
	var body []byte
	results := 0
	for _, line := range lines {
		line = bytes.TrimSpace(bytes.TrimSuffix(line, []byte{'\r'}))
		if len(line) == 0 {
			continue
		}
		if !utf8.Valid(line) || line[0] != '{' {
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(line, &payload); err != nil {
			return nil, classified(Antigravity, "extract", InvalidOutput, "stream line is not a JSON object")
		}
		kind := jsonRawString(payload["event"])
		if kind == "" {
			kind = jsonRawString(payload["type"])
		}
		if kind != "result" {
			if kind == "error" {
				return nil, classified(Antigravity, "extract", NativeFailed, "native stream reported an error event")
			}
			continue
		}
		results++
		var result map[string]json.RawMessage
		if err := json.Unmarshal(payload["result"], &result); err != nil {
			return nil, classified(Antigravity, "extract", InvalidOutput, "result event is invalid")
		}
		if jsonRawString(result["status"]) != "SUCCESS" {
			return nil, classified(Antigravity, "extract", InvalidOutput, "result status is not SUCCESS")
		}
		text := jsonRawString(result["response"])
		if strings.TrimSpace(text) == "" {
			return nil, classified(Antigravity, "extract", InvalidOutput, "successful result response is empty")
		}
		body = []byte(text)
	}
	if results == 0 {
		if len(bytes.TrimSpace(stdout)) == 0 {
			return nil, classified(Antigravity, "extract", InvalidOutput, "native output is empty; consult execution evidence")
		}
		return nil, classified(Antigravity, "extract", InvalidOutput, "missing result event")
	}
	if results != 1 {
		return nil, classified(Antigravity, "extract", InvalidOutput, "multiple result events")
	}
	return body, nil
}

const antigravityOAuthTokenName = "antigravity-oauth-token"

func installAntigravitySecret(authDest string, credential *syscall.Credential) error {
	if HasRequiredCredentials(Antigravity, authDest) {
		return nil
	}
	src := os.Getenv("ANTIGRAVITY_SECRET_FILE")
	if src == "" {
		src = "/antigravity-secret"
	}
	info, err := os.Lstat(src)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	body, err := readConfinedFile(src)
	if err != nil {
		return err
	}
	defer zero(body)
	return writeConfinedFile(authDest, antigravityOAuthTokenName, body, credential)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func jsonRawString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ""
	}
	return text
}
