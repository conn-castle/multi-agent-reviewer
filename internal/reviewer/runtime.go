package reviewer

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var authFailureDiagnostic = regexp.MustCompile(`(?i)\b(?:authentication required|not logged in|not authenticated|not signed in|login required|sign in|sign-in|unauthenticated|please log in|please login|logged out)\b`)

type projectedRuntime struct {
	Root  string
	Home  string
	Auth  string
	Work  string
	links []string
}

// InvocationRuntime creates a private native home linked to shared
// credentials. The returned function checks credential storage after execution;
// it never copies credentials back from a private snapshot.
func (c Config) InvocationRuntime(provider string) (home, auth, work string, checkAuth func() error, err error) {
	inv, err := openInvocation(provider, c)
	if err != nil {
		return "", "", "", nil, err
	}
	return inv.Home, inv.Auth, inv.Work, inv.checkAuth, nil
}

// IsolatedInvocationRuntime allocates a distinct runtime even when a shared
// adapter executes concurrent calls. The caller retains it across continuation.
func (c Config) IsolatedInvocationRuntime(provider string) (home, auth, work string, checkAuth func() error, err error) {
	root, err := c.resolvedRuntime(provider)
	if err != nil {
		return "", "", "", nil, err
	}
	if err = os.MkdirAll(root, credentialDirMode); err == nil {
		err = applyCredential(root, c.Credential)
	}
	if err == nil {
		c.Runtime, err = os.MkdirTemp(root, "invocation-")
	}
	if err != nil {
		return "", "", "", nil, classified(provider, "runtime", LaunchFailed, "isolated invocation runtime could not be created")
	}
	inv, err := openInvocation(provider, c)
	if err != nil {
		return "", "", "", nil, err
	}
	if provider == Antigravity {
		// Agent Layer passes --gemini_dir=<work>/.agy. Native agy reads
		// credentials from its antigravity-cli child even when the app-data
		// environment names another directory. Move the existing projection,
		// including its shared credential links and post-run checks, there.
		destination := filepath.Join(inv.Work, ".agy")
		if antigravityProfileRel(inv.Auth) == "" {
			if err := os.Mkdir(destination, credentialDirMode); err != nil {
				return "", "", "", nil, classified(provider, "runtime", LaunchFailed, "Antigravity dispatch home could not be created")
			}
			if err := applyCredential(destination, c.Credential); err != nil {
				return "", "", "", nil, classified(provider, "runtime", LaunchFailed, "Antigravity dispatch home could not be handed off")
			}
			destination = filepath.Join(destination, "antigravity-cli")
		}
		if err := os.Rename(inv.Auth, destination); err != nil {
			return "", "", "", nil, classified(provider, "runtime", LaunchFailed, "Antigravity shared credentials could not be projected into its dispatch home")
		}
		inv.Auth = destination
	}
	return inv.Home, inv.Auth, inv.Work, inv.checkAuth, nil
}

