package finalize

// Error is a secret-safe finalizer/infrastructure failure.
type Error struct {
	Phase   string
	Message string
}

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
	return "finalizer " + phase + ": " + message
}

func fail(phase, message string) error {
	return &Error{Phase: phase, Message: message}
}
