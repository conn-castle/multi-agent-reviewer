package cloudstage

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	NativeUID = reviewer.NativeUID
	NativeGID = 65532

	WorkRoot    = "/work"
	AuthMount   = "/var/lib/mar/auth"
	RuntimeRoot = "/work/runtime"
)

const (
	workFolderFailure = "MAR could not create a work folder for this run; check the task's disk space and permissions"
	workAccessFailure = "MAR could not give the provider's tool access to its work folder; check the task's disk space and permissions"
	unsafeLinkFailure = "MAR stopped because its work folder contains a file link that is unreadable or points outside that folder; check the repository under review for such links"
)

// durableAuthMount is the shared, provider-specific credential store. Tests may retarget it.
var durableAuthMount = AuthMount

// taskWorkRoot holds per-task model-call directories. Tests may retarget it.
var taskWorkRoot = WorkRoot

// NativeCredential drops to the unprivileged child. A nil Groups slice still
// clears supplementary groups: Go calls setgroups(0) unless NoSetGroups is set.
func NativeCredential() *syscall.Credential {
	return &syscall.Credential{Uid: NativeUID, Gid: NativeGID}
}

// PrepareNativeRuntime creates the runtime root and the directories used by
// provider adapters, then hands each of them to the unprivileged child. The
// nested directories must be created before the child starts; otherwise the
// root host would create them with root ownership during adapter setup.
func PrepareNativeRuntime() error {
	return prepareNativeRuntime(RuntimeRoot, "/tmp", NativeUID, NativeGID)
}

func prepareNativeRuntime(root, tempDir string, uid, gid int) error {
	// Fargate's empty volume hides the image's /tmp permissions. Restore the
	// standard sticky, writable temporary directory before dropping privileges.
	if err := os.Chmod(tempDir, 0o777|os.ModeSticky); err != nil {
		return handoffFailure("MAR could not prepare the task's temporary folder; check the task's permissions")
	}
	if err := handOffWritableDir(root, uid, gid); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Join(root, "home"), filepath.Join(root, "auth"), filepath.Join(root, "work")} {
		if err := handOffWritableDir(dir, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

// HandOffReadableTree makes root readable but not writable by the native child.
// Ownership stays with the root host so the child cannot chmod inputs writable.
// Escaping symlinks fail closed. Nested files and directories are included.
func HandOffReadableTree(root string) error {
	return handOffTree(root, -1, -1, false)
}

// HandOffSearchPath adds directory-execute on path and its ancestors up to
// stop (inclusive) so the native child can traverse to a handed-off tree.
// It does not add read or write bits and does not change ownership.
func HandOffSearchPath(path, stop string) error {
	path = filepath.Clean(path)
	stop = filepath.Clean(stop)
	if stop == "" || path == "" {
		return handoffFailure(workAccessFailure)
	}
	rel, err := filepath.Rel(stop, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return handoffFailure(workAccessFailure)
	}
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return handoffFailure(workAccessFailure)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return handoffFailure(unsafeLinkFailure)
		}
		if info.IsDir() {
			perm := info.Mode().Perm()
			want := perm | 0o111
			if want != perm {
				if err := os.Chmod(path, want); err != nil {
					return handoffFailure(workAccessFailure)
				}
			}
		}
		if path == stop {
			return nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return handoffFailure(workAccessFailure)
		}
		path = parent
	}
}

// HandOffWritableDir creates root if needed and makes it child-writable.
func HandOffWritableDir(root string) error {
	return handOffWritableDir(root, NativeUID, NativeGID)
}

func handOffWritableDir(root string, uid, gid int) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return handoffFailure(workFolderFailure)
	}
	return handOffTree(root, uid, gid, true)
}

func handOffTree(root string, uid, gid int, writable bool) error {
	root = filepath.Clean(root)
	info, err := os.Lstat(root)
	if err != nil {
		return handoffFailure(workAccessFailure)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return handoffFailure(unsafeLinkFailure)
	}
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return handoffFailure(workAccessFailure)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if err := requireInternalSymlink(root, path); err != nil {
				return err
			}
			if writable {
				if err := os.Lchown(path, uid, gid); err != nil {
					return handoffFailure(workAccessFailure)
				}
			}
			return nil
		}
		mode := os.FileMode(0o444)
		if info.IsDir() {
			mode = 0o555
			if writable {
				mode = 0o700
			}
		} else if writable {
			mode = 0o600
		} else if info.Mode().Perm()&0o111 != 0 {
			mode = 0o555
		}
		if err := os.Chmod(path, mode); err != nil {
			return handoffFailure(workAccessFailure)
		}
		if writable {
			if err := os.Chown(path, uid, gid); err != nil {
				return handoffFailure(workAccessFailure)
			}
		}
		return nil
	})
}

