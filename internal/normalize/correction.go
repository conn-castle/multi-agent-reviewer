package normalize

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func correctionHistoryPath(output string) string { return output + ".turns.json" }

// TurnRecord binds validation and correction to the exact native session.
// SessionID is the Agent Layer conversation handle used for continuation;
// ProviderSessionID is the vendor session Agent Layer recorded for the turn.
type TurnRecord struct {
	InvocationID       string    `json:"dispatch_invocation_id,omitempty"`
	Artifact           string    `json:"finding_artifact,omitempty"`
	ArtifactSHA256     string    `json:"finding_artifact_sha256,omitempty"`
	ArtifactInEvidence bool      `json:"finding_artifact_in_execution_evidence,omitempty"`
	Number             int       `json:"number"`
	SessionID          string    `json:"session_id,omitempty"`
	ProviderSessionID  string    `json:"provider_session_id,omitempty"`
	Started            time.Time `json:"started"`
	Completed          time.Time `json:"completed"`
	Feedback           string    `json:"feedback,omitempty"`
	Output             string    `json:"output,omitempty"`
	OutputSHA256       string    `json:"output_sha256,omitempty"`
	OutputInEvidence   bool      `json:"output_in_execution_evidence,omitempty"`
	Classification     string    `json:"classification"`
	Failure            string    `json:"failure,omitempty"`
}

var sessionUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// operationValidator reconstructs the same source and grouping contracts from
// the already-mounted input, so validation runs before container shutdown.
func operationValidator(req Request) (func([]byte) error, error) {
	input, err := readBoundedFile(req.InputPath, ModelInputLimitBytes, "composed model input")
	if err != nil {
		return nil, err
	}
	defer zero(input)
	if err := screenModelInput(input, req.Operation, "model input"); err != nil {
		return nil, err
	}
	switch req.Operation {
	case OpExtract:
		source := ProviderSource{Provider: "source", Body: append([]byte(nil), input...)}
		return func(raw []byte) error {
			_, err := ValidateExtraction(source, raw)
			return err
		}, nil
	case OpGroup:
		// Decode only task identifiers. This also accepts retained inputs with
		// the old SourceFinding metadata; hashes remain host-owned guards.
		var v groupingInput
		// Zero findings never reach the model; grouping input must name them.
		if json.Unmarshal(input, &v) != nil || len(v.Findings) == 0 {
			return nil, classified(reviewer.InvalidRequest, "group", "grouping input requires findings")
		}
		ids := make([]string, len(v.Findings))
		for i, f := range v.Findings {
			ids[i] = f.ID
		}
		return func(raw []byte) error {
			_, err := decodeGroupingIDs(ids, raw)
			return err
		}, nil
	}
	return nil, classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
}

func correctionPrompt(op Operation, err error) []byte {
	instruction := correctionInstruction
	if op == OpExtract {
		instruction = toolCorrectionInstruction
	}
	return []byte(strings.Replace(instruction, "{{validation_failure}}", reviewer.FailureMessage(err), 1))
}

func retainTurns(output string, turns []TurnRecord) error {
	body, err := json.Marshal(turns)
	if err != nil || len(body) > CallLogLimitBytes {
		return classified(reviewer.InvalidOutput, "correction", "normalization correction history exceeds the size limit")
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".normalization-turns-")
	if err != nil {
		return classified(reviewer.LaunchFailed, "correction", "normalization correction history could not be written")
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil || os.Rename(file.Name(), correctionHistoryPath(output)) != nil {
		return classified(reviewer.LaunchFailed, "correction", "normalization correction history could not be published")
	}
	return nil
}

func readTurnHistory(path string) ([]TurnRecord, error) {
	body, err := readBoundedFile(path, CallLogLimitBytes, "normalization correction history")
	if err != nil {
		return nil, err
	}
	defer zero(body)
	if reviewer.ContainsCredential(body) || credentialInModelJSON(body) {
		return nil, classified(reviewer.CredentialDetected, "correction", "credential-bearing correction history withheld")
	}
	var turns []TurnRecord
	if json.Unmarshal(body, &turns) != nil {
		return nil, classified(reviewer.InvalidOutput, "correction", "normalization correction history is invalid")
	}
	for _, turn := range turns {
		if turn.Artifact != "" && inspectRawBytes([]byte(turn.Artifact)).CredentialDetected {
			return nil, classified(reviewer.CredentialDetected, "correction", "credential-bearing finding artifact withheld")
		}
		if turn.Output != "" && inspectRawBytes([]byte(turn.Output)).CredentialDetected {
			return nil, classified(reviewer.CredentialDetected, "correction", "credential-bearing correction output withheld")
		}
	}
	return turns, nil
}

func correctionExhausted(_ string, _ error) error {
	return &reviewer.Error{Provider: "normalizer", Classification: reviewer.InvalidOutput, Phase: "correction", Reason: "correction_exhausted", Message: "same-session correction exhausted; inspect correlated dispatch evidence"}
}
