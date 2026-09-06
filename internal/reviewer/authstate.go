package reviewer

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	credentialFileMode   = 0o600
	credentialDirMode    = 0o700
	atomicReplacePattern = ".auth-*.tmp"
	maxCredentialBytes   = 1 << 20
	claudeCredentialsRel = ".credentials.json"
)

var (
	errCredentialMissing    = errors.New("credential file is absent")
	errCredentialSymlink    = errors.New("credential path contains an unsafe symlink")
	errCredentialNotRegular = errors.New("credential file is not a regular file")
	errCredentialEmpty      = errors.New("credential file is empty")
	errCredentialTooLarge   = errors.New("credential file exceeds size limit")
	errCredentialPath       = errors.New("credential path is invalid")
)

// CredentialRelPaths is the exact durable credential set for a provider.
func CredentialRelPaths(provider string) []string {
	switch provider {
	case Codex, Grok:
		return []string{"auth.json"}
	case Antigravity:
		return []string{
			antigravityOAuthTokenName,
			filepath.Join("antigravity-cli", antigravityOAuthTokenName),
		}
	case Claude:
		return []string{claudeCredentialsRel}
	default:
		return nil
	}
}

type invocationRuntime struct {
	projectedRuntime
	provider string
	durable  string
}

func openInvocation(provider string, cfg Config) (invocationRuntime, error) {
	runtime, durable, err := projectCredentialRuntime(provider, cfg)
	if err != nil {
		return invocationRuntime{}, err
	}
	return invocationRuntime{projectedRuntime: runtime, provider: provider, durable: durable}, nil
}

func (inv invocationRuntime) persist() error {
	if inv.durable == "" || inv.Auth == "" {
		return classified(inv.provider, "auth-source", LaunchFailed, "subscription auth source is absent")
	}
	return PersistCredentials(inv.provider, inv.Auth, inv.durable)
}

func (inv invocationRuntime) finish(runErr error) error {
	return CombineRunPersist(runErr, inv.persist())
}

// CombineRunPersist returns runErr, persistErr, or both. Callers must not ignore persist errors.
func CombineRunPersist(runErr, persistErr error) error {
	if persistErr == nil {
		return runErr
	}
	if runErr == nil {
		return persistErr
	}
	return errors.Join(runErr, persistErr)
}

func projectCredentialRuntime(provider string, cfg Config) (projectedRuntime, string, error) {
	durable, err := cfg.resolvedAuth(provider)
	if err != nil {
		return projectedRuntime{}, "", err
	}
	root, err := cfg.resolvedRuntime(provider)
	if err != nil {
		return projectedRuntime{}, "", err
	}
	home := filepath.Join(root, "home")
	auth := filepath.Join(root, "auth")
	work := filepath.Join(root, "work")
	for _, dir := range []string{home, auth, work} {
		if err := resetPrivateDir(dir, cfg.Credential); err != nil {
			return projectedRuntime{}, "", classified(provider, "runtime", LaunchFailed, "private runtime directory could not be created")
		}
	}
	require := provider == Codex || provider == Grok || (provider == Claude && cfg.ClaudeOAuthToken == "")
	if err := projectCredentials(provider, durable, auth, require, cfg.Credential); err != nil {
		return projectedRuntime{}, "", err
	}
	return projectedRuntime{Root: root, Home: home, Auth: auth, Work: work}, durable, nil
}

func resetPrivateDir(path string, cred *syscall.Credential) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	if err := os.MkdirAll(path, credentialDirMode); err != nil {
		return err
	}
	return applyCredential(path, cred)
}

func applyCredential(path string, cred *syscall.Credential) error {
	if cred == nil {
		return nil
	}
	return os.Lchown(path, int(cred.Uid), int(cred.Gid))
}

// ProjectCredentials copies only required credential files from src into dst.
func ProjectCredentials(provider, src, dst string, require bool) error {
	return projectCredentials(provider, src, dst, require, nil)
}

