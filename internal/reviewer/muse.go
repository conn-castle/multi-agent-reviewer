package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// MuseReviewer uses the native headless agent. Muse has no dedicated review
// command; the common review instruction supplies the pinned commit range.
type MuseReviewer struct{ Config }

func (r MuseReviewer) Review(ctx context.Context, req ReviewRequest) error {
	if err := validateRequest(Muse, req); err != nil {
		return err
	}
	binary, err := r.resolvedBinary(Muse, "muse", "/opt/providers/muse/muse")
	if err != nil {
		return err
	}
	inv, err := openInvocation(Muse, r.Config)
	if err != nil {
		return err
	}
	if err := requireMuseSubscription(inv.durable); err != nil {
		return inv.finish(err)
	}
	result, runErr := r.runner().Run(ctx, ProcessSpec{
		Path: binary,
		Args: []string{"exec", "--provider", "meta", "--workspace", req.CheckoutPath,
			"--model", req.Model, "--reasoning-effort", req.Reasoning,
			"--json", "--no-foreign-personal-context",
			"--user-input-auto-resolve", "--worktree", "off",
			"--disable-approval", "--disable-sandbox", reviewInstruction(req)},
		Dir:               req.CheckoutPath,
		ExtraEnv:          append(MuseEnvironment(inv.Home, inv.Auth), gitSafeEnv(req.CheckoutPath)...),
		Credential:        r.Credential,
		DiagnosticSources: []DiagnosticSource{museDiagnostic(inv.Home)},
		museSessions:      inv.Home,
	})
	if err := classifyNativeFailure(Muse, "exec", result, runErr); err != nil {
		result.zero()
		return inv.finish(err)
	}
	body, err := extractMuseStream(result.Stdout)
	result.zero()
	if err != nil {
		return inv.finish(err)
	}
	_, err = r.Config.writeOutput(Muse, req.OutputPath, body)
	return inv.finish(err)
}

// MuseEnvironment confines native settings and sessions to the invocation.
// XDG_CONFIG_HOME is the parent of auth, so $XDG_CONFIG_HOME/muse
// resolves to the invocation auth directory.
func MuseEnvironment(home, auth string) []EnvAssignment {
	return []EnvAssignment{
		{Name: "HOME", Value: home},
		{Name: "XDG_CONFIG_HOME", Value: filepath.Dir(auth)},
		{Name: "XDG_DATA_HOME", Value: filepath.Join(home, ".local", "share")},
		{Name: "TBH_CREDENTIAL_BACKEND", Value: "file"},
		{Name: "TBH_DISABLE_TELEMETRY", Value: "1"},
		{Name: "MUSE_NO_AUTO_UPDATE", Value: "1"},
	}
}

func requireMuseSubscription(root string) error {
	body, err := readConfinedCredential(root, "auth.json")
	if err != nil {
		return classified(Muse, "auth-source", AuthenticationRequired, "Muse browser sign-in is required; connect Muse in Connections")
	}
	defer zero(body)
	var auth struct {
		Providers struct {
			Meta struct {
				Mechanism   string `json:"mechanism"`
				AccessToken string `json:"access_token"`
			} `json:"meta"`
		} `json:"providers"`
	}
	// OAuth login also caches a key minted by Muse for that browser account.
	// The native mechanism, rather than the presence of api_key, distinguishes
	// subscription login from an independently supplied API key.
	if json.Unmarshal(body, &auth) != nil || auth.Providers.Meta.Mechanism != "oauth" || auth.Providers.Meta.AccessToken == "" {
		return classified(Muse, "auth-source", AuthenticationRequired, "Muse must be signed in through the browser, not with an API key; reconnect Muse in Connections")
	}
	return nil
}

