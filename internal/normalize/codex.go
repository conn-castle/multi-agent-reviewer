package normalize

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// CodexNormalizer invokes native `codex exec` with structured output.
type CodexNormalizer struct {
	reviewer.Config
}

func (n CodexNormalizer) Normalize(ctx context.Context, req Request) error {
	const provider = reviewer.Codex
	if err := validateNormalizeRequest(req); err != nil {
		return err
	}
	binary, err := n.ResolveBinary(provider, "codex", "/opt/providers/codex/codex")
	if err != nil {
		return err
	}
	home, auth, work, err := n.ProjectRuntime(provider)
	if err != nil {
		return err
	}
	prompt, err := buildPrompt(req.NativePath, req.DiffPath)
	if err != nil {
		return err
	}
	lastMessage := filepath.Join(work, "last-message")
	args := []string{
		"exec",
		"--sandbox", "read-only",
		"--ignore-user-config",
		"--ephemeral",
		"--json",
		"--skip-git-repo-check",
		"--output-schema", req.SchemaPath,
		"--output-last-message", lastMessage,
		"-c", "model_reasoning_effort=" + reviewer.QuoteTOML(req.Reasoning),
		"--model", req.Model,
		"-",
	}
	spec := reviewer.ProcessSpec{
		Path:  binary,
		Args:  args,
		Dir:   work,
		Stdin: prompt,
		ExtraEnv: []reviewer.EnvAssignment{
			{Name: "HOME", Value: home},
			{Name: "CODEX_HOME", Value: auth},
			{Name: "CODEX_DISABLE_AUTO_UPDATE", Value: "1"},
		},
	}
	result, runErr := n.runner().Run(ctx, spec)
	if err := reviewer.ClassifyNativeFailure(provider, "exec-normalize", result, runErr); err != nil {
		return err
	}
	result.Zero()
	return copyRawOutput(lastMessage, req.OutputPath)
}

func (n CodexNormalizer) runner() reviewer.Runner {
	return n.ProcessRunner()
}

func buildPrompt(nativePath, diffPath string) ([]byte, error) {
	native, err := readBoundedFile(nativePath, OutputLimitBytes, "native review")
	if err != nil {
		return nil, err
	}
	diff, err := readBoundedFile(diffPath, DiffLimitBytes, "reviewed diff")
	if err != nil {
		return nil, err
	}
	var b []byte
	b = append(b, Instruction...)
	b = append(b, "\n\nNative review:\n"...)
	b = append(b, native...)
	if len(native) == 0 || native[len(native)-1] != '\n' {
		b = append(b, '\n')
	}
	b = append(b, "\nReviewed diff:\n"...)
	b = append(b, diff...)
	return b, nil
}

func readBoundedFile(path string, limit int, label string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, classified(reviewer.InvalidRequest, "request", label+" could not be read")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, classified(reviewer.InvalidRequest, "request", label+" is not a regular file")
	}
	if info.Size() > int64(limit) {
		return nil, classified(reviewer.InvalidRequest, "request", label+" exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	if err != nil || int64(n) != info.Size() {
		zero(body)
		return nil, classified(reviewer.InvalidRequest, "request", label+" could not be read")
	}
	return body, nil
}

func copyRawOutput(src, dest string) error {
	file, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return classified(reviewer.InvalidOutput, "output", "normalized output is missing")
		}
		return classified(reviewer.InvalidOutput, "output", "normalized output could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return classified(reviewer.InvalidOutput, "output", "normalized output is not a regular file")
	}
	if info.Size() > OutputLimitBytes {
		_ = file.Close()
		_ = os.Remove(src)
		return classified(reviewer.InvalidOutput, "output", "normalized output exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	_ = file.Close()
	_ = os.Remove(src)
	if err != nil || int64(n) != info.Size() {
		zero(body)
		return classified(reviewer.InvalidOutput, "output", "normalized output could not be read")
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		zero(body)
		if os.IsExist(err) {
			return classified(reviewer.InvalidOutput, "output", "output path already exists")
		}
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be created")
	}
	success := false
	defer func() {
		_ = out.Close()
		if !success {
			_ = os.Remove(dest)
		}
	}()
	if _, err := out.Write(body); err != nil {
		zero(body)
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be written")
	}
	if err := out.Close(); err != nil {
		zero(body)
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be closed")
	}
	zero(body)
	success = true
	return nil
}

func validateNormalizeRequest(req Request) error {
	switch {
	case req.NativePath == "":
		return classified(reviewer.InvalidRequest, "request", "native path is required")
	case !filepath.IsAbs(req.NativePath):
		return classified(reviewer.InvalidRequest, "request", "native path must be absolute")
	case req.DiffPath == "":
		return classified(reviewer.InvalidRequest, "request", "diff path is required")
	case !filepath.IsAbs(req.DiffPath):
		return classified(reviewer.InvalidRequest, "request", "diff path must be absolute")
	case req.SchemaPath == "":
		return classified(reviewer.InvalidRequest, "request", "schema path is required")
	case !filepath.IsAbs(req.SchemaPath):
		return classified(reviewer.InvalidRequest, "request", "schema path must be absolute")
	case req.OutputPath == "":
		return classified(reviewer.InvalidRequest, "request", "output path is required")
	case !filepath.IsAbs(req.OutputPath):
		return classified(reviewer.InvalidRequest, "request", "output path must be absolute")
	case req.Model == "":
		return classified(reviewer.InvalidRequest, "request", "model is required")
	case req.Reasoning == "":
		return classified(reviewer.InvalidRequest, "request", "reasoning is required")
	}
	for _, item := range []struct {
		path  string
		label string
	}{
		{req.NativePath, "native path"},
		{req.DiffPath, "diff path"},
		{req.SchemaPath, "schema path"},
	} {
		info, err := os.Stat(item.path)
		if err != nil || !info.Mode().IsRegular() {
			return classified(reviewer.InvalidRequest, "request", item.label+" must be an existing regular file")
		}
	}
	if _, err := os.Lstat(req.OutputPath); err == nil {
		return classified(reviewer.InvalidOutput, "request", "output path already exists")
	} else if !os.IsNotExist(err) {
		return classified(reviewer.InvalidRequest, "request", "output path is not usable")
	}
	parent := filepath.Dir(req.OutputPath)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return classified(reviewer.InvalidRequest, "request", "output parent directory must exist")
	}
	return nil
}
