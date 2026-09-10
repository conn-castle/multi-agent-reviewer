package finalize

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
	if e.Cause != nil {
		return text + ": " + e.Cause.Error()
	}
	return text
}

func fail(phase, message string) error {
	return &Error{Phase: phase, Message: message}
}

func failCause(phase, message string, err error) error {
	return &Error{Cause: err, Phase: phase, Message: message}
}
