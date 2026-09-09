package reviewer

import (
	"context"
	"errors"
	"fmt"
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
)

// Classification is a closed failure/success label. It never includes native
// streams or credential material.
type Classification string

// Error is a secret-safe classified failure. Error() contains only provider,
// phase, classification, and a short safe message.
type Error struct {
	DiscardedSHA256 string
	Provider        string
	Classification  Classification
	Phase           string
	Message         string
	ExitCode        *int
	Signal          string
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
		return classifiedErr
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
