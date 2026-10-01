package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestStartupConfigurationFailuresHaveStableReasons(t *testing.T) {
	complete := map[string]string{"MAR_AUTH_TABLE": "auth", "MAR_CODEX_AUTH_MACHINE": "arn:aws:states:us-east-1:123456789012:stateMachine:codex"}
	for _, tc := range []struct {
		name, unset, reason, detail string
	}{
		{"auth table", "MAR_AUTH_TABLE", "auth_table_unset", "management auth table is not configured"},
		{"codex machine", "MAR_CODEX_AUTH_MACHINE", "codex_machine_unset", "Codex connection workflow is not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{}
			for k, v := range complete {
				if k != tc.unset {
					values[k] = v
				}
			}
			_, err := newHandler(aws.Config{Region: "us-east-1"}, env(values))
			if err == nil {
				t.Fatal("missing configuration accepted")
			}
			var buf bytes.Buffer
			logStartupFailure(slog.New(slog.NewJSONHandler(&buf, nil)), err)
			var record map[string]any
			if json.Unmarshal(buf.Bytes(), &record) != nil {
				t.Fatalf("startup failure is not one JSON record: %q", buf.String())
			}
			if record["level"] != "ERROR" || record["msg"] != "management_startup_failed" || record["reason"] != tc.reason || record["detail"] != tc.detail {
				t.Fatalf("record=%v", record)
			}
		})
	}
	h, err := newHandler(aws.Config{Region: "us-east-1"}, env(complete))
	if err != nil || h.Connections == nil || h.Connections.Machine != complete["MAR_CODEX_AUTH_MACHINE"] || h.Settings == nil || h.Config == nil {
		t.Fatalf("complete configuration: %+v %v", h, err)
	}
}

func TestStartupFailureLogsCauseTypeNotText(t *testing.T) {
	var buf bytes.Buffer
	cause := errors.New("raw shared config text")
	logStartupFailure(slog.New(slog.NewJSONHandler(&buf, nil)), &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: cause})
	if strings.Contains(buf.String(), "raw shared config text") || !strings.Contains(buf.String(), `"reason":"aws_config_unavailable"`) || !strings.Contains(buf.String(), `"error_type":"*errors.errorString"`) {
		t.Fatalf("record=%s", buf.String())
	}
}

func TestStartupConnectsMuseWorkflow(t *testing.T) {
	const museMachine = "arn:aws:states:us-east-1:123456789012:stateMachine:muse"
	h, err := newHandler(aws.Config{Region: "us-east-1"}, env(map[string]string{
		"MAR_AUTH_TABLE":         "auth",
		"MAR_CODEX_AUTH_MACHINE": "arn:aws:states:us-east-1:123456789012:stateMachine:codex",
		"MAR_MUSE_AUTH_MACHINE":  museMachine,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if h.Connections.Machines["muse"] != museMachine {
		t.Fatal("Muse setup cannot reach the workflow supplied by the deployment")
	}
}
