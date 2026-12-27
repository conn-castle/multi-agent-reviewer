package cloudstage

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/creack/pty"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const claudeSetupParameter = "/multi-agent-reviewer/claude/setup-token"

var claudeTokenPattern = regexp.MustCompile(`sk-ant-oat01-[A-Za-z0-9_-]{20,512}`)

func authenticateClaude(ctx context.Context, req AuthRequest) (Outcome, error) {
	if err := PrepareNativeRuntime(); err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, authClass(reviewer.Claude, reviewer.LaunchFailed, "aws-config", "MAR could not load its AWS settings for Claude sign-in; check the sign-in task's AWS role and region", err)
	}
	api := ssm.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE")))
	h, err := authhandoff.New(api, authhandoff.Binding{Provider: req.Provider, AttemptID: req.AttemptID, HandoffID: req.HandoffID, CheckpointParameter: req.CheckpointParameter, ResponseParameter: req.ResponseParameter, ResultParameter: req.ResultParameter})
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + RuntimeRoot + "/home", "CLAUDE_CONFIG_DIR=" + RuntimeRoot + "/claude-login", "LANG=C.UTF-8", "TERM=xterm-256color", "BROWSER=true", "DISABLE_AUTOUPDATER=1"}
	logctx.Phase(ctx, "launch_sign_in")
	err = runClaudeAuth(ctx, "/opt/providers/claude/claude", env, RuntimeRoot, NativeCredential(), h, func(ctx context.Context, token string) error {
		return storeClaudeToken(ctx, api, h, token)
	})
	h.Progress(ctx, "cleanup_starting")
	return finishNativeAuth(ctx, req.Provider, err, h.Cleanup)
}

// storeClaudeToken writes the captured token to its canonical parameter and
// then confirms the connection. The SSM error code stays in the chain; SDK
// error text never reaches the returned message.
func storeClaudeToken(ctx context.Context, api authhandoff.SSMClient, h *authhandoff.Handoff, token string) error {
	logctx.Phase(ctx, "commit_credentials")
	_, err := api.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(claudeSetupParameter), Value: aws.String(token), Type: types.ParameterTypeSecureString, Overwrite: aws.Bool(true)})
	if err != nil {
		return authClass(reviewer.Claude, reviewer.ArtifactTransfer, "credential-store", "MAR could not save the Claude sign-in; reconnect to try again",
			artifacts.ServiceFailure(ctx, "SSM", "PutParameter", "claude-setup-token", err))
	}
	h.Progress(ctx, "credentials_saved")
	return h.PublishConnected(ctx)
}

