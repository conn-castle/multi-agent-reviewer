package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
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

// The STOPPED writer refuses to start, as it does for invalid completion
// definitions, rather than run with routed kills that it cannot log.
func TestStoppedObserverStartupRejectsInvalidAllowlist(t *testing.T) {
	if os.Getenv("MAR_TEST_STOPPED_STARTUP") == "1" {
		main()
		return
	}
	const cluster = "arn:aws:ecs:us-east-1:123456789012:cluster/MultiAgentReviewer-Cluster-AbCdEf"
	stack := "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/a10ca680-74aa-11ed-afa5-12a876543210"
	allowlist := func(stack string) string {
		return `{"prefix":"MultiAgentReviewer","workflows":[{"families":["PrepareTask"],"machines":["ReviewMachine"]}],"auth":{"CodexConnection":"CodexAuthTask"},"sql":{"family":"multi-agent-reviewer-lifecycle-sql","stack":"` + stack + `"}}`
	}
	for _, tc := range []struct {
		name, allowlist, reason string
	}{
		{name: "malformed", allowlist: "PRIVATE_CONFIG", reason: "ecs_stop_only_tasks_invalid"},
		{name: "foreign stack", allowlist: allowlist(strings.Replace(stack, "123456789012", "987654321098", 1)), reason: "ecs_stop_only_tasks_invalid"},
		{name: "family that has a receipt", allowlist: strings.Replace(strings.Replace(allowlist(stack), `"prefix":"MultiAgentReviewer"`, `"prefix":""`, 1), `"PrepareTask"`, `"review"`, 1), reason: "ecs_stop_only_tasks_invalid"},
		// The same environment with a valid allowlist passes configuration.
		{name: "valid", allowlist: allowlist(stack)},
		// So does an environment from before the allowlist existed.
		{name: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStoppedObserverStartupRejectsInvalidAllowlist$")
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "AWS_") && !strings.HasPrefix(entry, "MAR_") {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			cmd.Env = append(cmd.Env, "MAR_TEST_STOPPED_STARTUP=1", "MAR_HANDLER_MODE=ecs-stopped",
				"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_REGION=us-east-1",
				"MAR_CLUSTER_ARN="+cluster, "MAR_BUCKET="+testBucket,
				`MAR_COMPLETION_DEFINITIONS={"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["sha256:pinned"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
				`MAR_COMPLETION_EXECUTIONS=["arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-"]`)
			if tc.allowlist != "" {
				cmd.Env = append(cmd.Env, "MAR_STOP_ONLY_TASKS="+tc.allowlist)
			}
			raw, err := cmd.CombinedOutput()
			lines := logctxtest.Lines(t, raw)
			if tc.reason == "" {
				// Configuration passed: the Lambda runtime, absent outside
				// Lambda, is the first thing to stop it.
				if len(lines) != 1 || !strings.HasPrefix(lines[0]["msg"].(string), "expected AWS Lambda environment variables") {
					t.Fatalf("valid allowlist did not reach the Lambda runtime: %v", lines)
				}
				return
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("unexpected startup exit: %v %s", err, raw)
			}
			logctxtest.RequireCommon(t, lines, "ecs-stopped")
			if len(lines) != 1 || lines[0]["msg"] != "review_status_startup_failed" || lines[0]["level"] != "ERROR" || lines[0]["reason"] != tc.reason || lines[0]["handler_mode"] != "ecs-stopped" {
				t.Fatalf("unexpected startup logs: %v", lines)
			}
			if strings.Contains(string(raw), "PRIVATE_CONFIG") {
				t.Fatalf("startup failure leaked configuration: %s", raw)
			}
		})
	}
}