// LoginRuntime prepares native login and returns its completion function. Codex
// starts without existing credentials because device login deletes/revokes them.
// Antigravity also needs a private candidate because it replaces files atomically.
// Only successful login publishes credentials; review-time storage is unchanged.
func (c Config) LoginRuntime(provider string) (home, auth string, complete func(error) error, err error) {
	runtime, durable, err := projectCredentialRuntime(provider, c, true)
	if err != nil {
		return "", "", nil, err
	}
	inv := invocationRuntime{projectedRuntime: runtime, provider: provider, durable: durable}
	// A native login writes only its private candidate. Only a successful
	// login is published, so a failed or cancelled one cannot clear or replace
	// the saved account. Callers fence publication with CurrentCredentials.
	if provider == Codex || provider == Antigravity || provider == Muse || provider == Grok {
		return inv.Home, inv.Auth, func(runErr error) error {
			if runErr != nil {
				return runErr
			}
			if provider == Muse {
				if err := requireMuseSubscription(inv.Auth); err != nil {
					return err
				}
			}
			return projectCredentials(provider, inv.Auth, durable, true, c.Credential)
		}, nil
	}
	return inv.Home, inv.Auth, inv.finish, nil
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

// ClassifyTerminalDiagnostic recognizes only a native failure's terminal
// diagnostic, not ordinary agent prose. Messages returned here are MAR-authored.
func ClassifyTerminalDiagnostic(provider string, notice []byte) (Classification, string, bool) {
	// Agent Layer extracts the reason from Muse's terminal failure event, so
	// that attested reason has neither the stderr prefix nor the stream envelope.
	if provider == Muse {
		reason := strings.TrimPrefix(strings.TrimRight(string(notice), "\r\n"), "run ended with Failed: ")
		if message, limited := museUsageLimitMessage(reason); limited {
			return UsageLimit, message, true
		}
	}
	return classifyProcessFailure(provider, ProcessResult{Stderr: notice})
}

func classifyNativeFailure(provider, phase string, result ProcessResult, runErr error) error {
	if runClassified := classifyRunError(provider, phase, runErr); runClassified != nil {
		if result.stalled {
			result.zero()
			return runClassified
		}
		if Classify(runClassified) == NativeFailed {
			if class, message, terminal := classifyProcessFailure(provider, result); terminal {
				failure := withReason(processResultError(provider, phase, class, message, result), processFailureReason(class))
				result.zero()
				return failure
			}
			if result.ExitCode != 0 || result.Signal != "" {
				failure := withReason(processResultError(provider, phase, NativeFailed, "native process exited nonzero", result), "native_exit_nonzero")
				result.zero()
				return failure
			}
		}
		result.zero()
		return runClassified
	}
	if result.Signal != "" || result.ExitCode != 0 {
		if class, message, terminal := classifyProcessFailure(provider, result); terminal {
			failure := withReason(processResultError(provider, phase, class, message, result), processFailureReason(class))
			result.zero()
			return failure
		}
		failure := withReason(processResultError(provider, phase, NativeFailed, "native process exited nonzero", result), "native_exit_nonzero")
		result.zero()
		return failure
	}
	return nil
}

// processFailureReason is the stable slug of a terminal diagnosis recognized
// in native process output.
func processFailureReason(class Classification) string {
	switch class {
	case AuthenticationRequired:
		return "native_authentication_required"
	case LaunchFailed:
		return "native_sandbox_start_failed"
	case UsageLimit:
		return "native_usage_limit"
	}
	return ""
}

func withReason(err error, reason string) error {
	if typed, ok := err.(*Error); ok {
		typed.Reason = reason
	}
	return err
}

func classifyProcessFailure(provider string, result ProcessResult) (Classification, string, bool) {
	// Native stdout can contain the review itself, including comments about
	// login code. Only process diagnostics can establish an auth failure.
	stderr := string(result.Stderr)
	text := strings.ToLower(stderr)
	if provider == Muse {
		for _, line := range strings.Split(stderr, "\n") {
			if notice, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "run ended with Failed: "); ok {
				if message, limited := museUsageLimitMessage(notice); limited {
					return UsageLimit, message, true
				}
			}
		}
		body, err := extractMuseStream(result.Stdout)
		zero(body)
		var failure *Error
		if errors.As(err, &failure) && failure.Classification == UsageLimit {
			return UsageLimit, failure.Message, true
		}
	}
	if provider == Muse && strings.Contains(text, "your saved login is no longer valid") {
		return AuthenticationRequired, "Muse browser sign-in has expired; reconnect Muse", true
	}
	if provider == Antigravity {
		if message, ok := antigravityUsageLimitMessage(stderr); ok {
			return UsageLimit, message, true
		}
	}
	if authFailureDiagnostic.MatchString(stderr) {
		return AuthenticationRequired, "subscription authentication is required", true
	}
	if strings.Contains(text, "sandbox could not enforce") || strings.Contains(text, "bwrap exec failed") {
		return LaunchFailed, "native sandbox could not start", true
	}
	if provider == Claude && (strings.Contains(text, "you've hit your session limit") || strings.Contains(text, "hit your session limit")) {
		return UsageLimit, "subscription usage limit was reached", true
	}
	if provider == Codex {
		if message, ok := CodexUsageLimitMessage(stderr); ok {
			return UsageLimit, message, true
		}
		if message, ok := codexUsageLimitEvent(result.Stdout); ok {
			return UsageLimit, message, true
		}
	}
	if provider == Grok && (strings.Contains(text, "you’ve reached your free grok build usage limit") || strings.Contains(text, "you've reached your free grok build usage limit") || strings.Contains(text, "you’ve hit the rate limit for your plan") || strings.Contains(text, "you've hit the rate limit for your plan")) {
		return UsageLimit, "subscription usage limit was reached", true
	}
	return "", "", false
}

var antigravityQuotaReset = regexp.MustCompile(`\bResets in ([0-9]{1,4}h[0-9]{1,2}m[0-9]{1,2}s)\b`)

// Antigravity's AGY_ERROR diagnostic distinguishes the individual subscription
// quota from generic RESOURCE_EXHAUSTED service capacity failures. Its native
// retryable flag does not authorize another model invocation. Copy only the
// bounded reset interval into our authored message, never native error text.
func antigravityUsageLimitMessage(stderr string) (string, bool) {
	for _, line := range strings.Split(stderr, "\n") {
		raw, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "AGY_ERROR: ")
		if !ok {
			continue
		}
		var diagnostic struct {
			Status     string `json:"status"`
			ErrorCode  int    `json:"error_code"`
			CodeKind   string `json:"code_kind"`
			ShortError string `json:"short_error"`
		}
		if json.Unmarshal([]byte(raw), &diagnostic) != nil || diagnostic.Status != "RESOURCE_EXHAUSTED" || diagnostic.ErrorCode != 429 || diagnostic.CodeKind != "http" || !strings.Contains(diagnostic.ShortError, "Individual quota reached.") {
			continue
		}
		message := "subscription usage limit was reached"
		if reset := antigravityQuotaReset.FindStringSubmatch(diagnostic.ShortError); len(reset) == 2 {
			message += "; vendor reports reset in " + reset[1]
		}
		return message, true
	}
	return "", false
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

var codexRetryAt = regexp.MustCompile(`try again at [A-Z][a-z]{2,8} [0-9]{1,2}(?:st|nd|rd|th)?, [0-9]{4},? [0-9]{1,2}:[0-9]{2} ?(?:AM|PM)`)

// CodexUsageLimitMessage recognizes Codex's own usage-limit notice and returns
// MAR's message, including the vendor's retry time when it has the known form.
func CodexUsageLimitMessage(notice string) (string, bool) {
	text := strings.ToLower(notice)
	if !strings.Contains(text, "you've hit your usage limit") && !strings.Contains(text, "you’ve hit your usage limit") {
		return "", false
	}
	message := "subscription usage limit was reached"
	if retry := codexRetryAt.FindString(notice); retry != "" {
		message += "; vendor reports " + retry
	}
	return message, true
}

// codexUsageLimitEvent finds the notice in `codex exec --json` output, where
// Codex reports it only as an error or turn.failed event and leaves stderr
// empty. Agent messages with the same words remain ordinary review text.
func codexUsageLimitEvent(stdout []byte) (string, bool) {
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		var event struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		notice := ""
		switch event.Type {
		case "error":
			notice = event.Message
		case "turn.failed":
			notice = event.Error.Message
		}
		if message, ok := CodexUsageLimitMessage(notice); ok {
			return message, true
		}
	}
	return "", false
}