// Native output is private to this process. Only the approval URL is published;
// the long-lived token goes directly from memory to its canonical SSM parameter.
func runClaudeAuth(ctx context.Context, path string, env []string, work string, credential *syscall.Credential, h *authhandoff.Handoff, save func(context.Context, string) error) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, path, "setup-token")
	// Request the full sign-in URL with the OAuth state and PKCE parameters
	// required by the browser approval handoff.
	cmd.Env, cmd.Dir = append(slices.Clip(env), "CLAUDE_CODE_FULL_SIGN_IN_LINK=1"), work
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
	cmd.WaitDelay = authWaitHangDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		logctx.StopRequested(ctx, "sign_in_ended", "native_process")
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 4096})
	if err != nil {
		return authClass(reviewer.Claude, reviewer.LaunchFailed, "auth", "Claude sign-in could not start; check the MAR worker image", err)
	}
	defer terminal.Close()
	h.Progress(ctx, "native_started")
	reads := make(chan ptyRead, 1)
	go readPTY(runCtx, terminal, reads)
	waited := make(chan error, 1)
	go func(out chan<- error) { out <- cmd.Wait() }(waited)
	defer func() {
		cancel()
		if waited != nil {
			select {
			case <-waited:
			case <-time.After(5 * time.Second):
			}
		}
	}()
	responses := make(chan authResponse, 1)
	go func(out chan<- authResponse) {
		value, err := h.WaitResponse(runCtx)
		out <- authResponse{value: value, err: err}
	}(responses)
	var output []byte
	defer func() { clear(output) }()
	published, submitted, ended := false, false, false
	observed := map[string]bool{}
	var processErr error
	for {
		if submitted {
			token, stateErr := claudeAuthResult(output)
			if stateErr != nil {
				h.Progress(ctx, "native_result_rejected")
				return stateErr
			}
			if token != "" {
				h.Progress(ctx, "native_success_observed")
				// setup-token renders its result in an interactive screen. Do not
				// wait for that screen to exit before persisting the complete token.
				if ended && processErr != nil {
					return nativeAuthExit(reviewer.Claude, "Claude sign-in did not complete; reconnect to retry", processErr)
				}
				cancel()
				if waited != nil {
					select {
					case <-waited:
						waited = nil
					case <-time.After(5 * time.Second):
						return reviewerClass(reviewer.Claude, reviewer.NativeFailed, "auth", "the Claude sign-in process did not stop; reconnect to try again")
					}
				}
				return save(ctx, token)
			}
		}
		if ended && reads == nil {
			if processErr != nil {
				return nativeAuthExit(reviewer.Claude, "Claude sign-in did not complete; reconnect to retry", processErr)
			}
			if !submitted {
				return reviewerClass(reviewer.Claude, reviewer.AuthenticationRequired, "auth", "Claude sign-in ended before a code was submitted; reconnect to retry")
			}
			return reviewerClass(reviewer.Claude, reviewer.InvalidOutput, "auth", "Claude did not confirm the sign-in; reconnect to try again")
		}
		select {
		case <-ctx.Done():
			h.Progress(ctx, "native_wait_timed_out_or_cancelled")
			return ctx.Err()
		case processErr = <-waited:
			h.Progress(ctx, "native_exited", nativeExitAttrs(processErr)...)
			ended = true
			waited = nil
		case item := <-reads:
			if item.err != nil {
				if !errors.Is(item.err, io.EOF) && !errors.Is(item.err, syscall.EIO) {
					return reviewerClass(reviewer.Claude, reviewer.NativeFailed, "auth", "MAR could not read the Claude sign-in screen; reconnect to try again")
				}
				reads = nil
				continue
			}
			if len(output)+len(item.body) > 1<<20 {
				return reviewerClass(reviewer.Claude, reviewer.InvalidOutput, "auth", "the Claude sign-in screen returned too much output; reconnect to try again")
			}
			output = append(output, item.body...)
			compact := strings.Join(strings.Fields(stripANSI(output)), "")
			for marker, event := range map[string]string{
				"Pastecodehereifprompted":              "native_code_prompt_observed",
				"Long-livedauthenticationtokencreated": "native_success_heading_observed",
				"sk-ant-oat01-":                        "native_token_prefix_observed",
				"OAutherror:":                          "native_error_screen_observed",
			} {
				if !observed[event] && strings.Contains(compact, marker) {
					observed[event] = true
					h.Progress(ctx, event)
				}
			}
			if !published {
				url := firstProviderURL("claude", stripANSI(output))
				if url != "" {
					if err := h.Publish(ctx, authhandoff.Checkpoint{Type: "oauth_url", URL: url, ResponseShape: "authorization-code"}); err != nil {
						return err
					}
					published = true
				}
			}
		case response := <-responses:
			responses = nil
			if response.err != nil {
				return response.err
			}
			if !published || !ValidAuthorizationResponse(response.value) {
				return reviewerClass(reviewer.Claude, reviewer.InvalidRequest, "auth", "the Claude sign-in code is not valid; reconnect and paste the full code, including the # suffix")
			}
			// Ink treats long unframed input as a paste, including trailing Enter.
			// Bracketed paste separates the code from the submit key.
			if _, err := io.WriteString(terminal, "\x1b[200~"+response.value+"\x1b[201~\r"); err != nil {
				return reviewerClass(reviewer.Claude, reviewer.NativeFailed, "auth", "MAR could not send the sign-in code to Claude; reconnect to try again")
			}
			submitted = true
			h.Progress(ctx, "response_written_to_native")
		}
	}
}

// Require the native success frame AND its footer. A token-shaped prefix in a
// partial PTY read must never become a stored (truncated) credential. Terminal
// cursor movements can replace spaces, so match labels without whitespace.
func claudeAuthResult(output []byte) (string, error) {
	plain := stripANSI(output)
	compact := strings.Join(strings.Fields(plain), "")
	if strings.Contains(compact, "OAutherror:") {
		return "", reviewerClass(reviewer.Claude, reviewer.AuthenticationRequired, "auth", "Claude rejected the sign-in code; reconnect and paste the full code, including the # suffix")
	}
	start := strings.Index(compact, "Long-livedauthenticationtokencreatedsuccessfully!")
	if start < 0 {
		return "", nil
	}
	frame := compact[start:]
	end := strings.Index(frame, "Storethistokensecurely.")
	if end < 0 {
		return "", nil
	}
	tokens := claudeTokenPattern.FindAllString(frame[:end], -1)
	if len(tokens) == 0 {
		return "", reviewerClass(reviewer.Claude, reviewer.InvalidOutput, "auth", "Claude reported success but did not return a sign-in token; reconnect to try again")
	}
	for _, other := range tokens {
		if other != tokens[0] {
			return "", reviewerClass(reviewer.Claude, reviewer.InvalidOutput, "auth", "Claude returned more than one sign-in token; reconnect to try again")
		}
	}
	return tokens[0], nil
}
