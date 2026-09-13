package reviewer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// CheckoutIntegrity checks the pinned commit and all tracked, untracked and
// ignored files. Both stage completion and native continuation use this gate.
func CheckoutIntegrity(ctx context.Context, dir, wantHead string) string {
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil || head != wantHead {
		return "mutated"
	}
	status, err := git("status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || status != "" {
		return "mutated"
	}
	return "clean"
}

func validateRequest(provider string, req ReviewRequest) error {
	if provider == Antigravity || provider == Claude || req.ReviewIntensity != "" {
		if err := (reviewsettings.Selection{Model: req.Model, Reasoning: req.Reasoning, ReviewIntensity: req.ReviewIntensity}).ValidateForProvider(provider); err != nil {
			return classified(provider, "settings", InvalidRequest, err.Error())
		}
	}
	switch {
	case req.CheckoutPath == "":
		return classified(provider, "request", InvalidRequest, "checkout path is required")
	case !filepath.IsAbs(req.CheckoutPath):
		return classified(provider, "request", InvalidRequest, "checkout path must be absolute")
	case req.ContextPath == "":
		return classified(provider, "request", InvalidRequest, "context path is required")
	case !filepath.IsAbs(req.ContextPath):
		return classified(provider, "request", InvalidRequest, "context path must be absolute")
	case req.OutputPath == "":
		return classified(provider, "request", InvalidRequest, "output path is required")
	case !filepath.IsAbs(req.OutputPath):
		return classified(provider, "request", InvalidRequest, "output path must be absolute")
	case req.BaseCommit == "":
		return classified(provider, "request", InvalidRequest, "base commit is required")
	case req.HeadCommit == "":
		return classified(provider, "request", InvalidRequest, "head commit is required")
	case req.BaseCommit == req.HeadCommit:
		return classified(provider, "request", InvalidRequest, "base and head commits must differ")
	case !validCommitID(req.BaseCommit) || !validCommitID(req.HeadCommit):
		return classified(provider, "request", InvalidRequest, "commits must be 40-character lowercase hex SHA-1 IDs")
	case req.Model == "":
		return classified(provider, "request", InvalidRequest, "model is required")
	case req.Reasoning == "":
		return classified(provider, "request", InvalidRequest, "reasoning is required")
	}

	checkout, err := os.Stat(req.CheckoutPath)
	if err != nil || !checkout.IsDir() {
		return classified(provider, "request", InvalidRequest, "checkout path must be an existing directory")
	}
	contextInfo, err := os.Stat(req.ContextPath)
	if err != nil || !contextInfo.Mode().IsRegular() {
		return classified(provider, "request", InvalidRequest, "context path must be an existing regular file")
	}
	head, err := checkoutHead(req.CheckoutPath)
	if err != nil {
		return classified(provider, "request", InvalidRequest, "checkout must be a git repository")
	}
	if head != req.HeadCommit {
		return classified(provider, "request", InvalidRequest, "checkout HEAD must match the requested head commit")
	}
	if _, err := os.Lstat(req.OutputPath); err == nil {
		return classified(provider, "request", InvalidOutput, "output path already exists")
	} else if !os.IsNotExist(err) {
		return classified(provider, "request", InvalidRequest, "output path is not usable")
	}
	parent := filepath.Dir(req.OutputPath)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return classified(provider, "request", InvalidRequest, "output parent directory must exist")
	}
	return nil
}

func checkoutHead(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func validCommitID(value string) bool {
	if len(value) != 40 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

func reviewInstruction(req ReviewRequest) string {
	return "Review the pull-request changes in git diff " + req.BaseCommit + "..." + req.HeadCommit +
		" in this repository. Read the pull-request context at " + req.ContextPath +
		". Use the repository and that context only. Make no file changes and do not publish a review."
}

func extraReadDirs(contextPath string) []string {
	dir := filepath.Clean(filepath.Dir(contextPath))
	var dirs []string
	if filepath.Base(contextPath) == "README.md" && filepath.Base(dir) == "context" {
		root := filepath.Clean(filepath.Dir(dir))
		if root != "" && root != "." && root != string(os.PathSeparator) && root != dir {
			dirs = append(dirs, root)
		}
	}
	if dir != "" && dir != "." && dir != string(os.PathSeparator) {
		dirs = append(dirs, dir)
	}
	return dirs
}

func addDirArgs(contextPath string) []string {
	var args []string
	for _, dir := range extraReadDirs(contextPath) {
		args = append(args, "--add-dir", dir)
	}
	return args
}
