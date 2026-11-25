package findings

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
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
	defer func() { returnedErr = reviewer.CombineRunAuthCheck(returnedErr, checkAuth()) }()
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
	sequence := n.Config.NewProcessSequence(ctx)
	defer func() { returnedErr = sequence.Finish(returnedErr) }()
	dispatch := &dispatchConversation{spec: spec, sequence: sequence, agent: agent}
	defer func() { returnedErr = reviewer.WithSecondary(returnedErr, dispatch.close(ctx)) }()
	var turns []TurnRecord
	var validationErr error
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return reviewer.WithSecondary(ctx.Err(), validationErr)
		}
		encoded, _ := json.Marshal(turns)
		if len(encoded)+12*OutputLimitBytes+len(prompt)+8192 > CallLogLimitBytes {
			return correctionExhausted(dispatch.handle, validationErr)
		}
		turn := TurnRecord{Number: attempt, Started: time.Now().UTC()}
		if attempt > 1 {
			prompt = correctionPrompt(req.Operation, validationErr)
			turn.Feedback = string(prompt)
		}
		observation, runErr := dispatch.turn(ctx, req, prompt, attempt)
		if runErr != nil {
			runErr = reviewer.WithSecondary(runErr, dispatch.close(ctx))
			if dispatch.invocation != "" && !dispatch.stopped {
				sequence.EvidenceGap("Agent Layer termination was unconfirmed when artifacts were captured")
			}
		}
		evidenceErr := dispatch.retainArtifacts()
		turn.SessionID, turn.InvocationID, turn.ProviderSessionID = dispatch.handle, dispatch.invocation, dispatch.turnProviderSession
		runErr = reviewer.WithSecondary(runErr, evidenceErr)
		if runErr == nil && observation.State != "completed" {
			runErr = dispatchFailureForAgent(agent, observation)
		}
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
		validationErr = nil
		if err == nil {
			err = readErr
			if err == nil {
				err = validate(raw.Body)
			}
			if reviewer.Classify(err) == reviewer.InvalidOutput {
				validationErr = err
			}
		}
		if ctx.Err() != nil {
			err = reviewer.WithSecondary(ctx.Err(), err)
			validationErr = nil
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
		if validationErr == nil {
			return err
		}
	}
}

// dispatchFailure classifies an invocation that ended without completing.
// Only the Codex terminal reason that Agent Layer reports can classify a
// quota; the same sentence quoted anywhere else is not that reason.
func dispatchFailure(observation dispatchObservation) error {
	return dispatchFailureForAgent(reviewer.Codex, observation)
}

func dispatchFailureForAgent(agent string, observation dispatchObservation) error {
	if observation.State == "failed" {
		reason := dispatchTerminalReason(agent, observation.Error)
		if agent == reviewer.Codex {
			if message, limited := reviewer.CodexUsageLimitMessage(reason); limited {
				return classified(reviewer.UsageLimit, "dispatch", "Codex "+message)
			}
		} else if class, message, recognized := reviewer.ClassifyTerminalDiagnostic(agent, []byte(reason)); recognized {
			return classified(class, "dispatch", message)
		}
	}
	return classified(reviewer.NativeFailed, "dispatch", "Agent Layer invocation failed; see retained dispatch evidence")
}

// codexTerminalReason extracts the provider's reason from an Agent Layer
// error: a turn.failed reason follows the "did not complete" prefix, and the
// last provider error follows the final marker appended to an exit failure.
func codexTerminalReason(text string) string {
	return dispatchTerminalReason(reviewer.Codex, text)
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
