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
		"--print", "/review " + (reviewsettings.Selection{ReviewIntensity: req.ReviewIntensity}).EffectiveReviewIntensity() + " " + req.BaseCommit + "..." + req.HeadCommit + " " + reviewInstruction(req),
		"--output-format", "stream-json", "--verbose", "--include-partial-messages", "--forward-subagent-text",
		"--debug-file", diagnosticPath,
		"--dangerously-skip-permissions",
		"--permission-prompts", "none",
		"--no-session-persistence",
		"--model", req.Model,
		"--effort", req.Reasoning,
		"--safe-mode",
		"--mcp-config", `{"mcpServers":{}}`,
		"--strict-mcp-config",
	}
	args = append(args, addDirArgs(req.ContextPath)...)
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
		Path:            binary,
		Args:            args,
		Dir:             req.CheckoutPath,
		ExtraEnv:        extra,
		Credential:      r.Credential,
		DiagnosticFiles: []string{diagnosticPath},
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
	var terminal []byte
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var envelope struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &envelope) != nil {
			return nil, classified(Claude, "extract", InvalidOutput, "invalid native stream event")
		}
		if envelope.Type == "result" {
			if terminal != nil {
				return nil, classified(Claude, "extract", InvalidOutput, "multiple native result events")
			}
			terminal = line
		}
	}
	if terminal == nil {
		if len(bytes.TrimSpace(stdout)) == 0 {
			return nil, classified(Claude, "extract", InvalidOutput, "native output is empty")
		}
		return nil, classified(Claude, "extract", InvalidOutput, "native terminal event missing; consult execution evidence")
	}
	return extractClaudeResult(terminal)
}

func extractClaudeResult(stdout []byte) ([]byte, error) {
	if len(bytesTrimSpace(stdout)) == 0 {
		return nil, classified(Claude, "extract", InvalidOutput, "native output is empty")
	}
	var payload map[string]any
	if err := decodeExactlyOneJSON(Claude, "extract", stdout, &payload); err != nil {
		return nil, err
	}
	if jsonString(payload["type"]) != "result" || jsonString(payload["subtype"]) != "success" {
		return nil, classified(Claude, "extract", InvalidOutput, "review envelope is not a successful result")
	}
	if flag, ok := payload["is_error"].(bool); ok && flag {
		return nil, classified(Claude, "extract", InvalidOutput, "review envelope is an error result")
	}
	text := jsonString(payload["result"])
	if strings.TrimSpace(text) == "" {
		return nil, classified(Claude, "extract", InvalidOutput, "review envelope result is empty")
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
