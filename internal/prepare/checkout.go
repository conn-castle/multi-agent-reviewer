package prepare

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const (
	gitlinkMode           = "160000"
	lfsPointerObjectLimit = 1024
	configReadLimit       = 1 << 16
)

func materializeCheckout(ctx context.Context, deps Deps, req Request, resolved *resolvedPR, dest string) error {
	if _, err := deps.git(ctx, dest, "init", "--quiet", "--initial-branch=main"); err != nil {
		return gitStepFailure("git checkout could not be initialized", err)
	}
	url := deps.RemoteURL(req.Owner, req.Name)
	if err := fetchReviewedCommits(ctx, deps, dest, url, req.PullNumber, resolved.HeadCommit, resolved.BaseCommit); err != nil {
		return err
	}
	headType, err := deps.git(ctx, dest, "cat-file", "-t", "--end-of-options", resolved.HeadCommit)
	if err != nil || headType != "commit" {
		return gitStepFailure("reviewed head commit is not present in the checkout", err)
	}
	baseType, err := deps.git(ctx, dest, "cat-file", "-t", "--end-of-options", resolved.BaseCommit)
	if err != nil || baseType != "commit" {
		return gitStepFailure("reviewed base commit is not present in the checkout", err)
	}
	headAtRef, err := deps.git(ctx, dest, "rev-parse", "--verify", "--end-of-options", "refs/mar/head^{commit}")
	if err != nil || lowerHex(headAtRef) != resolved.HeadCommit {
		return gitStepFailure("pull ref does not match the reviewed head commit", err)
	}
	mergeBase, err := deps.git(ctx, dest, "merge-base", "--end-of-options", resolved.BaseCommit, resolved.HeadCommit)
	if err != nil || !validCommit(lowerHex(mergeBase)) {
		return gitStepFailure("exact local merge-base could not be verified", err)
	}
	resolved.MergeBase = lowerHex(mergeBase)
	if _, err := deps.git(ctx, dest, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--force", "--detach", "--no-recurse-submodules", "--end-of-options", resolved.HeadCommit); err != nil {
		return gitStepFailure("reviewed head could not be checked out", err)
	}
	for _, rev := range []string{resolved.HeadCommit, resolved.BaseCommit} {
		if err := rejectGitlinks(ctx, deps, dest, rev); err != nil {
			return err
		}
	}
	if err := sanitizeGitDir(dest); err != nil {
		return err
	}
	if err := verifyPinnedClean(ctx, deps, dest, resolved.HeadCommit); err != nil {
		return err
	}
	return nil
}

func fetchReviewedCommits(ctx context.Context, deps Deps, dest, url string, pullNumber int, head, base string) error {
	// Fork PR heads are often reachable only through the base repository's
	// pull ref. Fetch that first so the pinned SHA can be named locally even
	// when the remote refuses a raw SHA want.
	first := deps.gitFetch(ctx, dest, url, []string{fmt.Sprintf("+refs/pull/%d/head:refs/mar/pull-head", pullNumber)})
	if errors.Is(first, syscall.ENOSPC) || errors.Is(first, syscall.EDQUOT) {
		return fetchFailed(first)
	}
	if err := fetchPinnedRef(ctx, deps, dest, url, "refs/mar/base", base); err != nil {
		return err
	}
	return fetchPinnedRef(ctx, deps, dest, url, "refs/mar/head", head)
}

func fetchPinnedRef(ctx context.Context, deps Deps, dest, url, ref, sha string) error {
	fetchErr := deps.gitFetch(ctx, dest, url, []string{"+" + sha + ":" + ref})
	if fetchErr == nil {
		return nil
	}
	if err := updateRefIfPresent(ctx, deps, dest, ref, sha); err != nil {
		return fetchFailed(fetchErr)
	}
	return nil
}

func updateRefIfPresent(ctx context.Context, deps Deps, dest, ref, sha string) error {
	got, err := deps.git(ctx, dest, "cat-file", "-t", "--end-of-options", sha)
	if err != nil || got != "commit" {
		return gitStepFailure("reviewed commit is not present", err)
	}
	_, err = deps.git(ctx, dest, "update-ref", "--", ref, sha)
	return err
}

