package reviewer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const (
	credentialGenerationFile = ".mar-current"
	credentialGenerationsDir = ".mar-generations"
)

// ResolveCredentials pins an invocation to one credential generation. A store
// without a generation marker uses its root directory until its first sign-in
// or disconnect.
// Native writers receive this real directory, never a mutable current symlink.
func ResolveCredentials(root string) (string, error) {
	if err := requireRealDir(root); err != nil {
		return "", err
	}
	file, err := os.OpenFile(filepath.Join(root, credentialGenerationFile), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		return root, nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		return "", errCredentialPath
	}
	body, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil {
		return "", err
	}
	id := string(body)
	if !validGenerationID(id) {
		return "", errCredentialPath
	}
	dir := filepath.Join(root, credentialGenerationsDir, id)
	if err := requireRealDir(filepath.Dir(dir)); err != nil {
		return "", err
	}
	if err := requireRealDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// CurrentCredentials publishes a sign-in into a new credential generation, makes
// it current and returns its directory. Earlier invocations stay pinned to the
// generation they started with, so their refreshes cannot replace the new
// account. The lock covers only this publication, never a model invocation or
// the browser approval wait, so a disconnect or another sign-in may have changed
// the generation since this one pinned it; then nothing is published.
func CurrentCredentials(ctx context.Context, provider, root, pinned string, validate func() error, publish func(dir string) error) (string, error) {
	var created string
	err := credentialStoreLock(ctx, root, func() error {
		current, err := ResolveCredentials(root)
		if err != nil {
			return err
		}
		if current != pinned {
			return classified(provider, "auth-source", AuthenticationRequired, "this provider was disconnected or connected again while sign-in was in progress, so this sign-in was not saved; check the provider in Connections and connect it again if needed")
		}
		if err := validate(); err != nil {
			return err
		}
		dir, err := createGeneration(root)
		if err != nil {
			return signInSaveError(provider, err)
		}
		if err := publish(dir); err != nil {
			return errors.Join(err, os.RemoveAll(dir))
		}
		if err := activateGeneration(root, dir); err != nil {
			return errors.Join(signInSaveError(provider, err), os.RemoveAll(dir))
		}
		created = dir
		// The new account is already active, so a failed sweep cannot fail the
		// sign-in. Retired copies stay inactive until the next sweep.
		if err := sweepCredentials(provider, root, pinned, dir); err != nil {
			slog.ErrorContext(ctx, "retired_credentials_sweep_failed", "provider", provider,
				"detail", credentialMessage(err, "MAR could not remove the previous sign-in from the provider sign-in storage"), logctx.CauseOf(err).Attr(),
				"action", "No action is needed now: the new sign-in is active, and MAR removes the old one the next time this provider is connected or disconnected. If this repeats, check the provider sign-in storage in AWS.")
		}
		return nil
	})
	return created, err
}

func signInSaveError(provider string, err error) error {
	return &Error{Provider: provider, Phase: "auth-source", Classification: LaunchFailed, Message: credentialMessage(err, signInSaveFailure), Cause: err}
}

// DisconnectCredentials removes exactly the supported credential files and
// immediately changes the generation used by new work. Old native refreshes can
// address only their retired generation and cannot restore the active account.
// Each disconnect also sweeps every retired generation, so a refresh written
// there after an earlier sweep is removed by the next one. A native
// process still running may write again after the sweep; that copy lasts until
// its task releases the generation or the next sweep. Disconnect does not
// revoke the provider's remote session or wait for active reviews.
func DisconnectCredentials(ctx context.Context, provider, root string) error {
	if len(CredentialRelPaths(provider)) == 0 {
		return errCredentialPath
	}
	return credentialStoreLock(ctx, root, func() error {
		old, err := ResolveCredentials(root)
		if err != nil {
			return err
		}
		dir, err := createGeneration(root)
		if err != nil {
			return err
		}
		// A partial deletion is a visible failure. Keep the old binding until
		// deletion succeeds so a retry cleans the same credential set.
		if err := sweepCredentials(provider, root, old, dir); err != nil {
			return err
		}
		return activateGeneration(root, dir)
	})
}

// createGeneration adds an empty generation that is not current yet.
func createGeneration(root string) (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	parent := filepath.Join(root, credentialGenerationsDir)
	if err := os.MkdirAll(parent, credentialDirMode); err != nil {
		return "", err
	}
	if err := requireRealDir(parent); err != nil {
		return "", err
	}
	dir := filepath.Join(parent, hex.EncodeToString(token[:]))
	return dir, os.Mkdir(dir, credentialDirMode)
}

func activateGeneration(root, dir string) error {
	return atomicReplaceFile(filepath.Join(root, credentialGenerationFile), []byte(filepath.Base(dir)), credentialFileMode, nil)
}

// sweepCredentials removes the supported credential files from the store root,
// the previous generation and every other generation except keep.
func sweepCredentials(provider, root, previous, keep string) error {
	retired, err := retiredGenerations(filepath.Dir(keep), filepath.Base(keep))
	if err != nil {
		return err
	}
	for _, dir := range append([]string{root, previous}, retired...) {
		if err := removeCredentialFiles(provider, dir); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseRetiredCredentials removes the supported credential files from the
// generation an invocation pinned once that generation is no longer current.
// Call it only after the invocation's native processes have exited. It is a
// no-op for the current generation, so it never touches a connected account.
func ReleaseRetiredCredentials(ctx context.Context, provider, root, pinned string) error {
	if len(CredentialRelPaths(provider)) == 0 {
		return errCredentialPath
	}
	return credentialStoreLock(ctx, root, func() error {
		current, err := ResolveCredentials(root)
		if err != nil {
			return err
		}
		if current == pinned {
			return nil
		}
		if pinned != root {
			parent := filepath.Join(root, credentialGenerationsDir)
			if filepath.Dir(pinned) != parent || !validGenerationID(filepath.Base(pinned)) {
				return errCredentialPath
			}
			if err := requireRealDir(parent); err != nil {
				return err
			}
		}
		return removeCredentialFiles(provider, pinned)
	})
}

// retiredGenerations lists real generation directories other than keep. Other
// names are not generations and are left untouched. A generation-named entry
// that is not a real directory is unsafe and fails the operation.
func retiredGenerations(parent, keep string) ([]string, error) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		name := entry.Name()
		if name == keep || !validGenerationID(name) {
			continue
		}
		dir := filepath.Join(parent, name)
		if err := requireRealDir(dir); err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func validGenerationID(id string) bool {
	decoded, err := hex.DecodeString(id)
	return err == nil && len(decoded) == 16 && strings.ToLower(id) == id
}

func removeCredentialFiles(provider, dir string) error {
	for _, rel := range CredentialRelPaths(provider) {
		if err := removeConfinedCredential(dir, rel); err != nil {
			return err
		}
	}
	return nil
}

// credentialStoreRoot returns the store holding a directory that
// ResolveCredentials returned. Every task sharing that store locks this root.
func credentialStoreRoot(pinned string) string {
	pinned = filepath.Clean(pinned)
	parent := filepath.Dir(pinned)
	if filepath.Base(parent) == credentialGenerationsDir && validGenerationID(filepath.Base(pinned)) {
		return filepath.Dir(parent)
	}
	return pinned
}

func credentialStoreLock(ctx context.Context, root string, work func() error) error {
	if err := requireRealDir(root); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(root, ".mar-lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, credentialFileMode)
	if err != nil {
		return err
	}
	defer file.Close()
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return work()
}
