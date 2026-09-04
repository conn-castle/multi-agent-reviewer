package demo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	fixtureAuthorName  = "Fixture Bot"
	fixtureAuthorEmail = "fixture@example.test"
	fixtureWhen        = "2026-01-15T12:00:00Z"
	headBranch         = "fixture-change"
)

// Fixture is one materialized Git repository plus the reviewer-visible context.
type Fixture struct {
	RepoDir        string
	ContextPath    string
	BaseCommit     string
	HeadCommit     string
	BaseTree       string
	HeadTree       string
	ContextDigest  string
	CheckoutDigest string
}

func materializeFixture(runDir, fixturesRoot string) (Fixture, error) {
	origin := filepath.Join(runDir, "source.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "init", "-b", "main"); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "config", "user.name", fixtureAuthorName); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "config", "user.email", fixtureAuthorEmail); err != nil {
		return Fixture{}, err
	}
	if err := copyTree(filepath.Join(fixturesRoot, "base"), origin); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "add", "-A"); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "commit", "--no-gpg-sign", "-m", "fixture base"); err != nil {
		return Fixture{}, err
	}
	base, err := gitOutput(origin, "rev-parse", "HEAD")
	if err != nil {
		return Fixture{}, err
	}
	baseTree, err := gitOutput(origin, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "checkout", "-b", headBranch); err != nil {
		return Fixture{}, err
	}
	if err := copyTree(filepath.Join(fixturesRoot, "head"), origin); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "add", "-A"); err != nil {
		return Fixture{}, err
	}
	if err := git(origin, "commit", "--no-gpg-sign", "-m", "fixture change"); err != nil {
		return Fixture{}, err
	}
	head, err := gitOutput(origin, "rev-parse", "HEAD")
	if err != nil {
		return Fixture{}, err
	}
	headTree, err := gitOutput(origin, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return Fixture{}, err
	}

	contextDir := filepath.Join(runDir, "context")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return Fixture{}, err
	}
	contextPath := filepath.Join(contextDir, "pr.md")
	if err := copyFile(filepath.Join(fixturesRoot, "context", "pr.md"), contextPath); err != nil {
		return Fixture{}, err
	}
	digest, err := fileSHA256(contextPath)
	if err != nil {
		return Fixture{}, err
	}
	return Fixture{
		RepoDir:        origin,
		ContextPath:    contextPath,
		BaseCommit:     base,
		HeadCommit:     head,
		BaseTree:       baseTree,
		HeadTree:       headTree,
		ContextDigest:  digest,
		CheckoutDigest: headTree,
	}, nil
}

func cloneCheckout(origin, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := git("", "clone", "--no-hardlinks", "--quiet", origin, dest); err != nil {
		return err
	}
	return git(dest, "checkout", "--quiet", headBranch)
}

func checkoutIntegrity(dir, wantHead, wantTree string) (string, error) {
	status, err := gitOutput(dir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil {
		return "unknown", err
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		return "unknown", err
	}
	tree, err := gitOutput(dir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "unknown", err
	}
	if status == "" && head == wantHead && tree == wantTree {
		return "clean", nil
	}
	return "mutated", nil
}

func git(dir string, args ...string) error {
	_, err := gitOutput(dir, args...)
	return err
}

func gitOutput(dir string, args ...string) (string, error) {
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
		return "", fmt.Errorf("git %v: %w", args, err)
	}
	return string(bytesTrimNL(out)), nil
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

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func newRunID(now time.Time) string {
	return now.UTC().Format("20060102-150405") + "-" + fmt.Sprintf("%08x", now.UnixNano()&0xffffffff)
}
