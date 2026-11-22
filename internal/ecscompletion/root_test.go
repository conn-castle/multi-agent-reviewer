package ecscompletion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestRootRequiresTokenAndRemovesItFromEnvironment(t *testing.T) {
	t.Setenv(BrokerEnv, "broker")
	t.Setenv(TokenEnv, "")
	t.Setenv(DeadlineEnv, time.Now().Add(time.Minute).Format(time.RFC3339Nano))
	if _, finish, _, err := Begin(context.Background()); err == nil {
		finish()
		t.Fatal("missing token invented completion")
	}
	t.Setenv(TokenEnv, "PRIVATE_SYNTHETIC_TOKEN")
	_, finish, root, err := Begin(context.Background())
	defer finish()
	if os.Getenv(TokenEnv) != "" {
		t.Fatal("root left token in inherited environment")
	}
	if os.Geteuid() == 0 {
		if err != nil || root == nil {
			t.Fatal(err)
		}
	} else if err == nil {
		t.Fatal("unprivileged caller admitted")
	}
}

func TestRootExitHelper(t *testing.T) {
	if os.Getenv("MAR_ROOT_EXIT_HELPER") != "1" {
		return
	}
	stream := io.Writer(os.Stderr)
	if os.Getenv("MAR_ROOT_EXIT_HELPER_BLOCKED") == "1" {
		stream = blockedExitStream{os.Stderr}
	}
	slog.SetDefault(logctx.New(stream, "review"))
	ctx := logctx.With(context.Background(), logctx.TaskARN, "arn:aws:ecs:us-east-1:123456789012:task/review/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_, _, _, err := Begin(ctx)
	if err != nil {
		os.Exit(2)
	}
	select {}
}

// Report entry to the log write over a separate stream, then leave it blocked.
// The blocked writer would also deadlock a later call through the same handler.
type blockedExitStream struct{ io.Writer }

func (w blockedExitStream) Write(p []byte) (int, error) {
	_, _ = os.Stdout.WriteString("stderr write entered")
	n, err := w.Writer.Write(p)
	_, _ = os.Stdout.WriteString(" and returned: " + fmt.Sprint(n, err))
	return n, err
}

func TestRootHardDeadlineBoundsHungHost(t *testing.T) {
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("requires isolated root container")
	}
	for _, mode := range []string{"stderr", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRootExitHelper$")
			deadline := time.Now().Add(time.Second)
			cmd.Env = append(os.Environ(), "MAR_ROOT_EXIT_HELPER=1", "MAR_EXECUTION_DEADLINE=", TokenEnv+"=PRIVATE_SYNTHETIC_TOKEN", BrokerEnv+"=broker", DeadlineEnv+"="+deadline.Format(time.RFC3339Nano))
			if mode == "blocked" {
				cmd.Env = append(cmd.Env, "MAR_ROOT_EXIT_HELPER_BLOCKED=1")
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if mode == "blocked" {
				reader, writer := fullStderrPipe(t)
				defer reader.Close()
				defer writer.Close()
				cmd.Stderr = writer
			}
			err := cmd.Run()
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("hard deadline did not exit host: %v, %s", err, stderr.String())
			}
			if mode == "blocked" {
				elapsed := time.Since(deadline)
				if stdout.String() != "stderr write entered" || elapsed < 150*time.Millisecond || elapsed > time.Second {
					t.Fatalf("blocked logging was not bounded: stdout=%q, elapsed since deadline=%v", stdout.String(), time.Since(deadline))
				}
				return
			}
			lines := logctxtest.Lines(t, stderr.Bytes())
			logctxtest.RequireCommon(t, lines, "review")
			if len(lines) != 1 || lines[0]["msg"] != "stop_requested" || lines[0]["level"] != "WARN" ||
				lines[0]["reason"] != "completion_deadline" || lines[0]["target"] != "own_process" ||
				lines[0]["task_arn"] != "arn:aws:ecs:us-east-1:123456789012:task/review/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ||
				lines[0]["output_saved"] != nil || lines[0]["target_task_arn"] != nil ||
				strings.Contains(stderr.String(), "PRIVATE_SYNTHETIC_TOKEN") || stdout.Len() != 0 {
				t.Fatalf("hard exit diagnostics: stdout=%q stderr=%s", stdout.String(), stderr.String())
			}
		})
	}
}

