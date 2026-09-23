package artifacts

import (
	"crypto/rand"
	"io"
	"regexp"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const (
	// IDLength is the fixed length of run and provider-attempt identifiers.
	IDLength   = 16
	idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
)

var idPattern = regexp.MustCompile(`^[a-z0-9]{16}$`)

// NewID returns a cryptographically random identifier from the fixed alphabet.
func NewID() (string, error) {
	return newID(rand.Reader)
}

func newID(r io.Reader) (string, error) {
	buf := make([]byte, IDLength)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", failure.Wrap("could not mint an identifier", err)
	}
	out := make([]byte, IDLength)
	for i, b := range buf {
		out[i] = idAlphabet[int(b)%len(idAlphabet)]
	}
	return string(out), nil
}

// ValidID reports whether value is a run or attempt identifier.
func ValidID(value string) bool {
	return idPattern.MatchString(value)
}
