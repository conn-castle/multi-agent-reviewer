package reviewer

import (
	"strings"
)

type projectedRuntime struct {
	Root string
	Home string
	Auth string
	Work string
}

// InvocationRuntimePersist projects a fresh credential-only native home and
// returns a persist function that writes refreshed credentials back to AuthSource.
func (c Config) InvocationRuntimePersist(provider string) (home, auth, work string, persist func() error, err error) {
	inv, err := openInvocation(provider, c)
	if err != nil {
		return "", "", "", nil, err
	}
	return inv.Home, inv.Auth, inv.Work, inv.persist, nil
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
