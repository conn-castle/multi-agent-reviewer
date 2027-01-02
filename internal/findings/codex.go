package findings

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// DispatchAgent uses one Agent Layer contract for all supported agents.
type DispatchAgent struct {
	reviewer.Config
}

func (n DispatchAgent) Run(ctx context.Context, req Request) (returnedErr error) {
	if err := validateNormalizeRequest(req); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, DefaultTimeout)
	ctx = logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
	defer cancel()
	validate, err := operationValidator(req)
	if err != nil {
		return err
	}
	agent := req.Agent
	binary, err := n.ResolveBinary(agent, "al", "/usr/local/bin/al")
	if err != nil {
		return err
	}
	home, auth, work, checkAuth, err := n.IsolatedInvocationRuntime(agent)
	if err != nil {
		return err
	}
	// Nothing runs before the first turn, so there is nothing left to stop.
	dispatch := &dispatchConversation{agent: agent, stopped: true}
	defer func() { returnedErr = reviewer.CombineRunAuthCheck(returnedErr, checkAuth(ctx, dispatch.stopped)) }()
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		return err
	}
	prompt, err := buildPrompt(req)
	if err != nil {
		return err
	}
	stateName, artifactStream := "findings.json", "finding-artifact"
	if req.Operation == OpConsolidate {
		stateName, artifactStream = "groups.json", "group-artifact"
	}
	statePath := filepath.Join(work, stateName)
	nativeEnv, err := n.DispatchEnvironment(agent, home, auth, work)
	if err != nil {
		return err
	}
	spec := reviewer.ProcessSpec{Path: binary, Dir: work, Credential: n.Credential,
		ExtraEnv: append(nativeEnv, []reviewer.EnvAssignment{
			{Name: "AL_VERSION", Value: agentLayerVersion}, {Name: "AL_NO_NETWORK", Value: "1"},
		}...)}
	if req.Operation == OpNormalize {
		// The prompt names this variable; the source stays an absolute file
		// path and its bytes never enter the prompt.
		spec.ExtraEnv = append(spec.ExtraEnv, reviewer.EnvAssignment{Name: "MAR_FINDINGS_SOURCE", Value: req.InputPath},
			reviewer.EnvAssignment{Name: "MAR_FINDINGS_STATE", Value: statePath})
	} else {
		spec.ExtraEnv = append(spec.ExtraEnv, reviewer.EnvAssignment{Name: "MAR_GROUPS_INPUT", Value: req.InputPath},
			reviewer.EnvAssignment{Name: "MAR_GROUPS_STATE", Value: statePath})
	}
	if err := prepareAgentDispatchProject(ctx, spec, agent); err != nil {
		return err
	}
	var grokConfig map[string]string
	if agent == reviewer.Grok {
		grokConfig, err = prepareGrokDispatch(ctx, spec, home, auth)
		if err != nil {
			return err
		}
	}
	sequence := n.Config.NewProcessSequence(ctx)
	defer func() { returnedErr = sequence.Finish(returnedErr) }()
	dispatch.spec, dispatch.sequence = spec, sequence
	defer func() { returnedErr = reviewer.WithSecondary(returnedErr, dispatch.close(ctx)) }()
	var turns []TurnRecord
	var validationErr, lastErr error
	retryAttempt := 0
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return reviewer.WithSecondary(ctx.Err(), lastErr)
		}
		if !fitsCallLogBudget(turns, prompt) {
			return correctionExhausted(dispatch.handle, validationErr)
		}
		if attempt > 1 && agent == reviewer.Grok {
			if err := checkGrokDispatchConfig(grokConfig, work, home, auth); err != nil {
				return reviewer.WithSecondary(err, lastErr)
			}
		}
		turn := TurnRecord{Number: attempt, Started: time.Now().UTC()}
		if validationErr != nil {
			turn.Feedback = string(prompt)
		}
		before := snapshotStateFile(statePath)
		observation, runErr := dispatch.turn(ctx, req, prompt, attempt, attempt == retryAttempt)
		if runErr != nil {
			runErr = reviewer.WithSecondary(runErr, dispatch.close(ctx))
			if dispatch.invocation != "" && !dispatch.stopped {
				sequence.EvidenceGap("Agent Layer termination was unconfirmed when artifacts were captured")
			}
		}
		record, stderr, evidenceErr := dispatch.retainArtifacts()
		turn.SessionID, turn.InvocationID, turn.ProviderSessionID = dispatch.handle, dispatch.invocation, record.ProviderSessionID
		runErr = reviewer.WithSecondary(runErr, evidenceErr)
		retryable := false
		if runErr == nil && observation.State != "completed" {
			runErr, retryable = classifyDispatchFailure(agent, observation, record, stderr)
			// Check before forensic inspection can discard invalid tool state.
			retryable = retryable && retryAttempt == 0 && before.valid &&
				(validationErr != nil || !before.exists) && snapshotStateFile(statePath) == before
		}
		zero(stderr)
		var raw InspectedRaw
		var readErr error
		if runErr == nil {
			raw, readErr = dispatch.answer(observation)
			if readErr == nil {
				readErr = n.Config.CheckOutput(raw.Body)
			}
			if readErr == nil {
				turn.Output, turn.OutputSHA256 = string(raw.Body), raw.SHA256
			}
			if reviewer.Classify(readErr) == reviewer.CredentialDetected {
				turn.OutputSHA256 = raw.SHA256
				_ = os.Remove(observation.ResultPath)
				_ = os.Remove(statePath)
			}
		}
		// Preserve group state as forensic evidence even when native work failed.
		// A saved artifact never changes that failure into success.
		if (runErr == nil || req.Operation == OpConsolidate) && (readErr == nil || reviewer.Classify(readErr) == reviewer.InvalidOutput) {
			zero(raw.Body)
			raw, readErr = InspectRawFile(statePath)
			if req.Operation == OpConsolidate && reviewer.Classify(readErr) == reviewer.InvalidOutput {
				readErr = classified(reviewer.InvalidOutput, "group", "group state is missing or unreadable; use reviewer groups tools and finish")
			}
			if readErr == nil {
				readErr = n.Config.CheckOutput(raw.Body)
			}
			if readErr == nil {
				turn.Artifact, turn.ArtifactSHA256 = string(raw.Body), raw.SHA256
				sequence.Snapshot(artifactStream, raw.Body)
			}
			if reviewer.Classify(readErr) == reviewer.CredentialDetected {
				turn.ArtifactSHA256 = raw.SHA256
				_ = os.Remove(statePath)
			}
		}
		err = runErr
		if err == nil {
			err = readErr
			if err == nil {
				err = validate(raw.Body)
			}
		}
		if ctx.Err() != nil {
			err = reviewer.WithSecondary(ctx.Err(), err)
		}
		turn.Completed, turn.Classification, turn.Failure = time.Now().UTC(), string(reviewer.Classify(err)), reviewer.FailureMessage(err)
		turns = append(turns, turn)
		if historyErr := retainTurns(req.OutputPath, turns); historyErr != nil {
			zero(raw.Body)
			return reviewer.WithSecondary(err, historyErr)
		}
		if err == nil {
			if req.Operation == OpConsolidate {
				// The validated tool document is the sole application result.
				// Strip tool bookkeeping for the unchanged host rendering contract.
				var doc GroupDocument
				if decodeErr := strictGroupJSON(raw.Body, &doc); decodeErr != nil {
					zero(raw.Body)
					return classified(reviewer.InvalidOutput, "group", "completed group state could not be read")
				}
				zero(raw.Body)
				raw.Body, err = json.Marshal(doc.Consolidation)
				if err != nil {
					return err
				}
			}
			return saveRawOutput(req.OutputPath, raw.Body)
		}
		zero(raw.Body)
		if runErr == nil && reviewer.Classify(err) == reviewer.InvalidOutput {
			if checkAuth(ctx, dispatch.stopped) != nil {
				return err
			}
			validationErr = err
			lastErr = err
			prompt = correctionPrompt(req.Operation, err)
			continue
		}
		if !retryable || reviewer.Classify(readErr) == reviewer.CredentialDetected || !fitsCallLogBudget(turns, prompt) || checkAuth(ctx, dispatch.stopped) != nil {
			return err
		}
		if !waitStartupRetry(ctx) {
			return reviewer.WithSecondary(ctx.Err(), err)
		}
		// Reuse this prompt, including any correction feedback, exactly once.
		lastErr = err
		retryAttempt = attempt + 1
	}
}

