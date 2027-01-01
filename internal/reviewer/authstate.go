package reviewer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	credentialFileMode   = 0o600
	credentialDirMode    = 0o700
	maxCredentialBytes   = 1 << 20
	claudeCredentialsRel = ".credentials.json"
	// credentialSaveTimeout bounds the wait for the store lock, which is held
	// only while another task replaces or removes credential files.
	// CompletionReserve includes it.
	credentialSaveTimeout = 10 * time.Second
)

const (
	privateFolderFailure = "MAR could not create a private work folder for this run; check the task's disk space and permissions"
	signInRequired       = "sign-in is required; connect or reconnect this provider in Connections"
	signInReadFailure    = "MAR could not read this provider's saved sign-in; check the provider sign-in storage in AWS"
	signInSaveFailure    = "MAR could not save this provider's sign-in; check the provider sign-in storage in AWS, then reconnect it in Connections"
	signInUpdateFailure  = "MAR could not confirm that this provider's updated sign-in was saved for later reviews; reconnect this provider in Connections"
	signInSetupFailure   = "MAR could not prepare this provider's sign-in for the run; check the task's disk space and permissions"
)

var (
	errCredentialMissing    = errors.New("credential file is absent")
	errCredentialSymlink    = errors.New("credential path contains an unsafe symlink")
	errCredentialNotRegular = errors.New("credential file is not a regular file")
	errCredentialEmpty      = errors.New("credential file is empty")
	errCredentialIncomplete = errors.New("credential file is incomplete")
	errCredentialTooLarge   = errors.New("credential file exceeds size limit")
	errCredentialPath       = errors.New("credential path is invalid")
	errCredentialSignedOut  = errors.New("credential file has lost its refresh token")
)

