package failure

import (
	"errors"
	"testing"
)

func TestWrapHidesCauseTextButKeepsChain(t *testing.T) {
	cause := errors.New("AccessDenied: arn:aws:iam::123456789012:role/secret-bearing detail")
	err := Wrap("run manifest could not be read", cause)
	if err.Error() != "run manifest could not be read" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatal("cause is not reachable through errors.Is")
	}
	if got := Message(errors.Join(errors.New("outer"), err)); got != "run manifest could not be read" {
		t.Fatalf("Message = %q", got)
	}
	if got := Message(cause); got != "" {
		t.Fatalf("Message of an unauthored error = %q", got)
	}
}
