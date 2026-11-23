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

func TestInvalidAdministratorEnvironmentFailsBeforeAWS(t *testing.T) {
	if os.Getenv("MAR_TEST_ADMIN_PROCESS") == "1" {
		main()
		return
	}
	for _, value := range []string{"", "not-a-number", "0", "-1", "9999999999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInvalidAdministratorEnvironmentFailsBeforeAWS$")
			cmd.Env = append(os.Environ(), "MAR_TEST_ADMIN_PROCESS=1", "MAR_BROWSER_PHASE=", "CODEBUILD_BUILD_ID=build:install", "MAR_INITIAL_ADMIN_ID="+value, "MAR_INSTALL_DEADLINE=invalid")
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), `"reason":"administrator_id_invalid"`) {
				t.Fatalf("invalid administrator did not fail explicitly before other setup: %v %s", err, output)
			}
			lines := logctxtest.Lines(t, logctxtest.Without(t, output, "work_phase"))
			logctxtest.RequireCommon(t, lines, "browser-install")
			if len(lines) != 1 || lines[0]["codebuild_build_id"] != "build:install" {
				t.Fatalf("missing install build identity: %v", lines)
			}
			if strings.Contains(string(output), value) && value == "not-a-number" {
				t.Fatal("invalid environment content was logged")
			}
		})
	}
}

func TestLifecycleStartupWritesJSON(t *testing.T) {
	if os.Getenv("MAR_TEST_LIFECYCLE_PREPARE") == "1" {
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecycleStartupWritesJSON$")
	cmd.Env = append(os.Environ(), "MAR_TEST_LIFECYCLE_PREPARE=1", "MAR_BROWSER_PHASE=lifecycle", "CODEBUILD_BUILD_ID=build:lifecycle",
		"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_PROFILE=absent")
	raw, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		t.Fatalf("unexpected startup exit: %v %s", err, raw)
	}
	lines := logctxtest.Lines(t, logctxtest.Without(t, raw, "work_phase"))
	logctxtest.RequireCommon(t, lines, "lifecycle-prepare")
	if len(lines) != 1 || lines[0]["msg"] != "lifecycle_prepare_failed" || lines[0]["level"] != "ERROR" || lines[0]["codebuild_build_id"] != "build:lifecycle" {
		t.Fatalf("unexpected startup logs: %v", lines)
	}
}

func TestBrowserInstallFailureKeepsConfigurationDiagnosis(t *testing.T) {
	if os.Getenv("MAR_TEST_BROWSER_INSTALL_FAILURE") == "1" {
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBrowserInstallFailureKeepsConfigurationDiagnosis$")
	cmd.Env = append(os.Environ(), "MAR_TEST_BROWSER_INSTALL_FAILURE=1", "MAR_BROWSER_PHASE=bootstrap",
		"MAR_INITIAL_ADMIN_ID=1", "MAR_EXPECTED_ACCOUNT=111111111111", "AWS_REGION=us-east-1",
		"MAR_INSTALL_CACHE_BUCKET=fixture-bucket", "MAR_RELEASE_ID="+strings.Repeat("a", 64),
		"MAR_INSTALL_DEADLINE="+time.Now().Add(time.Minute).Format(time.RFC3339Nano),
		"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_PROFILE=PRIVATE_PROFILE")
	raw, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		t.Fatalf("unexpected startup exit: %v %s", err, raw)
	}
	lines := logctxtest.Lines(t, logctxtest.Without(t, raw, "work_phase"))
	logctxtest.RequireCommon(t, lines, "browser-install")
	if len(lines) != 1 || lines[0]["msg"] != "browser_install_failed" || lines[0]["level"] != "ERROR" ||
		lines[0]["reason"] != "installation_failed" || lines[0]["error_types"] == nil || lines[0]["message"] != nil ||
		lines[0]["detail"] != "AWS configuration could not be loaded; check the AWS credential and region configuration" ||
		strings.Contains(string(raw), "PRIVATE_PROFILE") {
		t.Fatalf("installation diagnostics: %s", raw)
	}
}