// CredentialRelPaths is the exact durable credential set for a provider.
func CredentialRelPaths(provider string) []string {
	switch provider {
	case Codex, Grok, Muse:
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

// CredentialRelPath is the one credential file that root's layout makes
// authoritative. Antigravity's nested profile directory, when present, takes
// precedence over the flat token.
func CredentialRelPath(provider, root string) string {
	if provider == Antigravity {
		return filepath.Join(antigravityProfileRel(root), antigravityOAuthTokenName)
	}
	if rels := CredentialRelPaths(provider); len(rels) > 0 {
		return rels[0]
	}
	return ""
}

// The pinned Codex and Muse CLIs write through links, making rotated tokens
// available immediately. A CLI that refreshes by rename needs a private copy.
func writesThroughLink(provider string) bool {
	return provider == Codex || provider == Muse
}

type projectedCredential struct {
	rel    string
	digest string // Last copied or saved content. Empty for links and absent files.
}

type invocationRuntime struct {
	projectedRuntime
	provider        string
	durable         string
	credential      *syscall.Credential
	correlation     []any
	environmentAuth bool
}

func openInvocation(provider string, cfg Config) (invocationRuntime, error) {
	runtime, durable, err := projectCredentialRuntime(provider, cfg, false)
	if err != nil {
		return invocationRuntime{}, err
	}
	inv := invocationRuntime{
		projectedRuntime: runtime, provider: provider, durable: durable,
		credential: cfg.Credential, environmentAuth: provider == Claude && cfg.ClaudeOAuthToken != "",
	}
	if cfg.Evidence != nil {
		inv.correlation = cfg.Evidence.correlation()
	}
	return inv, cfg.Evidence.trackCredentials(runtime.Root, runtime.Auth)
}

// checkAuth saves private refreshes and checks the store before retry or exit.
func (inv invocationRuntime) checkAuth() error { return inv.checkAuthWith(context.Background(), true) }

// checkAuthWith leaves private copies unsaved without proof that the native
// process stopped, because that process may still be writing them.
func (inv invocationRuntime) checkAuthWith(ctx context.Context, stopped bool) error {
	if inv.environmentAuth {
		return nil
	}
	if inv.durable == "" || inv.Auth == "" {
		return classified(inv.provider, "auth-source", LaunchFailed, "MAR could not find the storage for this provider's sign-in; check the task's storage mount in AWS")
	}
	verified := false
	for i := range inv.credentials {
		given := &inv.credentials[i]
		if writesThroughLink(inv.provider) {
			// The shared file may have changed since this CLI last read it, so a
			// file that replaced the link cannot be ordered against it.
			target, err := os.Readlink(filepath.Join(inv.Auth, given.rel))
			if err != nil || target != filepath.Join(inv.durable, given.rel) {
				return classified(inv.provider, "auth-source", LaunchFailed, signInUpdateFailure)
			}
			continue
		}
		if !stopped {
			if ctx == nil {
				ctx = context.Background()
			}
			slog.WarnContext(ctx, "credential_refresh_save_skipped",
				append([]any{"provider", inv.provider, "reason", "termination_unconfirmed"}, inv.correlation...)...)
			break
		}
		saved, err := inv.saveRefreshedCredential(given)
		if err != nil {
			return err
		}
		verified = verified || saved
	}
	if verified {
		return nil
	}
	return inv.verifySharedCredentials()
}

// verifySharedCredentials confirms the store holds a usable authoritative
// credential. Antigravity serializes layout resolution and read with the sweep
// after a sign-in or disconnect, so a partly removed layout is never observed.
func (inv invocationRuntime) verifySharedCredentials() error {
	read := func() error {
		digest, err := CredentialDigest(inv.provider, inv.durable)
		if err != nil {
			return err
		}
		if digest == "" {
			return sharedCredentialsMissing(inv.provider)
		}
		return nil
	}
	if inv.provider != Antigravity {
		return read()
	}
	ctx, cancel := context.WithTimeout(context.Background(), credentialSaveTimeout)
	defer cancel()
	err := credentialStoreLock(ctx, credentialStoreRoot(inv.durable), read)
	if os.IsNotExist(err) {
		return sharedCredentialsMissing(inv.provider)
	}
	var classifiedErr *Error
	if err != nil && !errors.As(err, &classifiedErr) {
		return &Error{Provider: inv.provider, Phase: "auth-source", Classification: LaunchFailed, Message: credentialMessage(err, signInReadFailure), Cause: err}
	}
	return err
}

func sharedCredentialsMissing(provider string) error {
	return classified(provider, "auth-source", AuthenticationRequired, "this provider's saved sign-in is missing or empty; reconnect it in Connections")
}

// Save only over the version this invocation received. File times cannot
// order refreshes across containers, so the first save wins. A new sign-in or
// disconnect removes that version, so a later save fails.
// Reports true when the shared store's authoritative credential was verified
// under the lock, so checkAuth stays within CompletionReserve's single lock wait.
func (inv invocationRuntime) saveRefreshedCredential(given *projectedCredential) (bool, error) {
	// The native CLI controls every directory below the invocation root.
	var refreshed []byte
	private, err := filepath.Rel(inv.Root, filepath.Join(inv.Auth, given.rel))
	if err == nil {
		refreshed, err = readConfinedCredential(inv.Root, private)
	}
	if given.digest == "" && errors.Is(err, errCredentialMissing) {
		return false, nil // None was given and none was written.
	}
	if err != nil {
		// credentialMessage describes the saved sign-in, which is unchanged here.
		return false, &Error{Provider: inv.provider, Phase: "auth-source", Classification: LaunchFailed, Message: signInUpdateFailure, Cause: err}
	}
	defer zero(refreshed)
	digest := credentialDigest(refreshed)
	if digest == given.digest {
		return false, nil
	}
	// A cancelled review must still save its refresh, so this wait has its own bound.
	ctx, cancel := context.WithTimeout(context.Background(), credentialSaveTimeout)
	defer cancel()
	err = credentialStoreLock(ctx, credentialStoreRoot(inv.durable), func() error {
		rel := CredentialRelPath(inv.provider, inv.durable)
		shared, err := readConfinedCredential(inv.durable, rel)
		if err != nil {
			return err
		}
		defer zero(shared)
		if rel != given.rel {
			slog.Info("credential_refresh_superseded", append([]any{"provider", inv.provider}, inv.correlation...)...)
			return nil
		}
		switch credentialDigest(shared) {
		case given.digest:
			// Claude blanks its tokens when a refresh is rejected, for example
			// because another review already used the same refresh token.
			if hasRefreshToken(inv.provider, shared) && !hasRefreshToken(inv.provider, refreshed) {
				return errCredentialSignedOut
			}
			if err := writeConfinedFile(inv.durable, given.rel, refreshed, inv.credential); err != nil {
				return err
			}
		case digest: // Another invocation saved the same refresh.
		default:
			slog.Info("credential_refresh_superseded", append([]any{"provider", inv.provider}, inv.correlation...)...)
			return nil
		}
		given.digest = digest
		return nil
	})
	if os.IsNotExist(err) || errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) {
		return false, sharedCredentialsMissing(inv.provider)
	}
	if err != nil {
		return false, &Error{Provider: inv.provider, Phase: "auth-source", Classification: LaunchFailed, Message: credentialMessage(err, signInSaveFailure), Cause: err}
	}
	return true, nil
}

// hasRefreshToken checks the field that provider's own CLI refreshes with.
func hasRefreshToken(provider string, body []byte) bool {
	object, field := "token", "refresh_token" // Antigravity
	if provider == Claude {
		object, field = "claudeAiOauth", "refreshToken"
	}
	var saved, tokens map[string]json.RawMessage
	return json.Unmarshal(body, &saved) == nil && json.Unmarshal(saved[object], &tokens) == nil && jsonRawString(tokens[field]) != ""
}

func (inv invocationRuntime) finish(runErr error) error {
	return CombineRunAuthCheck(runErr, inv.checkAuth())
}

// CombineRunAuthCheck preserves both native and shared-storage failures.
func CombineRunAuthCheck(runErr, authErr error) error {
	if authErr == nil {
		return runErr
	}
	if runErr == nil {
		return authErr
	}
	return errors.Join(runErr, authErr)
}

func projectCredentialRuntime(provider string, cfg Config, login bool) (projectedRuntime, string, error) {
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
	if provider == Muse {
		auth = filepath.Join(root, "muse")
	}
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(root, credentialDirMode); err != nil {
		return projectedRuntime{}, "", classified(provider, "runtime", LaunchFailed, privateFolderFailure)
	}
	if err := applyCredential(root, cfg.Credential); err != nil {
		return projectedRuntime{}, "", classified(provider, "runtime", LaunchFailed, "MAR could not set permissions on this run's private work folder; check the task's disk space and permissions")
	}
	for _, dir := range []string{home, auth, work} {
		if err := resetPrivateDir(dir, cfg.Credential); err != nil {
			return projectedRuntime{}, "", classified(provider, "runtime", LaunchFailed, privateFolderFailure)
		}
	}
	if provider == Antigravity {
		_ = os.RemoveAll(filepath.Join(root, "home-retry"))
		_ = os.RemoveAll(filepath.Join(root, "auth-retry"))
	}
	if provider == Antigravity && !login {
		if err := installAntigravitySecret(durable, cfg.Credential); err != nil {
			return projectedRuntime{}, "", &Error{Provider: provider, Phase: "auth-source", Classification: LaunchFailed, Message: credentialMessage(err, "MAR could not prepare Antigravity's saved sign-in; check the provider sign-in storage in AWS"), Cause: err}
		}
	}
	// Codex device login deletes auth.json before acquiring a new credential.
	// Do not give any native login a shared link or an existing credential to
	// revoke. Only successful login completion publishes its new credential.
	var given []projectedCredential
	if !login && !(provider == Claude && cfg.ClaudeOAuthToken != "") {
		given, err = shareCredentials(provider, durable, auth, cfg.Credential)
		if err != nil {
			return projectedRuntime{}, "", err
		}
	}
	return projectedRuntime{Root: root, Home: home, Auth: auth, Work: work, credentials: given}, durable, nil
}

// shareCredentials projects only the authoritative credential file into the
// private native home.
func shareCredentials(provider, durable, auth string, cred *syscall.Credential) ([]projectedCredential, error) {
	var (
		rel    string
		shared []byte
		err    error
	)
	read := func() error {
		rel = CredentialRelPath(provider, durable)
		if rel == "" {
			return errCredentialMissing
		}
		shared, err = readConfinedCredential(durable, rel)
		return err
	}
	if provider == Antigravity {
		ctx, cancel := context.WithTimeout(context.Background(), credentialSaveTimeout)
		defer cancel()
		err = credentialStoreLock(ctx, credentialStoreRoot(durable), read)
	} else {
		err = read()
	}
	if os.IsNotExist(err) || errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) {
		return nil, classified(provider, "auth-source", AuthenticationRequired, signInRequired)
	}
	if err != nil {
		return nil, classified(provider, "auth-source", LaunchFailed, credentialMessage(err, signInReadFailure))
	}
	defer zero(shared)
	if provider == Grok {
		return nil, nil // GROK_AUTH_PATH points directly into the shared directory.
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(auth, rel)), credentialDirMode); err != nil {
		return nil, classified(provider, "runtime", LaunchFailed, signInSetupFailure)
	}
	if err := applyCredential(filepath.Dir(filepath.Join(auth, rel)), cred); err != nil {
		return nil, classified(provider, "runtime", LaunchFailed, signInSetupFailure)
	}
	credential := projectedCredential{rel: rel}
	if writesThroughLink(provider) {
		if err := os.Symlink(filepath.Join(durable, rel), filepath.Join(auth, rel)); err != nil {
			return nil, classified(provider, "runtime", LaunchFailed, signInSetupFailure)
		}
	} else {
		if err := writeConfinedFile(auth, rel, shared, cred); err != nil {
			return nil, classified(provider, "runtime", LaunchFailed, signInSetupFailure)
		}
		credential.digest = credentialDigest(shared)
	}
	return []projectedCredential{credential}, nil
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

