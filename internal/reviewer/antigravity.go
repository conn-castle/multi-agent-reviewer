package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

func (r AntigravityReviewer) Review(ctx context.Context, req ReviewRequest) (reviewErr error) {
	const provider = Antigravity
	if ctx == nil {
		return classified(provider, "request", InvalidRequest, "nil context")
	}
	// One original hard limit covers both processes, integrity checks and wait.
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	if err := validateRequest(provider, req); err != nil {
		return err
	}
	contextBody, err := readRegularContext(req.ContextPath)
	if err != nil {
		return classified(provider, "request", InvalidRequest, "review context could not be read")
	}
	contextHash := sha256Hex(contextBody)
	zero(contextBody)
	binary, err := r.resolvedBinary(provider, "agy", "/opt/providers/antigravity/agy")
	if err != nil {
		return err
	}
	inv, err := openInvocation(provider, r.Config)
	if err != nil {
		return err
	}
	capture := startEvidence(r.Evidence)
	var overall ProcessResult
	defer func() {
		captureErr := capture.finish(overall, reviewErr)
		// Match NativeRunner: capture completeness is reported on the evidence
		// reference, independently of a valid native review. A diagnostic write
		// failure must not discard successful output or replace a native error.
		if reviewErr != nil {
			reviewErr = WithSecondary(reviewErr, captureErr)
		}
	}()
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
		capture:         capture,
	}
	conversation := ""
	for attempt := 1; attempt <= 2; attempt++ {
		if capture != nil {
			capture.mu.Lock()
			capture.invocation = attempt
			capture.mu.Unlock()
		}
		result, runErr := r.runner().Run(ctx, spec)
		if attempt == 1 {
			overall.StartedAt = result.StartedAt
		}
		if !result.ExitedAt.IsZero() {
			overall.ExitedAt, overall.ExitCode, overall.Signal = result.ExitedAt, result.ExitCode, result.Signal
		}
		session, status, nativeError := antigravitySession(result.Stdout)
		// A contradictory diagnostic is not evidence of a transient failure.
		_, _, authFailure := classifyProcessFailure(provider, ProcessResult{Stderr: result.Stderr})
		diagnostic := strings.ToLower(string(result.Stderr))
		terminalDiagnostic := authFailure || strings.Contains(diagnostic, "permission denied") ||
			strings.Contains(diagnostic, "invalid model") || strings.Contains(diagnostic, "unknown model")
		err := classifyNativeFailure(provider, "print", result, runErr)
		var body []byte
		if err == nil {
			body, err = extractAntigravityResult(result.Stdout)
		}
		if err == nil && attempt == 2 && (session == "" || session != conversation) {
			err = classified(provider, "extract", InvalidOutput, "continuation did not confirm the original conversation")
		}
		if ctx.Err() != nil {
			err = classifyRunError(provider, "print", ctx.Err())
		}
		if capture != nil {
			invocation := EvidenceInvocation{
				Number: attempt, ExitCode: result.ExitCode, Signal: result.Signal,
				Outcome: string(Classify(err)), NativeStatus: status, ConversationID: session,
			}
			if !result.StartedAt.IsZero() && !result.ExitedAt.IsZero() {
				start, end := result.StartedAt.UTC(), result.ExitedAt.UTC()
				elapsed := end.Sub(start).Milliseconds()
				invocation.Started, invocation.Finished, invocation.ElapsedMS = &start, &end, &elapsed
			}
			capture.mu.Lock()
			capture.index.Invocations = append(capture.index.Invocations, invocation)
			capture.mu.Unlock()
		}
		result.zero()
		if err == nil {
			_, err = r.Config.writeOutput(provider, req.OutputPath, body)
			return inv.finish(err)
		}
		zero(body)
		if attempt != 1 || runErr != nil || result.ExitCode != 0 || result.Signal != "" || ctx.Err() != nil || terminalDiagnostic ||
			session == "" || status != "ERROR" || nativeError != antigravityStreamInterrupted {
			return inv.finish(err)
		}
		if err := waitAntigravityContinuation(ctx, req, contextHash); err != nil {
			return inv.finish(err)
		}
		conversation = session
		// Preserve the entire native invocation except its neutral next turn,
		// exact conversation, remaining timeout and invocation-local log path.
		spec.Args = append([]string(nil), args...)
		diagnosticPath = filepath.Join(runtime.Work, "native-debug-continuation.log")
		for i := 0; i+1 < len(spec.Args); i++ {
			switch spec.Args[i] {
			case "--print":
				spec.Args[i+1] = "Please continue the task you were working on."
			case "--log-file":
				spec.Args[i+1] = diagnosticPath
			case "--print-timeout":
				spec.Args[i+1] = formatPrintTimeout(printTimeoutFor(ctx))
			}
		}
		spec.Args = append(spec.Args, "--conversation", conversation)
		spec.DiagnosticFiles = []string{diagnosticPath}
	}
	panic("unreachable bounded Antigravity invocation loop")
}

