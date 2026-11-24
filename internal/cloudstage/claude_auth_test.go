package cloudstage

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestClaudeNativeTokenCapture(t *testing.T) {
	const approval = "https://claude.com/cai/oauth/authorize?code=true&response_type=code&state=synthetic&code_challenge=synthetic"
	const token = "sk-ant-oat01-synthetic_test_credential_only_1234567890"
	const success = "Long-lived authentication token created successfully!\nYour OAuth token (valid for 1 year):\n" + token + "\nStore this token securely."
	for _, test := range []struct {
		name, output, exit string
		saveErr            bool
		wantClass          reviewer.Classification
	}{
		{"success-stays-interactive", success, "sleep 30", false, reviewer.Success},
		{"no-token", "no token", "0", false, reviewer.InvalidOutput},
		{"native-failure", token, "1", false, reviewer.AuthenticationRequired},
		{"store-failure", success, "sleep 30", true, reviewer.ArtifactTransfer},
		{"rejected-stays-interactive", "OAuth error: Invalid code. Please make sure the full code was copied", "sleep 30", false, reviewer.AuthenticationRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			t.Setenv("MAR_LOG_LEVEL", "DEBUG")
			logctx.Start(&logs, "auth", logctx.TaskARN, logbudget.TaskARN)
			defer slog.SetDefault(previous)
			root := t.TempDir()
			path := filepath.Join(root, "claude")
			end := "exit " + test.exit
			if strings.HasPrefix(test.exit, "sleep") {
				end = test.exit
			}
			// Claude prints the full approval link only when the sign-in run asks for it.
			body := "#!/bin/sh\n[ \"$CLAUDE_CODE_FULL_SIGN_IN_LINK\" = 1 ] || exit 3\nprintf '%s\\n' '" + approval + "'\nread code\nprintf '%s\\n' '" + test.output + "'\n" + end + "\n"
			if err := os.WriteFile(path, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			api := &authSSM{values: map[string]string{}}
			h, err := authhandoff.New(api, authhandoff.Binding{Provider: "claude", AttemptID: "synthetic", HandoffID: "synthetic", CheckpointParameter: "/test/checkpoint", ResponseParameter: "/test/response"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			done := make(chan error, 1)
			saved := ""
			go func() {
				done <- runClaudeAuth(ctx, path, []string{"PATH=/usr/bin:/bin"}, root, nil, h, func(ctx context.Context, value string) error {
					saved = value
					if test.saveErr {
						return storeClaudeToken(ctx, &authSSM{putErr: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "synthetic SDK text"}}, h, value)
					}
					return nil
				})
			}()
			for {
				checkpoint, found, err := h.PeekCheckpoint(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if found {
					if checkpoint.URL != approval || !ValidApprovalCheckpoint("claude", checkpoint) {
						t.Fatal("invalid approval")
					}
					break
				}
				select {
				case err := <-done:
					t.Fatalf("ended before approval: %v", err)
				case <-ctx.Done():
					t.Fatal("no approval")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if err := h.PutResponse(ctx, "synthetic-authorization-code"); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("native result was ignored until timeout")
			}
			// Each distinct failure keeps its own stable classification.
			if got := reviewer.Classify(err); got != test.wantClass {
				t.Fatalf("classification=%s want %s: %v", got, test.wantClass, err)
			}
			if test.saveErr {
				if detail, ok := artifacts.ServiceDetails(err); !ok || detail.Code != "ThrottlingException" || strings.Contains(err.Error(), "synthetic SDK text") {
					t.Fatalf("store failure lost its service code or leaked SDK text: %v", err)
				}
			}
			if err == nil && saved != token {
				t.Fatal("wrong token stored")
			}
			for _, event := range []string{"native_started", "approval_ready", "response_received", "response_written_to_native"} {
				if !strings.Contains(logs.String(), `"event":"`+event+`"`) {
					t.Fatalf("missing lifecycle event %s", event)
				}
			}
			if err == nil && !strings.Contains(logs.String(), `"event":"native_success_observed"`) {
				t.Fatal("missing native success timing")
			}
			stops := 0
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == "stop_requested" {
					stops++
					if line["reason"] != "sign_in_ended" || line["target"] != "native_process" || line["level"] != "WARN" ||
						line["output_saved"] != nil || line["target_task_arn"] != nil {
						t.Fatalf("unexpected sign-in stop: %v", line)
					}
				}
			}
			wantStops := 0
			if strings.HasPrefix(test.exit, "sleep") {
				wantStops = 1
			}
			if stops != wantStops {
				t.Fatalf("want %d actual sign-in stops, got %d", wantStops, stops)
			}
			for _, secret := range []string{approval, token, "synthetic-authorization-code"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatal("native lifecycle log leaked secrets")
				}
			}
			if test.exit == "1" && saved != "" {
				t.Fatal("failed native login wrote credentials")
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			for _, v := range api.values {
				if strings.Contains(v, token) {
					t.Fatal("durable token leaked into handoff")
				}
			}
			if err == nil {
				logbudgettest.Shared(t, "native provider sign-in (Claude)", 1, 0, logs.Bytes())
			}
		})
	}
}

// Optional direct test of the pinned native CLI, using only synthetic invalid
// authorization material. The native exchange must reject promptly, not leave
// the long pasted code sitting in its input field until the task times out.
func TestClaudeNativeLongPasteSubmits(t *testing.T) {
	path := os.Getenv("MAR_TEST_CLAUDE_NATIVE_PATH")
	if path == "" {
		t.Skip("set MAR_TEST_CLAUDE_NATIVE_PATH to exercise installed native CLI")
	}
	api := &authSSM{values: map[string]string{}}
	h, err := authhandoff.New(api, authhandoff.Binding{Provider: "claude", AttemptID: "synthetic", HandoffID: "synthetic", CheckpointParameter: "/test/checkpoint", ResponseParameter: "/test/response"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runClaudeAuth(ctx, path, append(os.Environ(), "BROWSER=true"), t.TempDir(), nil, h, func(context.Context, string) error { return errors.New("invalid code must never save credentials") })
	}()
	for {
		if _, found, err := h.PeekCheckpoint(ctx); err != nil {
			t.Fatal(err)
		} else if found {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("native exited before approval: %v", err)
		case <-ctx.Done():
			t.Fatal("native approval timed out")
		case <-time.After(20 * time.Millisecond):
		}
	}
	start := time.Now()
	if err := h.PutResponse(ctx, strings.Repeat("synthetic", 20)+"#synthetic-state"); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err == nil || !strings.Contains(err.Error(), "Claude rejected") || time.Since(start) > 15*time.Second {
		t.Fatalf("long paste did not trigger native exchange promptly: %v (%s)", err, time.Since(start))
	}
}

func TestClaudeTokenRequiresCompleteFrame(t *testing.T) {
	const token = "sk-ant-oat01-synthetic_test_credential_only_1234567890"
	frame := []byte("Long-lived authentication token created successfully!\r\nYour OAuth token:\r\n\x1b[32m" + token + "\x1b[0m\r\nStore this token securely.")
	for i := 0; i < len(frame); i++ {
		got, err := claudeAuthResult(frame[:i])
		if got != "" || err != nil {
			t.Fatalf("partial frame accepted at %d: %v", i, err)
		}
	}
	got, err := claudeAuthResult(frame)
	if got != token || err != nil {
		t.Fatalf("complete frame not captured: %v", err)
	}
}

func TestApprovalBoundary(t *testing.T) {
	const partial = "https://claude.com/cai/oauth/authorize?code=true&response_type=code&code_challenge=challenge&state=partial"
	if firstProviderURL("claude", partial) != "" {
		t.Fatal("partial PKCE URL published")
	}
	if firstProviderURL("claude", partial+"complete\x07") != partial+"complete" {
		t.Fatal("complete native URL not recognized")
	}
	for _, raw := range []string{"https://evil.example/cai/oauth/authorize?code=true&response_type=code&state=x&code_challenge=x", "https://claude.com.evil.example/cai/oauth/authorize?code=true&response_type=code&state=x&code_challenge=x", "https://accounts.x.ai/oauth2/device-evil"} {
		if validProviderURL("claude", raw) || validProviderURL("grok", raw) {
			t.Fatal("untrusted URL accepted")
		}
	}
	for _, raw := range []string{"sk-ant-oat01-should-not-be-pasted", "code\x1b[31m", "code\rcommand", strings.Repeat("x", 2049)} {
		if ValidAuthorizationResponse(raw) {
			t.Fatal("invalid authorization response accepted")
		}
	}
}