func requireInternalSymlink(root, link string) error {
	target, err := os.Readlink(link)
	if err != nil {
		return handoffFailure(unsafeLinkFailure)
	}
	if target == "" {
		return handoffFailure(unsafeLinkFailure)
	}
	resolved := target
	if !filepath.IsAbs(target) {
		resolved = filepath.Join(filepath.Dir(link), target)
	}
	resolved = filepath.Clean(resolved)
	root = filepath.Clean(root)
	if resolved == root {
		return nil
	}
	prefix := root + string(os.PathSeparator)
	if !strings.HasPrefix(resolved, prefix) {
		return handoffFailure(unsafeLinkFailure)
	}
	return nil
}

func StageReviewerConfig(provider string) (reviewer.Config, error) {
	cfg := reviewer.Config{
		Runtime:    RuntimeRoot,
		Credential: NativeCredential(),
	}
	if provider == reviewer.Claude {
		token := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")
		if token == "" {
			return reviewer.Config{}, reviewerClass(provider, reviewer.AuthenticationRequired, "auth-source", "Claude is not connected; connect Claude in Connections")
		}
		cfg.ClaudeOAuthToken = token
		cfg.AuthSource = filepath.Join(WorkRoot, "claude-config")
		if err := HandOffWritableDir(cfg.AuthSource); err != nil {
			return reviewer.Config{}, err
		}
		return cfg, nil
	}
	if err := requireDurableAuthIsolated(durableAuthMount); err != nil {
		return reviewer.Config{}, err
	}
	source, err := reviewer.ResolveCredentials(durableAuthMount)
	if err != nil {
		return reviewer.Config{}, reviewerClass(provider, reviewer.AuthenticationRequired, "auth-source", "MAR could not read this provider's saved sign-in; reconnect it in Connections")
	}
	cfg.AuthSource = source
	return cfg, nil
}

// releaseStageCredentials removes late native refreshes from this
// invocation's generation once a sign-in or disconnect has retired it. It first
// confirms that no native process remains to write again. A failure does not
// change the stage outcome: the next one sweeps retired generations again.
func releaseStageCredentials(ctx context.Context, provider string, cfg reviewer.Config) {
	if provider == reviewer.Claude || cfg.AuthSource == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := reviewer.TerminateContainerNative()
	if err == nil {
		err = reviewer.ReleaseRetiredCredentials(ctx, provider, durableAuthMount, cfg.AuthSource)
	}
	if err != nil {
		slog.ErrorContext(ctx, "retired_credentials_release_failed", "provider", provider, "detail", reviewer.FailureMessage(err),
			"action", "No action is needed now: the next time this provider is connected or disconnected, MAR removes the old sign-in. If this repeats, check the provider sign-in storage in AWS.")
	}
}

func requireDurableAuthIsolated(mount string) error {
	info, err := os.Lstat(mount)
	if err != nil || !info.IsDir() {
		return reviewerClass("", reviewer.AuthenticationRequired, "auth-source", "provider sign-in storage is not available; check the provider sign-in storage mount in AWS")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return handoffFailure("provider sign-in storage is a file link, not the expected AWS storage mount; check the provider sign-in storage mount in AWS")
	}
	parent := filepath.Dir(filepath.Clean(mount))
	parentInfo, err := os.Lstat(parent)
	if err != nil || !parentInfo.IsDir() {
		return handoffFailure("MAR could not check the folder that holds provider sign-in storage; check the provider sign-in storage mount in AWS")
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 {
		return handoffFailure("the folder that holds provider sign-in storage is a file link; check the provider sign-in storage mount in AWS")
	}
	if parentInfo.Mode().Perm()&0o001 == 0 {
		return handoffFailure("the provider's tool cannot open the folder that holds provider sign-in storage; check that folder's permissions")
	}
	stat, ok := parentInfo.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return handoffFailure("the folder that holds provider sign-in storage must be owned by root; check the worker image")
	}
	return nil
}

func reviewerClass(provider string, class reviewer.Classification, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func handoffFailure(message string) error {
	return reviewerClass("", reviewer.LaunchFailed, "handoff", message)
}
