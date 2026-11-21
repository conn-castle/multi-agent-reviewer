package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestStatusStartupWritesJSONInEveryMode(t *testing.T) {
	if os.Getenv("MAR_TEST_STATUS_STARTUP") == "1" {
		main()
		return
	}
	for mode, component := range map[string]string{
		"": "report", "extraction": "extraction", "reconcile-launch": "reconcile-launch",
		"admission": "admission", "ecs-completion": "ecs-completion", "ecs-stopped": "ecs-stopped", "unsupported": "review-status",
	} {
		t.Run(component, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStatusStartupWritesJSONInEveryMode$")
			cmd.Env = append(os.Environ(), "MAR_TEST_STATUS_STARTUP=1", "MAR_HANDLER_MODE="+mode,
				"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_PROFILE=absent")
			raw, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("unexpected startup exit: %v %s", err, raw)
			}
			lines := logctxtest.Lines(t, raw)
			logctxtest.RequireCommon(t, lines, component)
			if len(lines) != 1 || lines[0]["msg"] != "review_status_startup_failed" || lines[0]["level"] != "ERROR" || lines[0]["reason"] != "aws_config_load_failed" {
				t.Fatalf("unexpected startup logs: %v", lines)
			}
		})
	}
}
