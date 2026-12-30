package prepare

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
)

const (
	gitlinkMode           = "160000"
	lfsPointerObjectLimit = 1024
	// lfsPointerBatch full-size candidates stay well under the 32 MiB command
	// output limit.
	lfsPointerBatch = 16 << 10
	configReadLimit = 1 << 16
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
	if err != nil || !identifier.ValidCommit(lowerHex(mergeBase)) {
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

// Git LFS also accepts legacy version URLs, CRLF, blank lines and extensions.
const (
	lfsNewline    = `(\r?\n)+`
	lfsExtensions = `(ext-[0-9]-\S+ sha256:[0-9a-f]{64}` + lfsNewline + `)*`
)

var lfsPointer = regexp.MustCompile(`\A` + lfsExtensions +
	`version (https://git-lfs\.github\.com/spec/v1|https://hawser\.github\.com/spec/v1|http://git-media\.io/v/2)` + lfsNewline + lfsExtensions +
	`oid sha256:[0-9a-f]{64}` + lfsNewline + lfsExtensions + `size (\S+)\z`)

func isLFSPointer(blob []byte) bool {
	match := lfsPointer.FindSubmatch(bytes.TrimSpace(blob))
	if match == nil {
		return false
	}
	size, err := strconv.ParseInt(string(match[len(match)-1]), 10, 64)
	return err == nil && size >= 0
}

// Inspect both sides, including deleted pointers and files moved out of LFS.
// With renames disabled each raw record names exactly one path. Paths are
// returned quoted: Git allows names that are not UTF-8, which JSON cannot hold.
func changedLFSPaths(ctx context.Context, deps Deps, dir, base, head string) ([]string, error) {
	const message = "changed Git LFS pointers could not be inspected"
	diff, err := deps.git(ctx, dir, "diff", "--raw", "-z", "--no-abbrev", "--no-renames", "--no-ext-diff", "--end-of-options", base, head)
	if err != nil {
		return nil, gitStepFailure(message, err)
	}
	pathsByBlob := map[string][]string{}
	for diff != "" {
		entry, rest, _ := strings.Cut(diff, "\x00")
		path, rest, ok := strings.Cut(rest, "\x00")
		// :oldmode newmode oldblob newblob status
		fields := strings.Fields(strings.TrimPrefix(entry, ":"))
		if !ok || len(fields) != 5 {
			return nil, failure.New(message)
		}
		for side, mode := range fields[:2] {
			if strings.HasPrefix(mode, "100") { // regular file
				oid := fields[2+side]
				pathsByBlob[oid] = append(pathsByBlob[oid], strconv.Quote(path))
			}
		}
		diff = rest
	}

	// Check sizes first so large files never enter the command output buffer.
	batch := func(flag string, ids []string) ([]byte, error) {
		return deps.Run(ctx, "git", []string{"cat-file", flag + "=%(objectsize)"}, RunOpts{
			Dir: dir, Env: gitEnv(), Stdin: []byte(strings.Join(ids, "\n")),
		})
	}
	blobs := slices.Collect(maps.Keys(pathsByBlob))
	sizes, err := batch("--batch-check", blobs)
	if err != nil {
		return nil, gitStepFailure(message, err)
	}
	lines := bytes.Fields(sizes)
	if len(lines) != len(blobs) { // Missing objects produce "<id> missing" even on success.
		return nil, failure.New(message)
	}
	var small []string
	for i, line := range lines {
		size, err := strconv.ParseUint(string(line), 10, 64)
		if err != nil {
			return nil, failure.Wrap(message, err)
		}
		if size <= lfsPointerObjectLimit {
			small = append(small, blobs[i])
		}
	}
	var paths []string
	for ids := range slices.Chunk(small, lfsPointerBatch) {
		contents, err := batch("--batch", ids)
		if err != nil {
			return nil, gitStepFailure(message, err)
		}
		for _, oid := range ids {
			line, rest, _ := bytes.Cut(contents, []byte("\n"))
			size, err := strconv.Atoi(string(line))
			if err != nil || size < 0 || size >= len(rest) || rest[size] != '\n' {
				return nil, failure.New(message)
			}
			if isLFSPointer(rest[:size]) {
				paths = append(paths, pathsByBlob[oid]...)
			}
			contents = rest[size+1:]
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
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