func extractMuseStream(stdout []byte) ([]byte, error) {
	invalid := func(reason string) ([]byte, error) {
		return nil, classifiedReason(Muse, "native_result", InvalidOutput, "Muse did not return a complete review; check the saved provider output for this run", reason)
	}
	var runID string
	var sessionID, continuation string
	linked := false
	seenRuns := map[string]bool{}
	var body []byte
	terminal := false
	for _, line := range bytes.Split(stdout, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event struct {
			Schema int    `json:"schema_version"`
			Type   string `json:"payload_type"`
			Stream struct {
				ID, Kind string
			} `json:"stream"`
			Payload struct {
				Run struct {
					ID string `json:"id"`
				} `json:"run_stream"`
				Terminal    string `json:"terminal"`
				Reason      string `json:"reason"`
				Text        string `json:"text"`
				CommandID   string `json:"command_id"`
				CommandKind string `json:"command_kind"`
				ClientID    string `json:"client_id"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &event) != nil || event.Schema != 1 || event.Type == "" {
			return invalid("stream_event_invalid")
		}
		if event.Type == "run.lifecycle.started" && runID == "" {
			runID = event.Payload.Run.ID
			if event.Stream.Kind == "session" {
				sessionID = event.Stream.ID
			}
			seenRuns[runID] = true
			continue
		}
		// Workflow completion starts another parent turn. Accept it only when
		// the same session admits the native background-terminal command and
		// links/starts its run; a child terminal cannot complete the review.
		if sessionID != "" && event.Stream.Kind == "session" && event.Stream.ID == sessionID {
			switch event.Type {
			case "runtime.command.accepted":
				if event.Payload.ClientID == "muse-runtime-background-terminal" {
					if !terminal || continuation != "" || event.Payload.CommandKind != "turn.submit" || event.Payload.CommandID == "" || seenRuns[event.Payload.CommandID] {
						return invalid("parent_continuation_invalid")
					}
					continuation, linked = event.Payload.CommandID, false
				}
			case "session.run.linked":
				if continuation != "" && event.Payload.CommandID == continuation && event.Payload.Run.ID == continuation {
					linked = true
				}
			case "run.lifecycle.started":
				if continuation == "" || !linked || event.Payload.CommandID != continuation || event.Payload.Run.ID != continuation {
					return invalid("parent_continuation_invalid")
				}
				runID, continuation, linked = continuation, "", false
				seenRuns[runID] = true
				terminal, body = false, nil
			}
		}
		if !strings.HasPrefix(event.Type, "run.terminal.") || runID == "" || event.Payload.Run.ID != runID {
			continue
		}
		if sessionID != "" && (event.Stream.Kind != "session" || event.Stream.ID != sessionID) {
			continue
		}
		if terminal {
			return invalid("terminal_duplicate")
		}
		terminal = true
		if event.Type != "run.terminal.completed" || event.Payload.Terminal != "completed" {
			if event.Type == "run.terminal.failed" && event.Payload.Terminal == "failed" {
				if message, limited := museUsageLimitMessage(event.Payload.Reason); limited {
					return nil, classifiedReason(Muse, "native_result", UsageLimit, message, "native_usage_limit")
				}
			}
			return nil, classifiedReason(Muse, "native_result", NativeFailed, "Muse stopped before finishing the review; check the saved provider output for this run", "terminal_error")
		}
		body = []byte(event.Payload.Text)
	}
	if !terminal || continuation != "" {
		return invalid("terminal_missing")
	}
	return body, nil
}

// Only Muse's native API failure notice establishes exhausted subscription
// quota. Neither a generic 429 nor review text containing these words does.
var museQuotaNotice = regexp.MustCompile(`^API error 429(?: \[request_id=[^\]\r\n]*\])?: Subscription quota exhausted\.(?: Your usage window resets at ([^\r\n]+)\.)? \(rate_limit_error\)$`)
var museResetTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)

func museUsageLimitMessage(notice string) (string, bool) {
	match := museQuotaNotice.FindStringSubmatch(notice)
	if match == nil {
		return "", false
	}
	message := "Muse subscription quota was exhausted"
	if reset := match[1]; museResetTime.MatchString(reset) {
		if parsed, err := time.Parse(time.RFC3339, reset); err == nil {
			message += "; vendor reports usage window resets at " + parsed.UTC().Format(time.RFC3339)
		}
	}
	return message, true
}
