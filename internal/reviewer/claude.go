package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// ClaudeReviewer invokes native `/review` and extracts a successful JSON result.
type ClaudeReviewer struct {
	Config
}

func (r ClaudeReviewer) Review(ctx context.Context, req ReviewRequest) error {
	const provider = Claude
	if err := validateRequest(provider, req); err != nil {
		return err
	}
	binary, err := r.resolvedBinary(provider, "claude", "/opt/providers/claude/claude")
	if err != nil {
		return err
	}
	inv, err := openInvocation(provider, r.Config)
	if err != nil {
		return err
	}
	runtime := inv.projectedRuntime
	diagnosticPath := filepath.Join(runtime.Work, "native-debug.log")
	args := []string{
		"--print", "/review " + (reviewsettings.Selection{ReviewIntensity: req.ReviewIntensity}).EffectiveReviewIntensity() + " " + req.BaseCommit + "..." + req.HeadCommit,
		"--output-format", "stream-json", "--verbose", "--include-partial-messages", "--forward-subagent-text",
		"--debug-file", diagnosticPath,
		"--dangerously-skip-permissions",
		"--permission-prompts", "none",
		"--no-session-persistence",
		"--model", req.Model,
		"--effort", req.Reasoning,
		"--safe-mode",
		"--setting-sources", "",
		"--mcp-config", `{"mcpServers":{}}`,
		"--strict-mcp-config",
	}
	extra := append([]EnvAssignment{
		{Name: "HOME", Value: runtime.Home},
		{Name: "CLAUDE_CONFIG_DIR", Value: runtime.Auth},
		{Name: "DISABLE_AUTOUPDATER", Value: "1"},
		{Name: "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", Value: "1"},
	}, gitSafeEnv(req.CheckoutPath)...)
	if r.ClaudeOAuthToken != "" {
		extra = append(extra, EnvAssignment{Name: "CLAUDE_CODE_OAUTH_TOKEN", Value: r.ClaudeOAuthToken})
	}
	spec := ProcessSpec{
		Path:              binary,
		Args:              args,
		Dir:               req.CheckoutPath,
		ExtraEnv:          extra,
		Credential:        r.Credential,
		DiagnosticSources: []DiagnosticSource{fixedDiagnostic(diagnosticPath)},
	}
	result, runErr := r.runner().Run(ctx, spec)
	if err := classifyNativeFailure(provider, "print-review", result, runErr); err != nil {
		result.zero()
		return inv.finish(err)
	}
	body, err := extractClaudeStream(result.Stdout)
	result.zero()
	if err != nil {
		return inv.finish(err)
	}
	_, err = r.Config.writeOutput(provider, req.OutputPath, body)
	return inv.finish(err)
}

func extractClaudeStream(stdout []byte) ([]byte, error) {
	var terminal map[string]any
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var envelope map[string]any
		if json.Unmarshal(line, &envelope) != nil {
			return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned output that MAR could not read", "stream_event_invalid")
		}
		if kind := envelope["type"]; kind != nil {
			if _, ok := kind.(string); !ok {
				return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned output that MAR could not read", "stream_event_invalid")
			}
		}
		if jsonString(envelope["type"]) == "result" {
			if terminal != nil {
				return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned more than one final result", "terminal_duplicate")
			}
			terminal = envelope
		}
	}
	if terminal == nil {
		if len(bytes.TrimSpace(stdout)) == 0 {
			return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned no output", "stream_empty")
		}
		return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude stopped before returning a final result; check the saved provider output for this run", "terminal_missing")
	}
	if jsonString(terminal["subtype"]) != "success" {
		return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude did not finish the review; check the saved provider output for this run", "terminal_unsuccessful")
	}
	if flag, ok := terminal["is_error"].(bool); ok && flag {
		return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned an error instead of a review; check the saved provider output for this run", "terminal_error")
	}
	text := jsonString(terminal["result"])
	if strings.TrimSpace(text) == "" {
		return nil, classifiedReason(Claude, "native_result", InvalidOutput, "Claude returned an empty review", "terminal_text_empty")
	}
	return []byte(text), nil
}

func jsonString(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return text
}
