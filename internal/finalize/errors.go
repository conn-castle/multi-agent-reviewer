package finalize

import (
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Error is a secret-safe finalizer/infrastructure failure.
type Error struct {
	Cause   error
	Phase   string
	Message string
}

func (e *Error) Unwrap() error { return e.Cause }

func (e *Error) AuthoredFailure() {}

func (e *Error) Error() string {
	if e == nil {
		return "finalizer failed"
	}
	phase := e.Phase
	if phase == "" {
		phase = "finalize"
	}
	message := e.Message
	if message == "" {
		message = "finalizer failed"
	}
	text := "finalizer " + phase + ": " + message
	if cause := authoredCause(e.Cause); cause != "" {
		return text + ": " + cause
	}
	return text
}

// authoredCause renders only MAR-authored or allowlisted S3 service cause
// text; any other cause (driver, subprocess or SDK text) stays reachable
// through errors.Is/As but never reaches the message.
func authoredCause(err error) string {
	if err == nil {
		return ""
	}
	var authored reviewer.AuthoredFailure
	if errors.As(err, &authored) {
		return reviewer.FailureMessage(err)
	}
	if message, ok := artifacts.ServiceMessage(err); ok {
		return message
	}
	return ""
}

func fail(phase, message string) error {
	return &Error{Phase: phase, Message: message}
}

func failCause(phase, message string, err error) error {
	return &Error{Cause: err, Phase: phase, Message: message}
}