// candidateCredentialRels returns the paths to inspect in a live login
// directory. Antigravity checks nested first, then flat so an incidental
// antigravity-cli directory created during sign-in does not hide a flat token.
func candidateCredentialRels(provider string) []string {
	if provider == Antigravity {
		return []string{
			filepath.Join("antigravity-cli", antigravityOAuthTokenName),
			antigravityOAuthTokenName,
		}
	}
	return CredentialRelPaths(provider)
}

// projectCredentials copies only the single published credential from src into
// dst and removes any alternate credential layout from dst.
func projectCredentials(provider, src, dst string, require bool, cred *syscall.Credential) error {
	if err := os.MkdirAll(dst, credentialDirMode); err != nil {
		return classified(provider, "runtime", LaunchFailed, privateFolderFailure)
	}
	if err := applyCredential(dst, cred); err != nil {
		return classified(provider, "runtime", LaunchFailed, privateFolderFailure)
	}
	present := make(map[string]bool, 1)
	var copiedRel string
	for _, rel := range candidateCredentialRels(provider) {
		ok, err := projectCredentialFile(provider, src, dst, rel, cred)
		if err != nil {
			return err
		}
		if ok {
			present[rel] = true
			copiedRel = rel
			break
		}
	}
	if require && len(CredentialRelPaths(provider)) > 0 && len(present) == 0 {
		return classified(provider, "auth-source", AuthenticationRequired, signInRequired)
	}
	if len(present) == 0 {
		return nil
	}
	if err := removeAbsentCredentials(dst, CredentialRelPaths(provider), present); err != nil {
		return classified(provider, "runtime", LaunchFailed, credentialMessage(err, signInSaveFailure))
	}
	// If a non-empty profile directory kept another layout authoritative in dst,
	// place the published credential there instead of leaving it shadowed or
	// deleting unrelated files.
	if active := CredentialRelPath(provider, dst); active != "" && active != copiedRel {
		ok, err := projectCredentialFileTo(provider, src, copiedRel, dst, active, cred)
		if err != nil {
			return err
		}
		if !ok {
			return classified(provider, "runtime", LaunchFailed, signInSaveFailure)
		}
		if err := removeConfinedCredential(dst, copiedRel); err != nil {
			return classified(provider, "runtime", LaunchFailed, credentialMessage(err, signInSaveFailure))
		}
	}
	return nil
}