func rejectGitlinks(ctx context.Context, deps Deps, dir, rev string) error {
	out, err := deps.git(ctx, dir, "ls-tree", "-r", "--full-tree", "--end-of-options", rev)
	if err != nil {
		return gitStepFailure("checkout tree could not be listed", err)
	}
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, gitlinkMode+" ") {
			return failure.New("git submodules are not supported")
		}
	}
	if err := scanner.Err(); err != nil {
		return failure.New("checkout tree could not be listed")
	}
	return nil
}

// lfsPointer matches the whitespace-trimmed pointers that Git LFS resolves, not
// only the canonical form it writes: it also accepts its two earlier version
// URLs, CRLF line endings, blank lines, and extension lines between the keys.
var lfsPointer = func() *regexp.Regexp {
	const newline = `(\r?\n)+`
	const extensions = `(ext-[0-9]-\S+ sha256:[0-9a-f]{64}` + newline + `)*`
	return regexp.MustCompile(`\A` + extensions +
		`version (https://git-lfs\.github\.com/spec/v1|https://hawser\.github\.com/spec/v1|http://git-media\.io/v/2)` + newline + extensions +
		`oid sha256:[0-9a-f]{64}` + newline + extensions + `size \+?[0-9]+\z`)
}()

// changedLFSPaths lists the paths that hold a Git LFS pointer on either side of
// base...head, the range native reviewers read. MAR never downloads LFS objects,
// so the asset contents behind these pointers are missing from the review.
func changedLFSPaths(ctx context.Context, deps Deps, dir, base, head string) ([]string, error) {
	const message = "changed Git LFS pointers could not be inspected"
	run := func(stdin []string, args ...string) (string, error) {
		out, err := deps.Run(ctx, "git", args, RunOpts{Dir: dir, Env: gitEnv(), Stdin: []byte(strings.Join(stdin, "\n"))})
		if err != nil {
			return "", gitStepFailure(message, err)
		}
		return string(out), nil
	}
	// Without rename detection, each entry is one path and its two blobs.
	diff, err := run(nil, "diff", "--raw", "-z", "--no-abbrev", "--no-renames", "--no-ext-diff", "--end-of-options", base+"..."+head)
	if err != nil {
		return nil, err
	}
	type change struct {
		path  string
		blobs []string
	}
	var changes []change
	var blobs []string
	for diff != "" {
		entry, rest, _ := strings.Cut(diff, "\x00")
		path, rest, ok := strings.Cut(rest, "\x00")
		// ":<old mode> <new mode> <old blob> <new blob> <status>"
		fields := strings.Fields(strings.TrimPrefix(entry, ":"))
		if !ok || len(fields) != 5 {
			return nil, failure.New(message)
		}
		c := change{path: path}
		for side, mode := range fields[:2] {
			// Only regular files hold pointers; an absent side has mode 000000.
			if strings.HasPrefix(mode, "100") {
				c.blobs = append(c.blobs, fields[2+side])
			}
		}
		changes, blobs = append(changes, c), append(blobs, c.blobs...)
		diff = rest
	}
	slices.Sort(blobs)
	blobs = slices.Compact(blobs)
	if len(blobs) == 0 {
		return nil, nil
	}
	// Read sizes first so that large changed files are never loaded.
	sizes, err := run(blobs, "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return nil, err
	}
	lines := strings.Fields(sizes)
	if len(lines) != len(blobs) {
		return nil, failure.New(message)
	}
	var small []string
	for i, line := range lines {
		size, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return nil, failure.Wrap(message, err)
		}
		if size <= lfsPointerObjectLimit {
			small = append(small, blobs[i])
		}
	}
	if len(small) == 0 {
		return nil, nil
	}
	contents, err := run(small, "cat-file", "--batch=%(objectsize)")
	if err != nil {
		return nil, err
	}
	pointers := map[string]bool{}
	for _, blob := range small {
		line, rest, _ := strings.Cut(contents, "\n")
		size, err := strconv.Atoi(line)
		if err != nil || size < 0 || size >= len(rest) {
			return nil, failure.New(message)
		}
		pointers[blob] = lfsPointer.MatchString(strings.TrimSpace(rest[:size]))
		contents = rest[size+1:]
	}
	var paths []string
	for _, c := range changes {
		if slices.ContainsFunc(c.blobs, func(blob string) bool { return pointers[blob] }) {
			paths = append(paths, c.path)
		}
	}
	return paths, nil
}

