package ecscompletion

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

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
	_, _, _, err := Begin(context.Background())
	if err != nil {
		os.Exit(2)
	}
	select {}
}

func TestRootHardDeadlineBoundsHungHost(t *testing.T) {
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("requires isolated root container")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRootExitHelper$")
	cmd.Env = append(os.Environ(), "MAR_ROOT_EXIT_HELPER=1", TokenEnv+"=PRIVATE_SYNTHETIC_TOKEN", BrokerEnv+"=broker", DeadlineEnv+"="+time.Now().Add(time.Second).Format(time.RFC3339Nano))
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("hard deadline did not exit host: %v", err)
	}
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
			if store.calls != 1 || store.deadline.After(effective.Add(-15*time.Second-time.Second)) {
				t.Fatalf("timing consumed callback/exit reserve: uploads=%d deadline=%s effective=%s", store.calls, store.deadline, effective)
			}
		})
	}
}
