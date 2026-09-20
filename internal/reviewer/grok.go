package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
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
			{Name: "GROK_MEMORY", Value: "0"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential:      r.Credential,
		DiagnosticFiles: []string{diagnosticPath},
	}
	result, runErr := r.runner().Run(ctx, spec)
	if err := classifyNativeFailure(provider, "single", result, runErr); err != nil {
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
	if len(bytes.TrimSpace(stdout)) == 0 {
		return nil, classified(Grok, "extract", InvalidOutput, "native output is empty; consult execution evidence")
	}
	var final map[string]any
	var text strings.Builder
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event map[string]any
		if json.Unmarshal(line, &event) != nil {
			return nil, classified(Grok, "extract", InvalidOutput, "invalid native stream event")
		}
		_, terminal := event["stopReason"]
		if final != nil && !terminal {
			return nil, classified(Grok, "extract", InvalidOutput, "native stream event after terminal result")
		}
		if terminal {
			if final != nil {
				return nil, classified(Grok, "extract", InvalidOutput, "multiple native terminal events")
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
		return nil, classified(Grok, "extract", InvalidOutput, "native terminal event missing; consult execution evidence")
	}
	if jsonString(final["type"]) == "error" {
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope is an error result")
	}
	switch jsonString(final["stopReason"]) {
	case "end_turn":
	case "":
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope is missing stopReason")
	case "max_tokens":
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope stopped at max_tokens")
	case "max_turn_requests":
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope stopped at max_turn_requests")
	case "refusal":
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope stopped at refusal")
	case "cancelled":
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope stopped at cancelled")
	default:
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope has an unrecognized incomplete stopReason")
	}
	body := text.String()
	if value, present := final["text"]; present {
		body = jsonString(value)
	}
	if strings.TrimSpace(body) == "" {
		return nil, classified(Grok, "extract", InvalidOutput, "review envelope text is empty")
	}
	return []byte(body), nil
}
