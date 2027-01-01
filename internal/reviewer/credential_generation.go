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
// without a generation marker uses its root until sign-in or disconnect.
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

// CurrentCredentials publishes a login only if no sign-in or disconnect has
// superseded it. Earlier invocations can refresh only their own generation.
func CurrentCredentials(ctx context.Context, provider, pinned, candidate string, runErr error, publish func(dir string) error) (string, error) {
	root := credentialStoreRoot(pinned)
	var published string
	err := credentialStoreLock(ctx, root, func() error {
		current, err := ResolveCredentials(root)
		if err != nil {
			return err
		}
		if current != pinned {
			return classified(provider, "auth-source", AuthenticationRequired, "the provider connection changed during sign-in, so this sign-in was not saved; check Connections and try again if needed")
		}
		if runErr != nil {
			return runErr
		}
		if err := validateLogin(provider, candidate); err != nil {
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
			// EFS can apply the rename and still report an error. Removing the
			// generation the marker names would break every later use of the store.
			active, cleanupErr := ResolveCredentials(root)
			if cleanupErr == nil && active != dir {
				cleanupErr = os.RemoveAll(dir)
			}
			if active != dir {
				return errors.Join(signInSaveError(provider, err), cleanupErr)
			}
			slog.WarnContext(ctx, "credential_activation_error_recovered", "provider", provider, logctx.CauseOf(err).Attr())
		}
		published = dir
		// The new account is active. Report cleanup failures without losing its receipt.
		// Remove the replaced account first, so a bad retired entry cannot keep it.
		if err := errors.Join(removeCredentialFiles(provider, pinned), sweepCredentials(provider, root, pinned, dir)); err != nil {
			slog.ErrorContext(ctx, "retired_credentials_sweep_failed", "provider", provider,
				"detail", credentialMessage(err, "MAR could not remove a retired credential"), logctx.CauseOf(err).Attr(),
				"action", "The new sign-in is active. MAR will retry cleanup on the next sign-in or disconnect. If this repeats, check the provider sign-in storage in AWS.")
		}
		return nil
	})
	return published, err
}

func validateLogin(provider, candidate string) error {
	if provider == Muse {
		return requireMuseSubscription(candidate)
	}
	digest, err := LoginCredentialDigest(provider, candidate)
	if err == nil && digest == "" {
		return classified(provider, "auth-source", AuthenticationRequired, signInRequired)
	}
	return err
}

func signInSaveError(provider string, err error) error {
	return &Error{Provider: provider, Phase: "auth-source", Classification: LaunchFailed, Message: credentialMessage(err, signInSaveFailure), Cause: err}
}

// DisconnectCredentials removes exactly the supported credential files and
// immediately changes the generation used by new work. Old native refreshes can
// address only their retired generation and cannot restore the active account.
// Late writes are removed on release or at the next sign-in or disconnect.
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
