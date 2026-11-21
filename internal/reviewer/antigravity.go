package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
	bounded, cancel := context.WithTimeout(ctx, DefaultTimeout)
	ctx = logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
	defer cancel()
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
	capture := startEvidence(ctx, r.Evidence)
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
	appData, err := projectAntigravityHome(runtime, r.Credential)
	if err != nil {
		return inv.finish(err)
	}
	diagnosticPath := filepath.Join(runtime.Work, "native-debug.log")
	args := []string{
		"--log-file", diagnosticPath,
		"--print", reviewInstruction(req),
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--model", req.Model,
		"--print-timeout", formatPrintTimeout(printTimeoutFor(ctx)),
	}
	if reviewsettings.AntigravityModelEffort(req.Model) == "" {
		args = append(args, "--effort", req.Reasoning)
	}
	spec := ProcessSpec{
		antigravityStallTimeout: 2 * time.Minute,
		Path:                    binary,
		Args:                    args,
		Dir:                     req.CheckoutPath,
		ExtraEnv: append([]EnvAssignment{
			{Name: "GOTRACEBACK", Value: "all"},
			{Name: "HOME", Value: runtime.Home},
			{Name: "JETSKI_APP_DATA_DIR", Value: appData},
			{Name: "TERM", Value: "dumb"},
			{Name: "NO_COLOR", Value: "1"},
			{Name: "AGY_CLI_DISABLE_AUTO_UPDATE", Value: "true"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential:        r.Credential,
		DiagnosticSources: []DiagnosticSource{fixedDiagnostic(diagnosticPath)},
		capture:           capture,
	}
	first := r.runAntigravity(ctx, spec, 1, "", capture, &overall)
	if first.err == nil || !first.resumable {
		return inv.finish(r.publishAntigravity(req, first))
	}
	zero(first.body)
	if err := waitAntigravityContinuation(ctx, req); err != nil {
		return inv.finish(err)
	}
	// Preserve the entire native invocation except its neutral next turn,
	// exact conversation, remaining timeout and invocation-local log path.
	diagnosticPath = filepath.Join(runtime.Work, "native-debug-continuation.log")
	spec.Args = antigravityContinuationArgs(ctx, args, diagnosticPath, first.session)
	spec.DiagnosticSources = []DiagnosticSource{fixedDiagnostic(diagnosticPath)}
	return inv.finish(r.publishAntigravity(req, r.runAntigravity(ctx, spec, 2, first.session, capture, &overall)))
}

// projectAntigravityHome exposes either shared credential layout at the native
// $HOME/.gemini/antigravity-cli path without creating another durable profile.
func projectAntigravityHome(runtime projectedRuntime, cred *syscall.Credential) (string, error) {
	geminiHome := filepath.Join(runtime.Home, ".gemini")
	_ = os.RemoveAll(geminiHome)
	if antigravityProfileRel(runtime.Auth) == "" {
		if err := os.Mkdir(geminiHome, credentialDirMode); err != nil {
			return "", classified(Antigravity, "runtime", LaunchFailed, "could not create Antigravity home state")
		}
		if err := applyCredential(geminiHome, cred); err != nil {
			return "", classified(Antigravity, "runtime", LaunchFailed, "could not hand off Antigravity home state")
		}
		if err := os.Symlink(runtime.Auth, filepath.Join(geminiHome, "antigravity-cli")); err != nil {
			return "", classified(Antigravity, "runtime", LaunchFailed, "could not project Antigravity home state")
		}
		return runtime.Auth, nil
	}
	if err := os.Symlink(runtime.Auth, geminiHome); err != nil {
		return "", classified(Antigravity, "runtime", LaunchFailed, "could not project Antigravity home state")
	}
	return filepath.Join(runtime.Auth, antigravityProfileRel(runtime.Auth)), nil
}

// antigravityProfileRel preserves the native profile when its directory exists.
func antigravityProfileRel(auth string) string {
	if isDir(filepath.Join(auth, "antigravity-cli")) {
		return "antigravity-cli"
	}
	return ""
}

// antigravityRun is one classified native invocation. Its captured streams are
// already zeroed; body must be published or zeroed by the caller.
type antigravityRun struct {
	body    []byte
	err     error
	session string
	// resumable reports a cleanly exited first invocation, before its context
	// ended, whose identified conversation declared a stream interruption.
	resumable bool
}

func (r AntigravityReviewer) runAntigravity(ctx context.Context, spec ProcessSpec, number int, conversation string, capture *evidenceCapture, overall *ProcessResult) antigravityRun {
	if capture != nil {
		capture.mu.Lock()
		capture.invocation = number
		capture.mu.Unlock()
	}
	result, runErr := r.runner().Run(ctx, spec)
	if number == 1 {
		overall.StartedAt = result.StartedAt
	}
	if !result.ExitedAt.IsZero() {
		overall.ExitedAt, overall.ExitCode, overall.Signal = result.ExitedAt, result.ExitCode, result.Signal
	}
	session, status, nativeError := antigravitySession(result.Stdout)
	// A contradictory diagnostic is not evidence of a transient failure.
	_, _, authFailure := classifyProcessFailure(Antigravity, ProcessResult{Stderr: result.Stderr})
	diagnostic := strings.ToLower(string(result.Stderr))
	terminalDiagnostic := authFailure || strings.Contains(diagnostic, "permission denied") ||
		strings.Contains(diagnostic, "invalid model") || strings.Contains(diagnostic, "unknown model")
	run := antigravityRun{session: session}
	run.body, run.err = classifyAntigravityRun(ctx, result, runErr, number, conversation, session)
	recordAntigravityInvocation(capture, number, result, status, session, run.err)
	result.zero()
	run.resumable = number == 1 && runErr == nil && result.ExitCode == 0 && result.Signal == "" && ctx.Err() == nil &&
		!terminalDiagnostic && session != "" && status == "ERROR" && nativeError == antigravityStreamInterrupted
	return run
}

// classifyAntigravityRun returns the extracted review or the invocation's
// classified failure. It reads the captured streams before classification
// zeroes them.
func classifyAntigravityRun(ctx context.Context, result ProcessResult, runErr error, number int, conversation, session string) ([]byte, error) {
	const provider = Antigravity
	// Some CLI versions exit nonzero after a terminal model API failure;
	// its declared ERROR result still explains that exit.
	var exitResult error
	if result.ExitCode != 0 && result.Signal == "" {
		var unused []byte
		unused, exitResult = extractAntigravityResult(result.Stdout)
		zero(unused)
	}
	err := classifyNativeFailure(provider, "print", result, runErr)
	var exited, exitFailure *Error
	if errors.As(exitResult, &exited) && exited.Classification == NativeFailed && errors.As(err, &exitFailure) && exitFailure.Reason == "native_exit_nonzero" {
		exited.ExitCode = exitFailure.ExitCode
		err = exited
	}
	var body []byte
	if err == nil {
		body, err = extractAntigravityResult(result.Stdout)
	}
	if err == nil && number == 2 && (session == "" || session != conversation) {
		err = classifiedReason(provider, "native_result", InvalidOutput, "continuation did not confirm the original conversation", "continuation_identity_mismatch")
	}
	if ctx.Err() != nil {
		err = classifyRunError(provider, "print", ctx.Err())
	}
	// A continuation reuses the original phases; the invocation number
	// tells its failure apart from the first invocation's.
	var failed *Error
	if errors.As(err, &failed) {
		failed.Invocation = number
	}
	return body, err
}

func recordAntigravityInvocation(capture *evidenceCapture, number int, result ProcessResult, status, session string, err error) {
	if capture == nil {
		return
	}
	invocation := EvidenceInvocation{
		Number: number, ExitCode: result.ExitCode, Signal: result.Signal,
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

// publishAntigravity writes a successful invocation's review and zeroes any
// body left by a failed one.
func (r AntigravityReviewer) publishAntigravity(req ReviewRequest, run antigravityRun) error {
	if run.err != nil {
		zero(run.body)
		return run.err
	}
	_, err := r.Config.writeOutput(Antigravity, req.OutputPath, run.body)
	return err
}

// antigravityContinuationArgs copies the original arguments with a neutral
// next turn, the remaining timeout, a continuation-local log path and the
// exact conversation to resume.
func antigravityContinuationArgs(ctx context.Context, original []string, diagnosticPath, conversation string) []string {
	args := append([]string(nil), original...)
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--print":
			args[i+1] = "Please continue the task you were working on."
		case "--log-file":
			args[i+1] = diagnosticPath
		case "--print-timeout":
			args[i+1] = formatPrintTimeout(printTimeoutFor(ctx))
		}
	}
	return append(args, "--conversation", conversation)
}

const antigravityStreamInterrupted = "The stream was interrupted. Please continue the task you were working on."

// antigravityAPIError matches the terminal result error the native CLI
// declares for a failed model API request, for example
// "API error (attempt 1): UNAVAILABLE (code 503): Deadline expired before
// operation could complete." Only an allowlisted canonical status, its numeric
// code and a recognized detail are republished; other native text stays private.
var antigravityAPIError = regexp.MustCompile(`^API error \(attempt [0-9]{1,3}\): ([A-Z_]{1,32}) \(code ([0-9]{3})\): (.{0,512})$`)

var antigravityAPIStatus = map[string]string{
	"UNAVAILABLE":        "upstream model service unavailable",
	"DEADLINE_EXCEEDED":  "upstream model request deadline exceeded",
	"RESOURCE_EXHAUSTED": "upstream model capacity or rate limit exhausted",
	"INTERNAL":           "upstream model service internal error",
}

var antigravityAPIDetail = map[string]string{
	"Deadline expired before operation could complete.": "request deadline expired",
}

// antigravityResultError describes a declared ERROR result. The
// classification stays native_failed: a clearer description never changes
// recovery eligibility.
func antigravityResultError(nativeError string) error {
	if nativeError == antigravityStreamInterrupted {
		return classifiedReason(Antigravity, "native_result", NativeFailed, antigravityStreamInterrupted, "native_stream_interrupted")
	}
	match := antigravityAPIError.FindStringSubmatch(nativeError)
	if match == nil || antigravityAPIStatus[match[1]] == "" {
		return classifiedReason(Antigravity, "native_result", NativeFailed, "native result reported ERROR; consult retained execution evidence", "native_error_result")
	}
	message := fmt.Sprintf("%s (%s, code %s)", antigravityAPIStatus[match[1]], match[1], match[2])
	if detail := antigravityAPIDetail[match[3]]; detail != "" {
		message += "; " + detail
	}
	return classifiedReason(Antigravity, "native_result", NativeFailed, message, "native_api_error")
}

func waitAntigravityContinuation(ctx context.Context, req ReviewRequest) error {
	// Reserve the same two-second termination margin used by --print-timeout,
	// at least one second of native execution, and a one-second bounded wait.
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < 4*time.Second {
		return classifiedReason(Antigravity, "continue", TimedOut, "stream interrupted; insufficient original deadline remains for continuation", "continuation_deadline_insufficient")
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
		return classifiedReason(Antigravity, "continue", InvalidOutput, "stream interrupted; reviewed checkout changed before continuation", "continuation_checkout_changed")
	}
	if time.Until(deadline) < 3*time.Second {
		return classifiedReason(Antigravity, "continue", TimedOut, "stream interrupted; insufficient original deadline remains for continuation", "continuation_deadline_insufficient")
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
			return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "stream line is not a JSON object", "stream_event_invalid")
		}
		kind := jsonRawString(payload["event"])
		if kind == "" {
			kind = jsonRawString(payload["type"])
		}
		if kind != "result" {
			if kind == "error" {
				return nil, classifiedReason(Antigravity, "native_result", NativeFailed, "native stream reported an error event", "native_stream_error_event")
			}
			continue
		}
		results++
		result, ok := antigravityObject(payload["result"])
		if !ok {
			return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "result event is invalid", "result_event_invalid")
		}
		if jsonRawString(result["status"]) != "SUCCESS" {
			if jsonRawString(result["status"]) == "ERROR" {
				return nil, antigravityResultError(jsonRawString(result["error"]))
			}
			return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "result status is not SUCCESS", "result_status_invalid")
		}
		text := jsonRawString(result["response"])
		if strings.TrimSpace(text) == "" {
			return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "successful result response is empty", "result_response_empty")
		}
		body = []byte(text)
	}
	if results == 0 {
		if len(bytes.TrimSpace(stdout)) == 0 {
			return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "native output is empty; consult execution evidence", "stream_empty")
		}
		return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "missing result event", "result_missing")
	}
	if results != 1 {
		return nil, classifiedReason(Antigravity, "native_result", InvalidOutput, "multiple result events", "result_duplicate")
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
	return writeConfinedFile(authDest, filepath.Join(antigravityProfileRel(authDest), antigravityOAuthTokenName), body, credential)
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