func verifyPinnedClean(ctx context.Context, deps Deps, dir, head string) error {
	got, err := deps.git(ctx, dir, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || lowerHex(got) != head {
		return gitStepFailure("checkout HEAD is not pinned to the reviewed head commit", err)
	}
	status, err := deps.git(ctx, dir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || strings.TrimSpace(status) != "" {
		return gitStepFailure("checkout is not clean", err)
	}
	if err := scanGitControl(dir); err != nil {
		return err
	}
	return nil
}

func sanitizeGitDir(dir string) error {
	gitDir := filepath.Join(dir, ".git")
	for _, name := range []string{"FETCH_HEAD", "ORIG_HEAD", "config"} {
		_ = os.Remove(filepath.Join(gitDir, name))
	}
	_ = os.RemoveAll(filepath.Join(gitDir, "logs"))
	_ = os.RemoveAll(filepath.Join(gitDir, "hooks"))
	_ = os.RemoveAll(filepath.Join(gitDir, "refs", "remotes"))
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n"), 0o644); err != nil {
		return failure.New("Git configuration could not be rewritten")
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "objects", "info", "alternates")); err == nil {
		return failure.New("checkout contains Git object alternates")
	}
	return nil
}

func scanGitControl(dir string) error {
	gitDir := filepath.Join(dir, ".git")
	return filepath.Walk(gitDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return failure.New("Git control data could not be inspected")
		}
		rel, relErr := filepath.Rel(gitDir, path)
		if relErr != nil {
			return failure.New("Git control data could not be inspected")
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			if rel == "objects" {
				return nil
			}
			if strings.HasPrefix(rel, "objects/") && rel != "objects/info" && !strings.HasPrefix(rel, "objects/info/") {
				return filepath.SkipDir
			}
			return nil
		}
		// The binary index contains tracked path names, hashes, and stat data,
		// not Git configuration or authentication material. Scanning it as text
		// creates false positives when legitimate paths independently contain
		// words such as "credential" and "helper".
		if rel == "index" {
			return nil
		}
		if strings.HasPrefix(rel, "objects/") && !strings.HasPrefix(rel, "objects/info/") {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return failure.New("Git control data could not be inspected")
			}
			if looksLikeCredential(target) {
				return failure.New("checkout Git control data contains credentials")
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		raw, err := readBoundedFile(path, configReadLimit)
		if err != nil {
			return failure.New("Git control data could not be inspected")
		}
		if looksLikeCredential(string(raw)) {
			return failure.New("checkout Git control data contains credentials")
		}
		return nil
	})
}

func looksLikeCredential(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, "credential") && strings.Contains(lower, "helper") {
		return true
	}
	if strings.Contains(lower, "extraheader") || strings.Contains(lower, "extra header") {
		return true
	}
	if strings.Contains(lower, "insteadof") {
		return true
	}
	if strings.Contains(lower, "x-access-token") || strings.Contains(lower, "x-oauth-basic") {
		return true
	}
	if strings.Contains(text, "ghp_") || strings.Contains(text, "gho_") || strings.Contains(text, "github_pat_") {
		return true
	}
	if strings.Contains(text, "AKIA") || strings.Contains(lower, "aws_secret_access_key") {
		return true
	}
	if strings.Contains(text, "://") && strings.Contains(text, "@") && (strings.Contains(lower, "github") || strings.Contains(lower, "http")) {
		// token-bearing URL: scheme://user:pass@host
		if at := strings.Index(text, "://"); at >= 0 {
			rest := text[at+3:]
			if colon := strings.Index(rest, ":"); colon >= 0 {
				if at2 := strings.Index(rest, "@"); at2 > colon {
					return true
				}
			}
		}
	}
	return false
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, failure.New("bounded read failed")
	}
	return raw, nil
}
