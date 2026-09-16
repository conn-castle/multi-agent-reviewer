package normalize

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func correctionHistoryPath(output string) string { return output + ".turns.json" }

// TurnRecord binds validation and correction to the exact native session.
type TurnRecord struct {
	InvocationID       string    `json:"dispatch_invocation_id,omitempty"`
	Artifact           string    `json:"finding_artifact,omitempty"`
	ArtifactSHA256     string    `json:"finding_artifact_sha256,omitempty"`
	ArtifactInEvidence bool      `json:"finding_artifact_in_execution_evidence,omitempty"`
	Number             int       `json:"number"`
	SessionID          string    `json:"session_id,omitempty"`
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
	switch req.Operation {
	case OpExtract:
		source := ProviderSource{Provider: "source", Body: append([]byte(nil), input...)}
		return func(raw []byte) error {
			_, err := toolFindings(source, raw)
			return err
		}, nil
	case OpGroup:
		var v struct {
			Findings  []SourceFinding                                    `json:"findings"`
			Providers []struct{ Provider, Model, Classification string } `json:"providers"`
		}
		if json.Unmarshal(input, &v) != nil || len(v.Providers) == 0 {
			return nil, classified(reviewer.InvalidRequest, "group", "grouping input requires findings and providers")
		}
		return func(raw []byte) error {
			var grouping Grouping
			if err := strictFindingJSON(raw, &grouping); err != nil {
				return err
			}
			if grouping.Event != EventComment {
				return classified(reviewer.InvalidOutput, "group", "grouping event must be COMMENT")
			}
			if err := validateGroups(v.Findings, grouping); err != nil {
				return err
			}
			// Publication placement and source text stay host-owned. Here check
			// the model-authored summary independently of immutable source size.
			review := Review{Event: grouping.Event, OverallMarkdown: grouping.OverallMarkdown, InlineComments: []InlineComment{}}
			if ContainsMarkerSentinel(review) {
				return classified(reviewer.InvalidOutput, "group", "grouping summary includes reserved publication marker")
			}
			if len(grouping.OverallMarkdown) > MaxOverallMarkdownBytes {
				return classified(reviewer.InvalidOutput, "group", "overall markdown exceeds the size limit")
			}
			// An empty advisory summary is allowed by the grouping schema;
			// rendering can supply the overall body from retained findings.
			return validateMarkdown(grouping.OverallMarkdown, "overall markdown")
		}, nil
	}
	return nil, classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
}

func correctionPrompt(err error) []byte {
	return []byte(strings.Replace(correctionInstruction, "{{validation_failure}}", reviewer.FailureMessage(err), 1))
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

func correctionExhausted(session string, err error) error {
	return classified(reviewer.InvalidOutput, "correction", fmt.Sprintf("same-session correction exhausted for session %s: %s", session, reviewer.FailureMessage(err)))
}
