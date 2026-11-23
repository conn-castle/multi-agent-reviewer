package logctx_test

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// heldStream holds every write until released and reports the first one.
type heldStream struct {
	entered chan struct{}
	once    sync.Once
	release chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *heldStream) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// The write outlives StopRequested, so the line must not be built in the
// caller's slice: its spare capacity stays untouched and is the caller's to
// reuse.
func TestStopRequestedDoesNotShareCallerAttributes(t *testing.T) {
	stream := &heldStream{entered: make(chan struct{}), release: make(chan struct{})}
	old := slog.Default()
	slog.SetDefault(logctx.New(stream, "review"))
	defer slog.SetDefault(old)
	attrs := make([]slog.Attr, 1, 4)
	attrs[0] = slog.Bool("output_saved", false)
	logctx.StopRequested(context.Background(), "native_timeout", "native_process", attrs...)
	// The stop line's write is in progress and holds the handler's lock.
	<-stream.entered
	reused := attrs[:cap(attrs)]
	for _, spare := range reused[1:] {
		if !spare.Equal(slog.Attr{}) {
			t.Fatalf("stop line was built in the caller's slice: %v", reused)
		}
	}
	for i := range reused {
		reused[i] = slog.String("reused", "caller")
	}
	close(stream.release)
	// A further line waits for the held one under the handler's lock.
	slog.Info("after")
	stream.mu.Lock()
	defer stream.mu.Unlock()
	lines := logctxtest.Lines(t, stream.buf.Bytes())
	if len(lines) != 2 || lines[0]["msg"] != "stop_requested" || lines[0]["reason"] != "native_timeout" ||
		lines[0]["target"] != "native_process" || lines[0]["output_saved"] != false {
		t.Fatalf("stop line: %v", lines)
	}
}

// Stored evidence validates task ARNs by shape alone, so a structurally valid
// ARN stays valid. Only new log attributes also drop credential-shaped text.
func TestTaskARNValidationAndLogScreenAreSeparate(t *testing.T) {
	const arn = "arn:aws:ecs:us-east-1:123456789012:task/ghp_abcdefghijklmnopqrstuvwxyz0123456789/0123456789abcdef0123456789abcdef"
	if logctx.ECSTaskARN(arn) != arn {
		t.Fatal("stored-evidence validation rejected a structurally valid task ARN")
	}
	if logctx.LogTaskARN(arn) != "" {
		t.Fatal("log screen kept a credential-shaped task ARN")
	}
	const plain = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"
	if logctx.LogTaskARN(plain) != plain {
		t.Fatal("log screen dropped an ordinary task ARN")
	}
}
