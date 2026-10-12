package ecscompletion

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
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