func fitsCallLogBudget(turns []TurnRecord, prompt []byte) bool {
	encoded, _ := json.Marshal(turns)
	return len(encoded)+12*OutputLimitBytes+len(prompt)+8192 <= CallLogLimitBytes
}

func waitStartupRetry(ctx context.Context) bool {
	const delay = time.Second
	const minRemaining = dispatchLaunchTimeout + 3*time.Second
	if ctx.Err() != nil {
		return false
	}
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline && time.Until(deadline) < delay+minRemaining {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		if ctx.Err() != nil {
			return false
		}
		return !hasDeadline || time.Until(deadline) >= minRemaining
	}
}

type stateFileSnapshot struct {
	exists bool
	sha256 string
	valid  bool
}

func snapshotStateFile(path string) stateFileSnapshot {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return stateFileSnapshot{valid: true}
	}
	if err != nil || !info.Mode().IsRegular() {
		return stateFileSnapshot{}
	}
	body, err := readBoundedFile(path, OutputLimitBytes, "stage state")
	if err != nil {
		return stateFileSnapshot{}
	}
	sum := sha256Hex(body)
	zero(body)
	return stateFileSnapshot{exists: true, sha256: sum, valid: true}
}

// classifyDispatchFailure reports whether the failure permits a startup retry.
// Only trust stderr when non-delivery rules out model-generated prose.
func classifyDispatchFailure(agent string, obs dispatchObservation, record dispatchRecord, stderr []byte) (error, bool) {
	err := dispatchFailureForAgent(agent, obs)
	if reviewer.Classify(err) != reviewer.NativeFailed || !record.preDelivery(agent, obs) || len(stderr) > preDeliveryStderrLimit {
		return err, false
	}
	if len(stderr) > 0 {
		if diagnostic := classifyDispatchDiagnostic(agent, stderr); diagnostic != nil {
			return diagnostic, false
		}
	}
	reason := dispatchTerminalReason(agent, obs.Error)
	return err, record.TerminalExitCode == dispatchExitTargetFailure && !strings.HasPrefix(reason, agent+" ACP authenticate failed:")
}

