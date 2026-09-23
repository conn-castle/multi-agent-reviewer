package demo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const (
	fixtureAuthorName  = "Fixture Bot"
	fixtureAuthorEmail = "fixture@example.test"
	fixtureWhen        = "2026-01-15T12:00:00Z"
	headBranch         = "fixture-change"
)

// Fixture is one materialized Git repository and its pinned review range.
type Fixture struct {
	RepoDir    string
	BaseCommit string
	HeadCommit string
	BaseTree   string
	HeadTree   string
}

func materializeFixture(runDir, fixturesRoot string) (Fixture, error) {
	origin := filepath.Join(runDir, "source.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		return Fixture{}, failure.Wrap("fixture repository directory could not be created", err)
	}
	if err := git(runDir, origin, "init", "-b", "main"); err != nil {
		return Fixture{}, err
	}
	if err := git(runDir, origin, "config", "user.name", fixtureAuthorName); err != nil {
		return Fixture{}, err
	}
	if err := git(runDir, origin, "config", "user.email", fixtureAuthorEmail); err != nil {
		return Fixture{}, err
	}
	if err := copyTree(filepath.Join(fixturesRoot, "base"), origin); err != nil {
		return Fixture{}, failure.Wrap("fixture base files could not be copied", err)
	}
	if err := git(runDir, origin, "add", "-A"); err != nil {
		return Fixture{}, err
	}
	if err := git(runDir, origin, "commit", "--no-gpg-sign", "-m", "fixture base"); err != nil {
		return Fixture{}, err
	}
	base, err := gitOutput(runDir, origin, "rev-parse", "HEAD")
	if err != nil {
		return Fixture{}, err
	}
	baseTree, err := gitOutput(runDir, origin, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return Fixture{}, err
	}
	if err := git(runDir, origin, "checkout", "-b", headBranch); err != nil {
		return Fixture{}, err
	}
	if err := copyTree(filepath.Join(fixturesRoot, "head"), origin); err != nil {
		return Fixture{}, failure.Wrap("fixture head files could not be copied", err)
	}
	if err := git(runDir, origin, "add", "-A"); err != nil {
		return Fixture{}, err
	}
	if err := git(runDir, origin, "commit", "--no-gpg-sign", "-m", "fixture change"); err != nil {
		return Fixture{}, err
	}
	head, err := gitOutput(runDir, origin, "rev-parse", "HEAD")
	if err != nil {
		return Fixture{}, err
	}
	headTree, err := gitOutput(runDir, origin, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return Fixture{}, err
	}

	return Fixture{
		RepoDir:    origin,
		BaseCommit: base,
		HeadCommit: head,
		BaseTree:   baseTree,
		HeadTree:   headTree,
	}, nil
}

func cloneCheckout(logDir, origin, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return failure.Wrap("checkout directory could not be created", err)
	}
	if err := git(logDir, "", "clone", "--no-hardlinks", "--quiet", origin, dest); err != nil {
		return err
	}
	return git(logDir, dest, "checkout", "--quiet", headBranch)
}

func checkoutIntegrity(logDir, dir, wantHead, wantTree string) (string, error) {
	status, err := gitOutput(logDir, dir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil {
		return "unknown", err
	}
	head, err := gitOutput(logDir, dir, "rev-parse", "HEAD")
	if err != nil {
		return "unknown", err
	}
	tree, err := gitOutput(logDir, dir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "unknown", err
	}
	if status == "" && head == wantHead && tree == wantTree {
		return "clean", nil
	}
	return "mutated", nil
}

func git(logDir, dir string, args ...string) error {
	_, err := gitOutput(logDir, dir, args...)
	return err
}

// gitOutput runs one fixture git command. A failure's combined output is
// retained as a private git-*.log file in logDir; the returned MAR-authored
// error names that file and never contains git's text.
func gitOutput(logDir, dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+fixtureAuthorName,
		"GIT_AUTHOR_EMAIL="+fixtureAuthorEmail,
		"GIT_AUTHOR_DATE="+fixtureWhen,
		"GIT_COMMITTER_NAME="+fixtureAuthorName,
		"GIT_COMMITTER_EMAIL="+fixtureAuthorEmail,
		"GIT_COMMITTER_DATE="+fixtureWhen,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return "", failure.Wrap("git "+args[0]+" could not run", err)
		}
		code := exitErr.ExitCode()
		path, logErr := retainGitOutput(logDir, out)
		if logErr != nil {
			return "", failure.Wrap(fmt.Sprintf("git %s failed (exit %d); its output could not be retained", args[0], code), err)
		}
		return "", failure.Wrap(fmt.Sprintf("git %s failed (exit %d); see %s", args[0], code, path), err)
	}
	return string(bytesTrimNL(out)), nil
}

func retainGitOutput(logDir string, out []byte) (string, error) {
	file, err := os.CreateTemp(logDir, "git-*.log")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(out)
	closeErr := file.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return file.Name(), nil
}

func bytesTrimNL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func newRunID(now time.Time) string {
	return now.UTC().Format("20060102-150405") + "-" + fmt.Sprintf("%08x", now.UnixNano()&0xffffffff)
}
