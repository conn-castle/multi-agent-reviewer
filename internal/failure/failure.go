// Package failure carries MAR-authored failure messages across package
// boundaries. Error() is only the fixed MAR message, never the cause text, so
// structured logs and stage outcomes can report the specific problem without
// copying SDK, subprocess or HTTP response text. The cause remains available
// through errors.Is/As for classification.
package failure

import "errors"

// Error is a MAR-authored failure. Message must be written by MAR (fixed text
// or MAR-validated identifiers); it must never embed external text.
type Error struct {
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e == nil || e.Message == "" {
		return "operation failed"
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// AuthoredFailure marks the text as MAR-authored (see reviewer.FailureMessage).
func (e *Error) AuthoredFailure() {}

// New returns a MAR-authored failure without a cause.
func New(message string) error { return &Error{Message: message} }

// Wrap returns a MAR-authored failure that keeps cause for errors.Is/As
// without including the cause text in Error().
func Wrap(message string, cause error) error { return &Error{Message: message, Cause: cause} }

// Message returns the MAR-authored message of the outermost failure in err's
// chain, or "" when err carries none.
func Message(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Error()
	}
	return ""
}
