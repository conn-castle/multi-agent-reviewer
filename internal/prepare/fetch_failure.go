package prepare

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

type fetchFailure struct {
	transport string
	status    int
	cause     error
}

func (e *fetchFailure) Error() string {
	return fmt.Sprintf("git fetch failed: transport=%s http_status=%d", e.transport, e.status)
}
func (e *fetchFailure) Unwrap() error { return e.cause }

// LogDetail is the explanation log records give this failure. It is the same
// MAR-built text as Error(); the failure is not marked authored, so stage
// outcomes keep their generic message.
func (e *fetchFailure) LogDetail() string { return e.Error() }

var gitHTTPStatus = regexp.MustCompile(`(?i)(?:returned error:|http(?:/\S+)?)[ :]+([45][0-9]{2})\b`)

// Inspect stderr for known transport failures, but never include URLs, remote
// text or credentials in errors/logs. Unknown failures are not replayed.
func classifyFetchFailure(err error) error {
	e := &fetchFailure{transport: "command_failed", cause: err}
	// Real local exhaustion is not a connection outage, even when Git also
	// reports early EOF or the peer hanging up after its writer fails.
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		e.transport = "storage_exhausted"
		return e
	}
	var cmd *CommandError
	if errors.As(err, &cmd) {
		s := strings.ToLower(string(cmd.Stderr))
		switch {
		case cmd.StdoutOverflow || cmd.StderrOverflow:
			e.transport = "output_limit"
		case strings.Contains(s, "could not resolve host") || strings.Contains(s, "could not resolve proxy") || strings.Contains(s, "name resolution"):
			e.transport = "dns"
		case strings.Contains(s, "connection reset") || strings.Contains(s, "recv failure") || strings.Contains(s, "remote end hung up unexpectedly") || strings.Contains(s, "early eof"):
			e.transport = "connection_reset"
		case strings.Contains(s, "connection refused") || strings.Contains(s, "failed to connect"):
			e.transport = "connection_refused"
		case strings.Contains(s, "timed out") || strings.Contains(s, "timeout"):
			e.transport = "timeout"
		}
		if e.transport != "output_limit" {
			if m := gitHTTPStatus.FindStringSubmatch(s); m != nil {
				e.status, _ = strconv.Atoi(m[1])
				e.transport = "http"
			}
		}
	}
	if errors.Is(err, context.Canceled) {
		e.transport = "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		e.transport = "timeout"
	}
	return e
}

func transientFetchFailure(err error) bool {
	var e *fetchFailure
	if !errors.As(err, &e) {
		return false
	}
	switch e.transport {
	case "dns", "connection_reset", "connection_refused", "timeout":
		return true
	case "http":
		return e.status == 500 || e.status == 502 || e.status == 503 || e.status == 504
	}
	return false
}

// fetchFailed reports a failed pinned fetch with the transport diagnosis,
// which is built from allowlisted fields and never from Git output.
func fetchFailed(err error) error {
	message := "git fetch of the reviewed commits failed"
	var fetch *fetchFailure
	if errors.As(err, &fetch) {
		message += ": " + fetch.Error()
	}
	return failure.Wrap(message, err)
}