// Keep the pipe reader open and idle. The child inherits a blocking stderr
// descriptor with no space for even one byte.
func fullStderrPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	fd := int(writer.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range [][]byte{bytes.Repeat([]byte("x"), 4096), []byte("x")} {
		for {
			_, err := syscall.Write(fd, chunk)
			if errors.Is(err, syscall.EAGAIN) {
				break
			}
			if err != nil && !errors.Is(err, syscall.EINTR) {
				t.Fatal(err)
			}
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	return reader, writer
}

type timingBudgetStore struct {
	deadline time.Time
	calls    int
}

func (*timingBudgetStore) HeadBucket(context.Context, string) error { return nil }
func (s *timingBudgetStore) PutImmutable(ctx context.Context, _, _ string, _ io.Reader, _ int64, _, _ string) error {
	s.calls++
	s.deadline, _ = ctx.Deadline()
	return nil
}
func (*timingBudgetStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("unexpected recovery read")
}
func (*timingBudgetStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("unexpected recovery read")
}

// The ordinary host suite is unprivileged; candidate image qualification runs
// this public Begin -> Trace.Finish boundary as root with network disabled.
func TestRootTimingLeavesCompletionBudget(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires isolated root container")
	}
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	t.Setenv("MAR_EXECUTION_DEADLINE", "")
	for _, parentEarlier := range []bool{false, true} {
		t.Run(map[bool]string{false: "hard_timer", true: "earlier_parent"}[parentEarlier], func(t *testing.T) {
			t.Setenv(TokenEnv, "PRIVATE_SYNTHETIC_TOKEN")
			t.Setenv(BrokerEnv, "broker")
			hard := time.Now().Add(17 * time.Second)
			parent := context.Background()
			if parentEarlier {
				var cancel context.CancelFunc
				parent, cancel = context.WithDeadline(parent, hard)
				defer cancel()
				hard = hard.Add(3 * time.Second)
			}
			t.Setenv(DeadlineEnv, hard.Format(time.RFC3339Nano))
			ctx, finish, root, err := Begin(parent)
			defer finish()
			if err != nil || root == nil {
				t.Fatalf("completion setup failed: %v", err)
			}
			effective, _ := ctx.Deadline()
			store := &timingBudgetStore{}
			ctx, trace, err := telemetry.With(ctx, store, "mar-test", "runs/abcdefghijklmnop/timing")
			if err != nil {
				t.Fatal(err)
			}
			if err = trace.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			// The log budget's grouping-deadline fixture installs this cutoff.
			if store.calls != 1 || !store.deadline.Equal(effective.Add(-logbudget.DiagnosticReserve)) {
				t.Fatalf("timing cutoff is not the bound minus logbudget.DiagnosticReserve (%s): uploads=%d deadline=%s effective=%s",
					logbudget.DiagnosticReserve, store.calls, store.deadline, effective)
			}
		})
	}
}

// TestRootTimingLeavesCompletionBudget ties the cutoff Begin installs to
// logbudget.DiagnosticReserve exactly, but runs only as root. This test runs
// everywhere and detects a change to completionBudget; it cannot detect a
// change to the one-second exit margin Begin adds, which is a literal in Begin.
func TestBudgetUsesProductionDiagnosticReserve(t *testing.T) {
	if completionBudget+time.Second != logbudget.DiagnosticReserve {
		t.Fatalf("Begin reserves %s for callback and exit, budget assumes %s", completionBudget+time.Second, logbudget.DiagnosticReserve)
	}
}