const antigravityStreamInterrupted = "The stream was interrupted. Please continue the task you were working on."

func waitAntigravityContinuation(ctx context.Context, req ReviewRequest, contextHash string) error {
	// Reserve the same two-second termination margin used by --print-timeout,
	// at least one second of native execution, and a one-second bounded wait.
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < 4*time.Second {
		return classified(Antigravity, "continue", TimedOut, "stream interrupted; insufficient original deadline remains for continuation")
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return classifyRunError(Antigravity, "continue", ctx.Err())
	case <-timer.C:
	}
	if CheckoutIntegrity(ctx, req.CheckoutPath, req.HeadCommit) != "clean" {
		if ctx.Err() != nil {
			return classifyRunError(Antigravity, "continue", ctx.Err())
		}
		return classified(Antigravity, "continue", InvalidOutput, "stream interrupted; reviewed checkout changed before continuation")
	}
	contextBody, err := readRegularContext(req.ContextPath)
	unchanged := err == nil && sha256Hex(contextBody) == contextHash
	zero(contextBody)
	if !unchanged {
		return classified(Antigravity, "continue", InvalidOutput, "stream interrupted; review context changed before continuation")
	}
	if time.Until(deadline) < 3*time.Second {
		return classified(Antigravity, "continue", TimedOut, "stream interrupted; insufficient original deadline remains for continuation")
	}
	if err := ctx.Err(); err != nil {
		return classifyRunError(Antigravity, "continue", err)
	}
	return nil
}

var antigravityConversationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Only an unambiguous native init/result pair can identify a resumable session.
// This deliberately rejects banners, unrecognized event kinds, corrupt records,
// explicit error events, mismatched identities and anything emitted after the
// terminal result.
func antigravitySession(stdout []byte) (conversation, status, nativeError string) {
	initialized, terminal := false, false
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		payload, ok := antigravityObject(line)
		if !ok || terminal {
			return "", "", ""
		}
		kind := jsonRawString(payload["event"])
		if kind != "init" && kind != "step_update" && kind != "result" {
			return "", "", ""
		}
		if kind == "init" {
			if initialized {
				return "", "", ""
			}
			conversation = jsonRawString(payload["conversation_id"])
			_, validInit := antigravityObject(payload["init"])
			if !validInit || !antigravityConversationID.MatchString(conversation) {
				return "", "", ""
			}
			initialized = true
		}
		if !initialized {
			return "", "", ""
		}
		if raw, present := payload["conversation_id"]; present && jsonRawString(raw) != conversation {
			return "", "", ""
		}
		if kind == "step_update" {
			step, ok := antigravityObject(payload["step_update"])
			if !ok || jsonRawString(step["conversation_id"]) != conversation {
				return "", "", ""
			}
		}
		if kind == "result" {
			result, ok := antigravityObject(payload["result"])
			if !ok || jsonRawString(result["conversation_id"]) != conversation {
				return "", "", ""
			}
			status, nativeError = jsonRawString(result["status"]), jsonRawString(result["error"])
			if status != "ERROR" && status != "SUCCESS" {
				return "", "", ""
			}
			if status == "SUCCESS" && nativeError != "" {
				return "", "", ""
			}
			terminal = true
		}
	}
	if !terminal {
		return "", "", ""
	}
	return conversation, status, nativeError
}

// Reject duplicate envelope keys instead of letting JSON's last value select
// a conversation, event kind or terminal status for recovery.
func antigravityObject(raw []byte) (map[string]json.RawMessage, bool) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	result := map[string]json.RawMessage{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, false
		}
		key, ok := token.(string)
		if !ok || result[key] != nil {
			return nil, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		result[key] = value
	}
	return result, true
}

// readRegularContext opens path without blocking on a FIFO or other non-file
// and reads only after the descriptor is a regular file.
func readRegularContext(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("review context is not a regular file")
	}
	return io.ReadAll(f)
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
		payload, ok := antigravityObject(line)
		if !ok {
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
		result, ok := antigravityObject(payload["result"])
		if !ok {
			return nil, classified(Antigravity, "extract", InvalidOutput, "result event is invalid")
		}
		if jsonRawString(result["status"]) != "SUCCESS" {
			if jsonRawString(result["status"]) == "ERROR" && jsonRawString(result["error"]) == antigravityStreamInterrupted {
				return nil, classified(Antigravity, "extract", NativeFailed, antigravityStreamInterrupted)
			}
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
