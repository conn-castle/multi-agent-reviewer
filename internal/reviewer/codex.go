package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CodexReviewer invokes native `codex exec review` with a last-message file.
type CodexReviewer struct {
	Config
}

func (r CodexReviewer) Review(ctx context.Context, req ReviewRequest) error {
	const provider = Codex
	if err := validateRequest(provider, req); err != nil {
		return err
	}
	binary, err := r.resolvedBinary(provider, "codex", "/opt/providers/codex/codex")
	if err != nil {
		return err
	}
	inv, err := openInvocation(provider, r.Config)
	if err != nil {
		return err
	}
	runtime := inv.projectedRuntime
	nativePath := filepath.Join(runtime.Work, "last-message")
	args := []string{
		"exec",
		"-c", "approval_policy=never",
		"-c", "sandbox_mode=danger-full-access",
		"--ignore-user-config",
		"--ephemeral",
		"--json",
		"--output-last-message", nativePath,
	}
	args = append(args, addDirArgs(req.ContextPath)...)
	args = append(args,
		"-c", "developer_instructions="+tomlQuoted(reviewInstruction(req)),
		"-c", "model_reasoning_effort="+tomlQuoted(req.Reasoning),
		"--model", req.Model,
		"review",
		"--base", req.BaseCommit,
	)
	spec := ProcessSpec{
		Path: binary,
		Args: args,
		Dir:  req.CheckoutPath,
		ExtraEnv: append([]EnvAssignment{
			{Name: "HOME", Value: runtime.Home},
			{Name: "CODEX_HOME", Value: runtime.Auth},
			{Name: "CODEX_DISABLE_AUTO_UPDATE", Value: "1"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential: r.Credential,
	}
	result, runErr := r.runner().Run(ctx, spec)
	if err := classifyNativeFailure(provider, "exec-review", result, runErr); err != nil {
		result.zero()
		return inv.finish(err)
	}
	// Assistant messages may contain findings absent from the last-message
	// file. Preserve them as source text; downstream extraction distinguishes
	// findings from progress prose. Tool output stays in private evidence.
	inspected, readErr := InspectNativeFile(provider, nativePath)
	if readErr != nil {
		result.zero()
		if inspected.CredentialDetected {
			return inv.finish(&Error{Provider: provider, Phase: "output", Classification: CredentialDetected, Message: inspected.Message, DiscardedSHA256: inspected.Meta.SHA256})
		}
		return inv.finish(readErr)
	}
	final := inspected.Body
	if err := os.Remove(nativePath); err != nil {
		result.zero()
		zero(final)
		return inv.finish(classified(provider, "output", InvalidOutput, "native temporary output could not be removed"))
	}
	body := codexReviewTranscript(result.Stdout, final)
	result.zero()
	zero(final)
	_, err = r.Config.writeOutput(provider, req.OutputPath, body)
	zero(body)
	return inv.finish(err)
}

func codexReviewTranscript(events, final []byte) []byte {
	var bodies []string
	seen := map[string]bool{}
	for _, line := range bytes.Split(events, []byte("\n")) {
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "item.completed" || event.Item.Type != "agent_message" {
			continue
		}
		text := event.Item.Text
		if strings.TrimSpace(text) != "" && !seen[text] {
			bodies = append(bodies, text)
			seen[text] = true
		}
	}
	if !seen[string(final)] && !seen[strings.TrimSuffix(string(final), "\n")] {
		bodies = append(bodies, string(final))
	}
	return []byte(strings.Join(bodies, "\n\n"))
}

// QuoteTOML returns a double-quoted TOML string.
func QuoteTOML(value string) string {
	return tomlQuoted(value)
}

func tomlQuoted(value string) string {
	var b strings.Builder
	b.Grow(len(value) + 2)
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