func removeAbsentCredentials(dst string, rels []string, present map[string]bool) error {
	for _, rel := range rels {
		if present[rel] {
			continue
		}
		if err := removeConfinedCredential(dst, rel); err != nil {
			return err
		}
	}
	return nil
}

// HasRequiredCredentials reports whether durable contains a usable credential file.
func HasRequiredCredentials(provider, durable string) bool {
	_, err := confinedCredentialPath(durable, CredentialRelPath(provider, durable))
	return err == nil
}

// CredentialDigest observes the store's authoritative credential without
// exposing it. Missing or empty files return an empty digest.
func CredentialDigest(provider, root string) (string, error) {
	body, err := readConfinedCredential(root, CredentialRelPath(provider, root))
	if errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) {
		return "", nil
	}
	if err != nil {
		return "", classified(provider, "auth", LaunchFailed, credentialMessage(err, signInReadFailure))
	}
	digest := credentialDigest(body)
	zero(body)
	return digest, nil
}

// LoginCredentialDigest observes a private login directory without exposing its
// credential. Unlike CredentialDigest on the shared store, it checks every
// supported layout so an incidental profile directory created during sign-in
// does not hide a flat token.
func LoginCredentialDigest(provider, root string) (string, error) {
	for _, rel := range candidateCredentialRels(provider) {
		body, err := readConfinedCredential(root, rel)
		if errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) {
			continue
		}
		if err != nil {
			return "", classified(provider, "auth", LaunchFailed, credentialMessage(err, signInReadFailure))
		}
		digest := credentialDigest(body)
		zero(body)
		return digest, nil
	}
	return "", nil
}