func projectCredentials(provider, src, dst string, require bool, cred *syscall.Credential) error {
	if err := os.MkdirAll(dst, credentialDirMode); err != nil {
		return classified(provider, "runtime", LaunchFailed, "private runtime directory could not be created")
	}
	if err := applyCredential(dst, cred); err != nil {
		return classified(provider, "runtime", LaunchFailed, "private runtime directory could not be created")
	}
	found := false
	for _, rel := range CredentialRelPaths(provider) {
		ok, err := projectCredentialFile(provider, src, dst, rel, cred)
		if err != nil {
			return err
		}
		if ok {
			found = true
		}
	}
	if require && len(CredentialRelPaths(provider)) > 0 && !found {
		return classified(provider, "auth-source", AuthenticationRequired, "subscription authentication is required")
	}
	return nil
}

// PersistCredentials writes refreshed credential files from runtimeAuth into durable.
func PersistCredentials(provider, runtimeAuth, durable string) error {
	if durable == "" || runtimeAuth == "" {
		return classified(provider, "auth-source", LaunchFailed, "subscription auth source is absent")
	}
	if err := requireRealDir(runtimeAuth); err != nil {
		return classified(provider, "auth-source", LaunchFailed, persistMessage(err))
	}
	if err := requireRealDir(durable); err != nil {
		return classified(provider, "auth-source", LaunchFailed, persistMessage(err))
	}
	found := false
	for _, rel := range CredentialRelPaths(provider) {
		copied, err := persistCredentialFile(provider, runtimeAuth, durable, rel)
		if err != nil {
			return err
		}
		if copied {
			found = true
		}
	}
	if len(CredentialRelPaths(provider)) > 0 && !found {
		if provider == Claude {
			return nil
		}
		return classified(provider, "auth-source", LaunchFailed, "refreshed credentials are absent")
	}
	return nil
}

// HasRequiredCredentials reports whether durable contains a usable credential file.
func HasRequiredCredentials(provider, durable string) bool {
	for _, rel := range CredentialRelPaths(provider) {
		if _, err := confinedCredentialPath(durable, rel); err == nil {
			return true
		}
	}
	return false
}

// CredentialDigest observes a native login without exposing its credential.
// Missing or empty files are normal while the native login is still writing.
func CredentialDigest(provider, root string) (string, error) {
	for _, rel := range CredentialRelPaths(provider) {
		body, err := readConfinedCredential(root, rel)
		if errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) {
			continue
		}
		if err != nil {
			return "", classified(provider, "auth", LaunchFailed, credentialMessage(err, "authentication state could not be verified"))
		}
		sum := sha256.Sum256(body)
		zero(body)
		return fmt.Sprintf("%x", sum), nil
	}
	return "", nil
}

func projectCredentialFile(provider, src, dst, rel string, cred *syscall.Credential) (bool, error) {
	_, err := confinedCredentialPath(src, rel)
	if errors.Is(err, errCredentialMissing) {
		return false, nil
	}
	if err != nil {
		return false, classified(provider, "runtime", LaunchFailed, credentialMessage(err, "subscription auth state could not be projected"))
	}
	body, err := readConfinedCredential(src, rel)
	if err != nil {
		return false, classified(provider, "runtime", LaunchFailed, credentialMessage(err, "subscription auth state could not be projected"))
	}
	if err := writeConfinedFile(dst, rel, body, cred); err != nil {
		zero(body)
		return false, classified(provider, "runtime", LaunchFailed, "subscription auth state could not be projected")
	}
	zero(body)
	return true, nil
}

