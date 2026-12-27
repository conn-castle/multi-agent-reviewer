package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// GrokReviewer invokes `grok --single` and extracts the successful JSON text.
type GrokReviewer struct {
	Config
}

func (r GrokReviewer) Review(ctx context.Context, req ReviewRequest) error {
	const provider = Grok
	if err := validateRequest(provider, req); err != nil {
		return err
	}
	binary, err := r.resolvedBinary(provider, "grok", "/opt/providers/grok/grok")
	if err != nil {
		return err
	}
	inv, err := openInvocation(provider, r.Config)
	if err != nil {
		return err
	}
	runtime := inv.projectedRuntime
	// Grok's embedded Git library ignores the command-scoped safe.directory
	// environment and GIT_CONFIG_GLOBAL. Its normal private home config is read
	// by both native discovery and CLI Git, without changing checkout ownership.
	const gitSetupFailure = "MAR could not prepare Git settings for Grok; check the task's disk space and permissions"
	gitConfig := filepath.Join(runtime.Home, ".gitconfig")
	configure := exec.CommandContext(ctx, "git", "config", "--file", gitConfig, "safe.directory", req.CheckoutPath)
	configure.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
	if err := configure.Run(); err != nil {
		return inv.finish(classified(provider, "runtime", LaunchFailed, gitSetupFailure))
	}
	if err := os.Chmod(gitConfig, 0600); err != nil {
		return inv.finish(classified(provider, "runtime", LaunchFailed, gitSetupFailure))
	}
	if err := applyCredential(gitConfig, r.Credential); err != nil {
		return inv.finish(classified(provider, "runtime", LaunchFailed, gitSetupFailure))
	}
	diagnosticPath := filepath.Join(runtime.Work, "native-debug.log")
	// Grok's internal Linux sandbox requires namespace privileges intentionally
	// absent from the provider container. The hardened container is the sandbox:
	// it has a read-only root, dropped capabilities, explicit mounts, and a
	// trusted-host checkout-integrity check after the process exits.
	spec := ProcessSpec{
		Path: binary,
		Args: []string{
			"--debug-file", diagnosticPath,
			"--single", reviewInstruction(req),
			"--output-format", "streaming-json",
			"--model", req.Model,
			"--reasoning-effort", req.Reasoning,
			"--permission-mode", "bypassPermissions",
			"--always-approve",
		},
		Dir: req.CheckoutPath,
		ExtraEnv: append([]EnvAssignment{
			{Name: "HOME", Value: runtime.Home},
			{Name: "GROK_HOME", Value: runtime.Auth},
			{Name: "GROK_AUTH_PATH", Value: filepath.Join(inv.durable, "auth.json")},
			{Name: "GROK_DISABLE_API_KEY_AUTH", Value: "true"},
			{Name: "GROK_DISABLE_AUTOUPDATER", Value: "true"},
			{Name: "GROK_FOLDER_TRUST", Value: "1"},
			{Name: "GROK_MEMORY", Value: "0"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential:        r.Credential,
		DiagnosticSources: []DiagnosticSource{fixedDiagnostic(diagnosticPath)},
	}
	result, runErr := r.runner().Run(ctx, spec)
	usageLimit := grokUsageCode(result.Stdout)
	if err := classifyNativeFailure(provider, "single", result, runErr); err != nil {
		if usageLimit && Classify(err) == NativeFailed {
			if typed, ok := err.(*Error); ok {
				typed.Classification = UsageLimit
				typed.Message = "subscription usage limit was reached"
				typed.Reason = "native_usage_limit"
			}
		}
		result.zero()
		return inv.finish(err)
	}
	body, err := extractGrokStream(result.Stdout)
	result.zero()
	if err != nil {
		return inv.finish(err)
	}
	_, err = r.Config.writeOutput(provider, req.OutputPath, body)
	return inv.finish(err)
}

func extractGrokStream(stdout []byte) ([]byte, error) {
	if grokUsageCode(stdout) {
		return nil, classifiedReason(Grok, "native_result", UsageLimit, "subscription usage limit was reached", "native_usage_limit")
	}
	if len(bytes.TrimSpace(stdout)) == 0 {
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok returned no output; check the saved provider output for this run", "stream_empty")
	}
	var final map[string]any
	var text strings.Builder
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event map[string]any
		if json.Unmarshal(line, &event) != nil {
			return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok returned output that MAR could not read", "stream_event_invalid")
		}
		_, terminal := event["stopReason"]
		if final != nil && !terminal {
			return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok kept sending output after its final result", "event_after_terminal")
		}
		if terminal {
			if final != nil {
				return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok returned more than one final result", "terminal_duplicate")
			}
			final = event
		}
		switch jsonString(event["type"]) {
		case "tool_call", "tool_call_update":
			// Text before tool activity is an intermediate assistant response.
			// Streaming end events may omit text; retain only the final response.
			text.Reset()
		case "text":
			text.WriteString(jsonString(event["data"]))
		}
	}
	if final == nil {
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok stopped before returning a final result; check the saved provider output for this run", "terminal_missing")
	}
	if jsonString(final["type"]) == "error" {
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok returned an error instead of a review; check the saved provider output for this run", "terminal_error")
	}
	switch jsonString(final["stopReason"]) {
	case "end_turn":
	case "":
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok did not say whether it finished the review", "stop_reason_missing")
	case "max_tokens":
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok reached its output limit before finishing the review (max_tokens)", "stop_max_tokens")
	case "max_turn_requests":
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok reached its step limit before finishing the review (max_turn_requests)", "stop_max_turn_requests")
	case "refusal":
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok declined to complete the review (refusal)", "stop_refusal")
	case "cancelled":
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok cancelled the review before finishing", "stop_cancelled")
	default:
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok stopped before finishing the review for a reason MAR does not recognize; check the saved provider output for this run", "stop_reason_unrecognized")
	}
	body := text.String()
	if value, present := final["text"]; present {
		body = jsonString(value)
	}
	if strings.TrimSpace(body) == "" {
		return nil, classifiedReason(Grok, "native_result", InvalidOutput, "Grok returned an empty review", "terminal_text_empty")
	}
	return []byte(body), nil
}

// The upstream free-usage code is recognized only in a native error event;
// review text with the same words remains ordinary review text.
func grokUsageCode(stdout []byte) bool {
	const code = "subscription:free-usage-exhausted"
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		var event map[string]json.RawMessage
		if json.Unmarshal(line, &event) != nil || jsonRawString(event["type"]) != "error" {
			continue
		}
		if jsonRawString(event["code"]) == code || strings.Contains(jsonRawString(event["message"]), code) {
			return true
		}
		for _, field := range []string{"error", "data"} {
			var nested map[string]json.RawMessage
			if json.Unmarshal(event[field], &nested) == nil && jsonRawString(nested["code"]) == code {
				return true
			}
		}
	}
	return false
}