func credentialDigest(body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func projectCredentialFile(provider, src, dst, rel string, cred *syscall.Credential) (bool, error) {
	return projectCredentialFileTo(provider, src, rel, dst, rel, cred)
}

func projectCredentialFileTo(provider, src, srcRel, dst, dstRel string, cred *syscall.Credential) (bool, error) {
	_, err := confinedCredentialPath(src, srcRel)
	if errors.Is(err, errCredentialMissing) {
		return false, nil
	}
	if err != nil {
		return false, classified(provider, "runtime", LaunchFailed, credentialMessage(err, signInSaveFailure))
	}
	body, err := readConfinedCredential(src, srcRel)
	if err != nil {
		return false, classified(provider, "runtime", LaunchFailed, credentialMessage(err, signInSaveFailure))
	}
	if err := writeConfinedFile(dst, dstRel, body, cred); err != nil {
		zero(body)
		return false, classified(provider, "runtime", LaunchFailed, credentialMessage(err, signInSaveFailure))
	}
	zero(body)
	return true, nil
}

func credentialMessage(err error, fallback string) string {
	switch {
	case errors.Is(err, errCredentialSymlink):
		return "this provider's saved sign-in contains an unexpected file link, so MAR did not use it; check the provider sign-in storage in AWS"
	case errors.Is(err, errCredentialNotRegular):
		return "this provider's saved sign-in is not a regular file; check the provider sign-in storage in AWS"
	case errors.Is(err, errCredentialEmpty):
		return "this provider's saved sign-in is empty; reconnect it in Connections"
	case errors.Is(err, errCredentialTooLarge):
		return "this provider's saved sign-in is larger than MAR accepts; reconnect it in Connections"
	case errors.Is(err, errCredentialPath):
		return "this provider's saved sign-in location is invalid; check the provider sign-in storage in AWS"
	case errors.Is(err, errCredentialSignedOut):
		return signInUpdateFailure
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
	// Refuse a symlink at every component from root down, so a child swapping a
	// directory after the check above cannot redirect the privileged reader.
	root = filepath.Clean(root)
	parts := strings.Split(rel, "/")
	// A Docker file mount may live directly under /, which has no parent entry.
	if root != string(os.PathSeparator) {
		parts = append([]string{filepath.Base(root)}, parts...)
	}
	f, err := os.Open(filepath.Dir(root))
	if err != nil {
		return nil, err
	}
	for i, part := range parts {
		next, err := openDiagnosticAt(f, part, i < len(parts)-1)
		f.Close()
		if err != nil {
			return nil, err
		}
		f = next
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

func removeConfinedCredential(root, rel string) error {
	if err := requireRealDir(root); err != nil {
		return err
	}
	if rel == "" || filepath.IsAbs(rel) {
		return errCredentialPath
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return errCredentialPath
		}
	}
	full := root
	for i, part := range parts {
		full = filepath.Join(full, part)
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				break // Still drop a profile directory left empty.
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errCredentialSymlink
		}
		last := i == len(parts)-1
		if !last {
			if !info.IsDir() {
				return errCredentialNotRegular
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return errCredentialNotRegular
		}
		if err := os.Remove(full); err != nil {
			return err
		}
	}
	dir := filepath.Dir(filepath.Join(root, rel))
	for dir != root && strings.HasPrefix(dir, root+string(os.PathSeparator)) {
		info, err := os.Lstat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil
		}
		if err := os.Remove(dir); err != nil {
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				return nil
			}
			return err
		}
		dir = filepath.Dir(dir)
	}
	return nil
}

// The native UID can swap directories during a write. Pin the root and each
// child with O_NOFOLLOW before creating files or changing ownership.
func writeConfinedFile(root, rel string, body []byte, cred *syscall.Credential) error {
	if !fs.ValidPath(rel) || rel == "." {
		return errCredentialPath
	}
	dir, err := openCredentialRoot(root)
	if err != nil {
		return err
	}
	defer func() { dir.Close() }()
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := openCredentialDirAt(int(dir.Fd()), part, true)
		if err != nil {
			return err
		}
		dir.Close()
		dir = next
		if err := chownFile(dir, cred); err != nil {
			return err
		}
	}
	return replaceFileAt(dir, parts[len(parts)-1], body, credentialFileMode, cred)
}