func persistCredentialFile(provider, runtimeAuth, durable, rel string) (bool, error) {
	_, err := confinedCredentialPath(runtimeAuth, rel)
	if errors.Is(err, errCredentialMissing) {
		return false, nil
	}
	if err != nil {
		return false, classified(provider, "auth-source", LaunchFailed, persistMessage(err))
	}
	body, err := readConfinedCredential(runtimeAuth, rel)
	if err != nil {
		return false, classified(provider, "auth-source", LaunchFailed, persistMessage(err))
	}
	if err := writeConfinedFile(durable, rel, body, nil); err != nil {
		zero(body)
		return false, classified(provider, "auth-source", LaunchFailed, "refreshed credentials could not be persisted")
	}
	zero(body)
	return true, nil
}

func persistMessage(err error) string {
	return credentialMessage(err, "refreshed credentials could not be persisted")
}

func credentialMessage(err error, fallback string) string {
	switch {
	case errors.Is(err, errCredentialSymlink):
		return "credential path contains an unsafe symlink"
	case errors.Is(err, errCredentialNotRegular):
		return "credential file is not a regular file"
	case errors.Is(err, errCredentialEmpty):
		return "credential file is empty"
	case errors.Is(err, errCredentialTooLarge):
		return "credential file exceeds size limit"
	case errors.Is(err, errCredentialPath):
		return "credential path is invalid"
	default:
		return fallback
	}
}

func confinedCredentialPath(root, rel string) (string, error) {
	if err := requireRealDir(root); err != nil {
		if os.IsNotExist(err) {
			return "", errCredentialMissing
		}
		return "", err
	}
	if rel == "" || filepath.IsAbs(rel) {
		return "", errCredentialPath
	}
	parts := strings.Split(rel, "/")
	full := root
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errCredentialPath
		}
		full = filepath.Join(full, part)
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				return "", errCredentialMissing
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errCredentialSymlink
		}
		last := i == len(parts)-1
		if !last {
			if !info.IsDir() {
				return "", errCredentialNotRegular
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return "", errCredentialNotRegular
		}
		if info.Size() == 0 {
			return "", errCredentialEmpty
		}
		if info.Size() > maxCredentialBytes {
			return "", errCredentialTooLarge
		}
		return full, nil
	}
	return "", errCredentialPath
}

func requireRealDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errCredentialSymlink
	}
	if !info.IsDir() {
		return errCredentialNotRegular
	}
	return nil
}

func readConfinedCredential(root, rel string) ([]byte, error) {
	if _, err := confinedCredentialPath(root, rel); err != nil {
		return nil, err
	}
	// Anchor resolution so a child swapping an intermediate directory cannot
	// redirect the privileged reader outside the task-local credential tree.
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	dir, err := parent.OpenRoot(filepath.Base(root))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, err := dir.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return readCredentialFile(f)
}

func readConfinedFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return readCredentialFile(f)
}

func readCredentialFile(f *os.File) ([]byte, error) {
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errCredentialNotRegular
	}
	if info.Size() == 0 {
		return nil, errCredentialEmpty
	}
	if info.Size() > maxCredentialBytes {
		return nil, errCredentialTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxCredentialBytes {
		zero(body)
		return nil, errCredentialTooLarge
	}
	if len(body) == 0 {
		return nil, errCredentialEmpty
	}
	return body, nil
}

func writeConfinedFile(root, rel string, body []byte, cred *syscall.Credential) error {
	if err := requireRealDir(root); err != nil {
		return err
	}
	dir := root
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." || part == ".." {
			return errCredentialPath
		}
		dir = filepath.Join(dir, part)
		if err := os.MkdirAll(dir, credentialDirMode); err != nil {
			return err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errCredentialSymlink
		}
		if err := applyCredential(dir, cred); err != nil {
			return err
		}
	}
	return atomicReplaceFile(filepath.Join(root, rel), body, credentialFileMode, cred)
}

func atomicReplaceFile(dest string, body []byte, mode os.FileMode, cred *syscall.Credential) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, credentialDirMode); err != nil {
		return err
	}
	if err := requireRealDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, atomicReplacePattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := applyCredential(tmpName, cred); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	ok = true
	return applyCredential(dest, cred)
}
