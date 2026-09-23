package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func environment(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func validEnvironment() map[string]string {
	return map[string]string{
		"MAR_GITHUB_INSTALLATION_ID":   "123",
		"MAR_DEPLOYMENT_PARAMETER":     deployment.Parameter,
		"MAR_STATE_MACHINE_ARN":        "arn:aws:states:us-east-1:123456789012:stateMachine:review",
		"MAR_BUCKET":                   "mar-dev-bucket",
		"MAR_WEBHOOK_SECRET_PARAMETER": "/multi-agent-reviewer/webhook-secret",
		"MAR_AUTH_TABLE":               "auth",
	}
}

func loaded(context.Context) (aws.Config, error) { return aws.Config{Region: "us-east-1"}, nil }

func TestStartupFailuresLogStableReasonWithoutCauseText(t *testing.T) {
	for _, tc := range []struct {
		reason, errorType string
		env               func(map[string]string)
		load              func(context.Context) (aws.Config, error)
	}{
		{"aws_config_unavailable", "*errors.errorString", func(map[string]string) {}, func(context.Context) (aws.Config, error) {
			return aws.Config{}, errors.New("raw-sdk-text")
		}},
		{"installation_config_invalid", "*strconv.NumError", func(env map[string]string) { env["MAR_GITHUB_INSTALLATION_ID"] = "raw-sdk-text" }, loaded},
		{"installation_config_invalid", "", func(env map[string]string) { env["MAR_GITHUB_INSTALLATION_ID"] = "-1" }, loaded},
		{"deployment_parameter_invalid", "", func(env map[string]string) { env["MAR_DEPLOYMENT_PARAMETER"] = "/raw-sdk-text" }, loaded},
	} {
		t.Run(tc.reason+tc.errorType, func(t *testing.T) {
			logs := captureLogs(t)
			env := validEnvironment()
			tc.env(env)
			if _, err := configure(context.Background(), environment(env), tc.load); err == nil {
				t.Fatal("invalid startup configuration accepted")
			}
			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("want one JSON record, got %q: %v", logs.String(), err)
			}
			if record["level"] != "ERROR" || record["msg"] != "webhook_startup_failed" || record["reason"] != tc.reason {
				t.Fatalf("record = %v", record)
			}
			if got, _ := record["error_type"].(string); got != tc.errorType {
				t.Fatalf("error_type = %q, want %q", got, tc.errorType)
			}
			if strings.Contains(logs.String(), "raw-sdk-text") {
				t.Fatalf("startup log copied cause text: %s", logs.String())
			}
		})
	}
}

func TestStartupWiresHandlerFromEnvironment(t *testing.T) {
	logs := captureLogs(t)
	handler, err := configure(context.Background(), environment(validEnvironment()), loaded)
	if err != nil {
		t.Fatal(err)
	}
	if handler.InstallationID != 123 || handler.Bucket != "mar-dev-bucket" || handler.Machine != "arn:aws:states:us-east-1:123456789012:stateMachine:review" || handler.Store == nil || handler.Settings == nil || handler.Deployment == nil || handler.Secret == nil || handler.SFN == nil {
		t.Fatalf("handler = %+v", handler)
	}
	if logs.Len() != 0 {
		t.Fatalf("successful startup logged: %s", logs.String())
	}
}