// atomicReplaceFile trusts every directory above the one holding dest. Use
// writeConfinedFile for a file inside a credential generation.
func atomicReplaceFile(dest string, body []byte, mode os.FileMode, cred *syscall.Credential) error {
	dir, err := openCredentialDirAt(unix.AT_FDCWD, filepath.Dir(dest), true)
	if err != nil {
		return err
	}
	defer dir.Close()
	return replaceFileAt(dir, filepath.Base(dest), body, mode, cred)
}

// openCredentialRoot opens a credential directory. The native UID owns the
// store, so a generation is reached from the store one directory at a time.
func openCredentialRoot(root string) (*os.File, error) {
	root = filepath.Clean(root)
	store := credentialStoreRoot(root)
	dir, err := openCredentialDirAt(unix.AT_FDCWD, store, false)
	if err != nil || store == root {
		return dir, err
	}
	for _, name := range []string{credentialGenerationsDir, filepath.Base(root)} {
		next, err := openCredentialDirAt(int(dir.Fd()), name, false)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func openCredentialDirAt(parent int, name string, create bool) (*os.File, error) {
	if create {
		if err := unix.Mkdirat(parent, name, credentialDirMode); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, &os.PathError{Op: "mkdir", Path: name, Err: err}
		}
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return os.NewFile(uintptr(fd), name), nil
	}
	// O_DIRECTORY can report ENOTDIR for both symlinks and regular files.
	kind, statErr := fileTypeAt(parent, name)
	switch {
	case statErr != nil || kind == unix.S_IFDIR:
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	case kind == unix.S_IFLNK:
		return nil, errCredentialSymlink
	default:
		return nil, errCredentialNotRegular
	}
}

func fileTypeAt(dir int, name string) (uint32, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, err
	}
	return uint32(st.Mode) & unix.S_IFMT, nil
}

func replaceFileAt(dir *os.File, name string, body []byte, mode os.FileMode, cred *syscall.Credential) (err error) {
	dirFD := int(dir.Fd())
	// Rename never follows the target. Reject an existing link instead of replacing it.
	if kind, err := fileTypeAt(dirFD, name); err == nil && kind == unix.S_IFLNK {
		return errCredentialSymlink
	} else if err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "stat", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	tmpName := ".auth-" + rand.Text() + ".tmp"
	tmpPath := filepath.Join(dir.Name(), tmpName)
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, credentialFileMode)
	if err != nil {
		return &os.PathError{Op: "open", Path: tmpPath, Err: err}
	}
	tmp := os.NewFile(uintptr(fd), tmpPath)
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
	}()
	if _, err := tmp.Write(body); err != nil {
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		return err
	}
	if err := chownFile(tmp, cred); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, name); err != nil {
		return &os.LinkError{Op: "rename", Old: tmpPath, New: filepath.Join(dir.Name(), name), Err: err}
	}
	return nil
}

func chownFile(f *os.File, cred *syscall.Credential) error {
	if cred == nil {
		return nil
	}
	return f.Chown(int(cred.Uid), int(cred.Gid))
}
