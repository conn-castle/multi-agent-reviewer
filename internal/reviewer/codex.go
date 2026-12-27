package reviewer

import (
	"context"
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
		"-c", "project_doc_max_bytes=0",
		"-c", "skills.include_instructions=false",
		"--ignore-user-config",
		"--ignore-rules",
		"--json",
		"--output-last-message", nativePath,
		"-c", "model_reasoning_effort=" + tomlQuoted(req.Reasoning),
		"--model", req.Model,
		"review",
		"--base", req.BaseCommit,
	}
	spec := ProcessSpec{
		Path: binary,
		Args: args,
		Dir:  req.CheckoutPath,
		ExtraEnv: append([]EnvAssignment{
			{Name: "HOME", Value: runtime.Home},
			{Name: "CODEX_HOME", Value: runtime.Auth},
			{Name: "CODEX_DISABLE_AUTO_UPDATE", Value: "1"},
		}, gitSafeEnv(req.CheckoutPath)...),
		Credential:    r.Credential,
		codexSessions: runtime.Auth,
	}
	result, runErr := r.runner().Run(ctx, spec)
	if err := classifyNativeFailure(provider, "exec-review", result, runErr); err != nil {
		result.zero()
		return inv.finish(err)
	}
	// Only the validated native final message is review input. The runner
	// retains streamed progress and tool output independently as evidence.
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
		return inv.finish(classified(provider, "output", InvalidOutput, "MAR could not remove Codex's temporary output file"))
	}
	result.zero()
	_, err = r.Config.writeOutput(provider, req.OutputPath, final)
	zero(final)
	return inv.finish(err)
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