// dispatchFailureForAgent classifies an invocation that ended without completing.
// Only the Codex terminal reason that Agent Layer reports can classify a
// quota; the same sentence quoted anywhere else is not that reason.
func dispatchFailureForAgent(agent string, observation dispatchObservation) error {
	if observation.State == "failed" {
		reason := dispatchTerminalReason(agent, observation.Error)
		acp, ok := strings.CutPrefix(reason, agent+" ACP ")
		if observation.FailureKind == "auth_required" || prelaunchAuthFailure(agent, observation.Error) ||
			(ok && (agent == reviewer.Antigravity || agent == reviewer.Grok) && acpSetupAuthRequired.MatchString(acp)) {
			return classified(reviewer.AuthenticationRequired, "dispatch", "sign-in is required; connect or reconnect "+ProviderHeading(agent)+" in Connections")
		}
		if reason != "" {
			if err := classifyDispatchDiagnostic(agent, []byte(reason)); err != nil {
				return err
			}
		}
	}
	return classified(reviewer.NativeFailed, "dispatch", "the provider's tool stopped before finishing; check the logs for this run")
}

// Match the setup method and JSON-RPC code, never a quoted error in the message.
var acpSetupAuthRequired = regexp.MustCompile(`^(initialize|authenticate|session/new|session/resume|set (model|reasoning_effort) "[^"]*") failed: RPC error -32000:`)

// Agent Layer's pre-launch sign-in checks have no provider error marker.
func prelaunchAuthFailure(agent, text string) bool {
	var prefix string
	switch agent {
	case reviewer.Claude:
		prefix = "Claude reports no login."
	case reviewer.Muse:
		prefix = "Muse login file is missing."
	case reviewer.Codex:
		prefix = "Codex login status check failed."
	default:
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(text), prefix) {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(dispatchTerminalReason(agent, text)), prefix)
}

func classifyDispatchDiagnostic(agent string, text []byte) error {
	if agent == reviewer.Codex {
		if message, limited := reviewer.CodexUsageLimitMessage(string(text)); limited {
			return classified(reviewer.UsageLimit, "dispatch", "Codex "+message)
		}
		return nil
	}
	if class, message, recognized := reviewer.ClassifyTerminalDiagnostic(agent, text); recognized {
		return classified(class, "dispatch", message)
	}
	return nil
}

