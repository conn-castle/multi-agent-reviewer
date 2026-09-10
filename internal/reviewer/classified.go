package reviewer

import (
	"context"
	"errors"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// Closed termination classifications recorded in safe manifests.
const (
	Success                Classification = "success"
	InvalidRequest         Classification = "invalid_request"
	AuthenticationRequired Classification = "authentication_required"
	LaunchFailed           Classification = "launch_failed"
	NativeFailed           Classification = "native_failed"
	UsageLimit             Classification = "usage_limit"
	InvalidOutput          Classification = "invalid_output"
	CredentialDetected     Classification = "credential_detected"
	TimedOut               Classification = "timed_out"
	Cancelled              Classification = "cancelled"
	ArtifactTransfer       Classification = "artifact_transfer_failed"
)

// Classification is a closed failure/success label. It never includes native
// streams or credential material.
type Classification string

// Error is a secret-safe classified failure. Error() contains only provider,
// phase, classification, and a short safe message.
type Error struct {
	Cause           error
	DiscardedSHA256 string
	Provider        string
	Classification  Classification
	Phase           string
	Message         string
	ExitCode        *int
	Signal          string
}

func (e *Error) Unwrap() error { return e.Cause }

// AuthoredFailure marks a MAR-constructed error whose Error() text is written
// from allowlisted fields rather than copied from a subprocess or SDK.
type AuthoredFailure interface {
	error
	AuthoredFailure()
}

func (e *Error) AuthoredFailure() {}

// FailureMessage is suitable for a private manifest and a rendered diagnostic.
// Only MAR's classified, credential-screened messages are retained, not arbitrary
// subprocess/SDK errors. The original chain remains available to its caller.
func FailureMessage(err error) string {
	if err == nil {
		return ""
	}
	var message string
	var authored AuthoredFailure
	if errors.As(err, &authored) {
		message = authored.Error()
	} else if msg, ok := artifacts.ServiceMessage(err); ok {
		message = msg
	}
	if message != "" && len(message) <= 2048 && SafeDiagnostic([]byte(message)) && !ContainsCredential([]byte(message)) {
		return message
	}
	return "execution failed; inspect correlated stage diagnostics"
}

// WithSecondary fixes the primary classification before joining a diagnostic
// failure. A diagnostic timeout must not replace a native failure, or vice versa.
func WithSecondary(primary, secondary error) error {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	var typed *Error
	if !errors.As(primary, &typed) {
		primary = &Error{Classification: Classify(primary), Phase: "execution", Message: "primary execution failed", Cause: primary}
	}
	return errors.Join(primary, secondary)
}

func (e *Error) Error() string {
	if e == nil {
		return "reviewer error"
	}
	provider := e.Provider
	if provider == "" {
		provider = "reviewer"
	}
	phase := e.Phase
	if phase == "" {
		phase = "review"
	}
	message := e.Message
	if message == "" {
		message = string(e.Classification)
	}
	detail := ""
	if e.ExitCode != nil {
		detail = fmt.Sprintf(" (exit code %d)", *e.ExitCode)
	}
	if e.Signal != "" {
		detail += fmt.Sprintf(" (signal %s)", e.Signal)
	}
	return fmt.Sprintf("%s %s: %s: %s%s", provider, phase, e.Classification, message, detail)
}

func (e *Error) Is(target error) bool {
	other, ok := target.(*Error)
	if !ok || e == nil || other == nil {
		return false
	}
	if other.Classification != "" && e.Classification != other.Classification {
		return false
	}
	return true
}

// Classify maps an error to a closed classification. Unknown errors are native
// failures. Nil is success.
func Classify(err error) Classification {
	if err == nil {
		return Success
	}
	var classified *Error
	if errors.As(err, &classified) && classified.Classification != "" {
		return classified.Classification
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return TimedOut
	case errors.Is(err, context.Canceled):
		return Cancelled
	default:
		return NativeFailed
	}
}

func classified(provider, phase string, class Classification, message string) error {
	return &Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func classifyRunError(provider, phase string, err error) error {
	if err == nil {
		return nil
	}
	var classifiedErr *Error
	if errors.As(err, &classifiedErr) {
		if classifiedErr.Provider == "" {
			classifiedErr.Provider = provider
		}
		if classifiedErr.Phase == "" {
			classifiedErr.Phase = phase
		}
		return err
	}
	class := NativeFailed
	message := "native process failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		class = TimedOut
		message = "review deadline exceeded"
	case errors.Is(err, context.Canceled):
		class = Cancelled
		message = "review cancelled"
	}
	return classified(provider, phase, class, message)
}
