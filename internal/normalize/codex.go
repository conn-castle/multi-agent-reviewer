package normalize

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// CodexNormalizer uses Agent Layer dispatch for the configured Codex normalizer.
type CodexNormalizer struct {
	reviewer.Config
}

func (n CodexNormalizer) Normalize(ctx context.Context, req Request) (returnedErr error) {
	if err := validateNormalizeRequest(req); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	validate, err := operationValidator(req)
	if err != nil {
		return err
	}
	binary, err := n.ResolveBinary(reviewer.Codex, "al", "/usr/local/bin/al")
	if err != nil {
		return err
	}
	home, auth, work, checkAuth, err := n.IsolatedInvocationRuntime(reviewer.Codex)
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
	statePath := filepath.Join(work, "findings.json")
	spec := reviewer.ProcessSpec{Path: binary, Dir: work, Credential: n.Credential,
		ExtraEnv: []reviewer.EnvAssignment{
			{Name: "HOME", Value: home}, {Name: "CODEX_HOME", Value: auth},
			{Name: "CODEX_DISABLE_AUTO_UPDATE", Value: "1"},
			{Name: "AL_VERSION", Value: agentLayerVersion}, {Name: "AL_NO_NETWORK", Value: "1"},
		}}
	if req.Operation == OpExtract {
		// The prompt names this variable; the source stays an absolute file
		// path and its bytes never enter the prompt.
		spec.ExtraEnv = append(spec.ExtraEnv, reviewer.EnvAssignment{Name: "MAR_FINDINGS_SOURCE", Value: req.InputPath},
			reviewer.EnvAssignment{Name: "MAR_FINDINGS_STATE", Value: statePath})
	}
	if err := prepareDispatchProject(ctx, spec); err != nil {
		return err
	}
	sequence := n.Config.NewProcessSequence(ctx)
	defer func() { returnedErr = sequence.Finish(returnedErr) }()
	dispatch := &dispatchConversation{spec: spec, sequence: sequence}
	defer func() { returnedErr = reviewer.WithSecondary(returnedErr, dispatch.close()) }()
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
			runErr = reviewer.WithSecondary(runErr, dispatch.close())
		}
		evidenceErr := dispatch.retainArtifacts()
		turn.SessionID, turn.InvocationID, turn.ProviderSessionID = dispatch.handle, dispatch.invocation, dispatch.turnProviderSession
		runErr = reviewer.WithSecondary(runErr, evidenceErr)
		if runErr == nil && observation.State != "completed" {
			runErr = dispatchFailure(observation)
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
				if req.Operation == OpExtract {
					_ = os.Remove(statePath)
				}
			}
		}
		if req.Operation == OpExtract && runErr == nil && (readErr == nil || reviewer.Classify(readErr) == reviewer.InvalidOutput) {
			zero(raw.Body)
			raw, readErr = InspectRawFile(statePath)
			if readErr == nil {
				readErr = n.Config.CheckOutput(raw.Body)
			}
			if readErr == nil {
				turn.Artifact, turn.ArtifactSHA256 = string(raw.Body), raw.SHA256
				sequence.Snapshot("finding-artifact", raw.Body)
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
	if observation.State == "failed" {
		if message, limited := reviewer.CodexUsageLimitMessage(codexTerminalReason(observation.Error)); limited {
			return classified(reviewer.UsageLimit, "dispatch", "Codex "+message)
		}
	}
	return classified(reviewer.NativeFailed, "dispatch", "Agent Layer invocation failed; see retained dispatch evidence")
}

// codexTerminalReason extracts the provider's reason from an Agent Layer
// error: a turn.failed reason follows the "did not complete" prefix, and the
// last provider error follows the final marker appended to an exit failure.
func codexTerminalReason(text string) string {
	if reason, ok := strings.CutPrefix(text, "codex dispatch did not complete: "); ok {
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
	if req.Operation == OpExtract {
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
