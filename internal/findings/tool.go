package findings

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// toolError is the structured failure printed to the agent. Constraint names
// the rule that failed; Conflicts lists entries the agent must inspect.
type toolError struct {
	Constraint string   `json:"constraint"`
	Message    string   `json:"error"`
	Conflicts  []string `json:"conflicts,omitempty"`
}

func (e *toolError) Error() string { return e.Message }

func rejected(constraint, format string, args ...any) *toolError {
	return &toolError{Constraint: constraint, Message: fmt.Sprintf(format, args...)}
}

func toolExit(stdout io.Writer, err error) int {
	if err != nil {
		failure := &toolError{Constraint: "session", Message: reviewer.FailureMessage(err)}
		errors.As(err, &failure)
		_ = json.NewEncoder(stdout).Encode(struct {
			OK bool `json:"ok"`
			*toolError
		}{false, failure})
		return 1
	}
	return 0
}

func toolID(args []string) (string, bool) {
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.String("id", "", "ID to remove")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *id == "" {
		return "", false
	}
	return *id, true
}

func toolInput(stdin io.Reader, limit int) ([]byte, error) {
	input, err := io.ReadAll(io.LimitReader(stdin, int64(limit)+1))
	if err != nil {
		return nil, rejected("input", "cannot read stdin")
	}
	if len(input) > limit {
		return nil, rejected("input", "stdin exceeds %d bytes", limit)
	}
	return input, nil
}

type toolState struct {
	path, kind string
}

// Hold the separate lock file across loading, validation and atomic replacement.
func (s toolState) lock() (func(), error) {
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, rejected("session", "cannot lock %s state", s.kind)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, rejected("session", "cannot lock %s state", s.kind)
	}
	return func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}, nil
}

func (s toolState) load(decode func([]byte) error) error {
	if _, err := os.Lstat(s.path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return rejected("session", "cannot inspect %s state", s.kind)
	}
	raw, err := readBoundedFile(s.path, OutputLimitBytes, s.kind+" state")
	if err != nil {
		if s.kind == "group" {
			return rejected("state", "cannot read saved group state; it was not changed")
		}
		return rejected("state", "%s", reviewer.FailureMessage(err))
	}
	defer zero(raw)
	return decode(raw)
}

func (s toolState) save(doc any) error {
	body, err := json.Marshal(doc)
	if err != nil || len(body) > OutputLimitBytes {
		return rejected("state", "%s state would exceed %d bytes", s.kind, OutputLimitBytes)
	}
	defer zero(body)
	if s.kind == "finding" && (reviewer.ContainsCredential(body) || credentialInModelJSON(body)) {
		return rejected("credential", "submission appears to contain a credential; remove it from comment, reason, path, or quote")
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), "."+s.kind+"s-")
	if err != nil {
		return rejected("session", "cannot write %s state", s.kind)
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return rejected("session", "cannot write %s state", s.kind)
	}
	if err := os.Rename(file.Name(), s.path); err != nil {
		return rejected("session", "cannot publish %s state", s.kind)
	}
	return nil
}

func writeToolResponse(stdout io.Writer, response map[string]any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(response)
}
