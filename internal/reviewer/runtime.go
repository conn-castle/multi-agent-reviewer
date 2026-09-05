package reviewer

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

type projectedRuntime struct {
	Root string
	Home string
	Auth string
	Work string
}

func (c Config) InvocationRuntime(provider string) (home, auth, work string, err error) {
	runtime, err := resolveInvocationRuntime(provider, c)
	if err != nil {
		return "", "", "", err
	}
	return runtime.Home, runtime.Auth, runtime.Work, nil
}

func resolveInvocationRuntime(provider string, cfg Config) (projectedRuntime, error) {
	if cfg.DurableAuth {
		return durableRuntime(provider, cfg)
	}
	return projectRuntime(provider, cfg)
}

func durableRuntime(provider string, cfg Config) (projectedRuntime, error) {
	authSrc, err := cfg.resolvedAuth(provider)
	if err != nil {
		return projectedRuntime{}, err
	}
	root, err := cfg.resolvedRuntime(provider)
	if err != nil {
		return projectedRuntime{}, err
	}
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "work")
	for _, dir := range []string{home, work} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return projectedRuntime{}, classified(provider, "runtime", LaunchFailed, "private runtime directory could not be created")
		}
	}
	return projectedRuntime{Root: root, Home: home, Auth: authSrc, Work: work}, nil
}

// CopyAuthDir copies subscription auth from src into dst without modifying src.
func CopyAuthDir(src, dst string) error {
	return copyDir(src, dst)
}

func projectRuntime(provider string, cfg Config) (projectedRuntime, error) {
	authSrc, err := cfg.resolvedAuth(provider)
	if err != nil {
		return projectedRuntime{}, err
	}
	root, err := cfg.resolvedRuntime(provider)
	if err != nil {
		return projectedRuntime{}, err
	}
	home := filepath.Join(root, "home")
	auth := filepath.Join(root, "auth")
	work := filepath.Join(root, "work")
	for _, dir := range []string{home, auth, work} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return projectedRuntime{}, classified(provider, "runtime", LaunchFailed, "private runtime directory could not be created")
		}
	}
	if err := copyDir(authSrc, auth); err != nil {
		return projectedRuntime{}, classified(provider, "runtime", LaunchFailed, "subscription auth state could not be projected")
	}
	return projectedRuntime{Root: root, Home: home, Auth: auth, Work: work}, nil
}

func copyDir(src, dst string) error {
	src = filepath.Clean(src)
	dst = filepath.Clean(dst)
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		realSrc = src
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) && !within(src, link) && !within(realSrc, link) {
				return nil
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			if !within(src, resolved) && !within(realSrc, resolved) {
				return nil
			}
			realDir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				realDir = filepath.Dir(path)
			}
			link, err = filepath.Rel(realDir, resolved)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		return copyFile(path, target, info.Mode())
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm()|0o600)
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

func within(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if root == path {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(path, root+sep)
}

func gitSafeEnv(checkout string) []EnvAssignment {
	return []EnvAssignment{
		{Name: "GIT_CONFIG_COUNT", Value: "1"},
		{Name: "GIT_CONFIG_KEY_0", Value: "safe.directory"},
		{Name: "GIT_CONFIG_VALUE_0", Value: checkout},
	}
}

// ClassifyNativeFailure maps a native process result onto a secret-safe error.
func ClassifyNativeFailure(provider, phase string, result ProcessResult, runErr error) error {
	return classifyNativeFailure(provider, phase, result, runErr)
}

func classifyNativeFailure(provider, phase string, result ProcessResult, runErr error) error {
	if runClassified := classifyRunError(provider, phase, runErr); runClassified != nil {
		if Classify(runClassified) == NativeFailed {
			if class, message, terminal := classifyProcessFailure(provider, result); terminal {
				failure := processResultError(provider, phase, class, message, result)
				result.zero()
				return failure
			}
			if result.ExitCode != 0 || result.Signal != "" {
				failure := processResultError(provider, phase, NativeFailed, "native process exited nonzero", result)
				result.zero()
				return failure
			}
		}
		result.zero()
		return runClassified
	}
	if result.Signal != "" || result.ExitCode != 0 {
		if class, message, terminal := classifyProcessFailure(provider, result); terminal {
			failure := processResultError(provider, phase, class, message, result)
			result.zero()
			return failure
		}
		failure := processResultError(provider, phase, NativeFailed, "native process exited nonzero", result)
		result.zero()
		return failure
	}
	return nil
}

func classifyProcessFailure(provider string, result ProcessResult) (Classification, string, bool) {
	text := strings.ToLower(string(result.Stdout) + "\n" + string(result.Stderr))
	for _, marker := range []string{
		"authentication required",
		"not logged in",
		"not authenticated",
		"not signed in",
		"login required",
		"sign in",
		"sign-in",
		"unauthenticated",
		"please log in",
		"please login",
		"logged out",
	} {
		if strings.Contains(text, marker) {
			return AuthenticationRequired, "subscription authentication is required", true
		}
	}
	if strings.Contains(text, "sandbox could not enforce") || strings.Contains(text, "bwrap exec failed") {
		return LaunchFailed, "native sandbox could not start", true
	}
	if provider == Claude && (strings.Contains(text, "you've hit your session limit") || strings.Contains(text, "hit your session limit")) {
		return NativeFailed, "subscription usage limit was reached", true
	}
	return "", "", false
}

func processResultError(provider, phase string, class Classification, message string, result ProcessResult) error {
	err := &Error{
		Provider:       provider,
		Phase:          phase,
		Classification: class,
		Message:        message,
		Signal:         result.Signal,
	}
	if result.ExitCode != 0 {
		code := result.ExitCode
		err.ExitCode = &code
	}
	return err
}
