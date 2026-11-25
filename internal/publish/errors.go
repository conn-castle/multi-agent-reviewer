package publish

import (
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Error is a secret-safe Publish failure.
type Error struct {
	Cause   error
	Phase   string
	Message string
	// LookupErr is diagnostic only. Unwrap follows the primary failure.
	LookupErr error
}

func (e *Error) Unwrap() error { return e.Cause }

func (e *Error) AuthoredFailure() {}

func (e *Error) Error() string {
	if e == nil {
		return "publish failed"
	}
	phase := e.Phase
	if phase == "" {
		phase = "finalize"
	}
	message := e.Message
	if message == "" {
		message = "publish failed"
	}
	text := "publish " + phase + ": " + message
	if cause := authoredCause(e.Cause); cause != "" {
		text += ": " + cause
	}
	if e.LookupErr != nil {
		text += ". GitHub marker lookup failed: " + reviewer.FailureMessage(e.LookupErr)
	}
	return text
}

func reviewReconciliationFailure(postErr, lookupErr error) error {
	if post, ok := postErr.(*Error); ok {
		result := *post
		result.LookupErr = lookupErr
		return &result
	}
	return &Error{Phase: "github", Message: "GitHub review creation failed", Cause: postErr, LookupErr: lookupErr}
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