func dispatchTerminalReason(agent, text string) string {
	if reason, ok := strings.CutPrefix(text, agent+" dispatch did not complete: "); ok {
		return reason
	}
	const marker = "; last provider error: "
	if i := strings.LastIndex(text, marker); i >= 0 {
		return text[i+len(marker):]
	}
	return ""
}

func buildPrompt(req Request) ([]byte, error) {
	instruction, _, err := InstructionFor(req.Operation)
	if err != nil {
		return nil, err
	}
	input, err := readBoundedFile(req.InputPath, ModelInputLimitBytes, "composed model input")
	if err != nil {
		return nil, err
	}
	defer zero(input)
	if req.Operation == OpNormalize {
		return []byte(instruction), nil
	}
	return []byte(instruction + "\n\nInput file: " + reviewer.QuoteTOML(req.InputPath) + "\nOutput schema file: " + reviewer.QuoteTOML(req.SchemaPath)), nil
}

func readBoundedFile(path string, limit int, label string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, classified(reviewer.InvalidRequest, "request", label+" could not be read")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, classified(reviewer.InvalidRequest, "request", label+" is not a regular file")
	}
	if info.Size() > int64(limit) {
		return nil, classified(reviewer.InvalidRequest, "request", label+" exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	if err != nil || int64(n) != info.Size() {
		zero(body)
		return nil, classified(reviewer.InvalidRequest, "request", label+" could not be read")
	}
	return body, nil
}

func saveRawOutput(dest string, body []byte) error {
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		zero(body)
		if os.IsExist(err) {
			return classified(reviewer.InvalidOutput, "output", "output path already exists")
		}
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be created")
	}
	success := false
	defer func() {
		_ = out.Close()
		if !success {
			_ = os.Remove(dest)
		}
	}()
	if _, err := out.Write(body); err != nil {
		zero(body)
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be written")
	}
	if err := out.Close(); err != nil {
		zero(body)
		return classified(reviewer.LaunchFailed, "output", "normalized output could not be closed")
	}
	zero(body)
	success = true
	return nil
}

func validateNormalizeRequest(req Request) error {
	if !reviewsettings.Known(req.Agent) {
		return classified(reviewer.InvalidRequest, "request", "normalizer agent is unsupported")
	}
	switch {
	case req.InputPath == "":
		return classified(reviewer.InvalidRequest, "request", "input path is required")
	case !filepath.IsAbs(req.InputPath):
		return classified(reviewer.InvalidRequest, "request", "input path must be absolute")
	case req.SchemaPath == "":
		return classified(reviewer.InvalidRequest, "request", "schema path is required")
	case !filepath.IsAbs(req.SchemaPath):
		return classified(reviewer.InvalidRequest, "request", "schema path must be absolute")
	case req.OutputPath == "":
		return classified(reviewer.InvalidRequest, "request", "output path is required")
	case !filepath.IsAbs(req.OutputPath):
		return classified(reviewer.InvalidRequest, "request", "output path must be absolute")
	case req.Model == "":
		return classified(reviewer.InvalidRequest, "request", "model is required")
	case req.Reasoning == "":
		return classified(reviewer.InvalidRequest, "request", "reasoning is required")
	}
	if req.Agent == reviewer.Antigravity {
		selection := reviewsettings.AgentSelection{Agent: req.Agent, Selection: reviewsettings.Selection{Model: req.Model, Reasoning: req.Reasoning}}
		if err := selection.Validate(); err != nil {
			return classified(reviewer.InvalidRequest, "request", err.Error())
		}
	}
	if _, _, err := InstructionFor(req.Operation); err != nil {
		return err
	}
	for _, item := range []struct {
		path  string
		label string
	}{
		{req.InputPath, "input path"},
		{req.SchemaPath, "schema path"},
	} {
		info, err := os.Stat(item.path)
		if err != nil || !info.Mode().IsRegular() {
			return classified(reviewer.InvalidRequest, "request", item.label+" must be an existing regular file")
		}
	}
	if _, err := os.Lstat(req.OutputPath); err == nil {
		return classified(reviewer.InvalidOutput, "request", "output path already exists")
	} else if !os.IsNotExist(err) {
		return classified(reviewer.InvalidRequest, "request", "output path is not usable")
	}
	parent := filepath.Dir(req.OutputPath)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return classified(reviewer.InvalidRequest, "request", "output parent directory must exist")
	}
	return nil
}
