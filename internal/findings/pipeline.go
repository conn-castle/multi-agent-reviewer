package findings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// PipelineWork is one host-owned normalization or consolidation attempt. RunID and
// PipelineWork are MAR-validated identities that correlate its
// operational records; they may be empty outside a workflow run.
type PipelineWork struct {
	// NativeWork, if set, bounds the model invocation. The pipeline's own
	// context still governs timing, input preparation, and result handling.
	NativeWork             context.Context
	Agent                  string
	Model                  string
	Reasoning              string
	Diff                   []byte
	WorkDir                string
	Schemas                OperationSchemas
	RunID                  string
	ConsolidationAttemptID string
}

// attribution is what consolidation holds about its own attempt: its ID and the
// findings it groups.
func (w PipelineWork) attribution(findings []SourceFinding) Attribution {
	ids := make(map[string]bool, len(findings))
	for _, f := range findings {
		ids[f.ID] = true
	}
	return Attribution{AttemptID: w.ConsolidationAttemptID, IsFinding: func(id string) bool { return ids[id] }}
}

// correlation returns the run and Consolidate attempt identities that are
// set, as slog key/value pairs.
func (w PipelineWork) correlation() []any {
	var attrs []any
	if w.RunID != "" {
		attrs = append(attrs, "run_id", w.RunID)
	}
	if w.ConsolidationAttemptID != "" {
		attrs = append(attrs, "normalization_attempt_id", w.ConsolidationAttemptID)
	}
	return attrs
}

// CallRecord is one retained model call in attempt history.
type CallRecord struct {
	Agent                   string                      `json:"agent,omitempty"`
	ReviewerID              string                      `json:"reviewer_id,omitempty"`
	Provider                string                      `json:"provider,omitempty"`
	Attempt                 string                      `json:"attempt,omitempty"`
	Turns                   []TurnRecord                `json:"turns,omitempty"`
	ValidationFailure       string                      `json:"validation_failure,omitempty"`
	ExecutionEvidence       *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	Started                 time.Time                   `json:"started"`
	Completed               time.Time                   `json:"completed"`
	ElapsedMS               int64                       `json:"elapsed_ms"`
	Classification          string                      `json:"classification"`
	CallID                  string                      `json:"call_id"`
	Sequence                int                         `json:"sequence"`
	Operation               string                      `json:"operation"`
	InstructionVersion      string                      `json:"instruction_version"`
	Instruction             string                      `json:"instruction,omitempty"`
	ConsolidationHelpSHA256 string                      `json:"groups_help_sha256,omitempty"`
	FindingHelpSHA256       string                      `json:"findings_help_sha256,omitempty"`
	SchemaVersion           string                      `json:"schema_version,omitempty"`
	Schema                  string                      `json:"schema,omitempty"`
	InputSHA256             string                      `json:"input_sha256"`
	Input                   string                      `json:"input,omitempty"`
	OutputSHA256            string                      `json:"output_sha256,omitempty"`
	Output                  string                      `json:"output,omitempty"`
	DiscardedSHA256         string                      `json:"discarded_sha256,omitempty"`
	DiscardedReason         string                      `json:"discarded_reason,omitempty"`
}

// PipelineResult is the host-visible outcome of a Normalize or Consolidate step.
// Normalization holds the complete verified source-extraction.v5 document. Warnings
// are advisory fidelity judgments that never block publication.
type PipelineResult struct {
	Findings      []SourceFinding   `json:"findings,omitempty"`
	Groups        []FindingGroup    `json:"groups,omitempty"`
	Warnings      []FidelityWarning `json:"warnings,omitempty"`
	Normalization []byte            `json:"-"`
	Final         *CanonicalResult
	Log           []CallRecord
	LogBytes      []byte
	Inspected     *InspectedRaw
}

func callModel(ctx context.Context, n Agent, work PipelineWork, op Operation, input []byte, result *PipelineResult) (InspectedRaw, error) {
	if ctx.Err() != nil {
		return InspectedRaw{}, ctx.Err()
	}
	nativeCtx := work.NativeWork
	if nativeCtx == nil {
		nativeCtx = ctx
	} else if reviewer.ReserveEnded(nativeCtx) {
		return InspectedRaw{}, reviewer.NativeDeadlineError(nativeCtx, "normalizer")
	}
	if len(input) > ModelInputLimitBytes {
		return InspectedRaw{}, classified(reviewer.InvalidRequest, "input", "composed model input exceeds the 13 MiB size limit")
	}
	if err := screenModelInput(input, op, "composed model input"); err != nil {
		return InspectedRaw{}, err
	}
	instruction, instrVer, err := InstructionFor(op)
	if err != nil {
		return InspectedRaw{}, err
	}
	schemaName, schemaVer, err := SchemaFileFor(op)
	if err != nil {
		return InspectedRaw{}, err
	}
	schema, err := schemaBytesFor(op)
	if err != nil {
		return InspectedRaw{}, err
	}
	seq := len(result.Log) + 1
	record := CallRecord{
		Agent:              work.Agent,
		CallID:             filepath.Base(work.WorkDir) + fmt.Sprintf("-call-%02d", seq),
		Sequence:           seq,
		Operation:          string(op),
		InstructionVersion: instrVer,
		Instruction:        instruction,
		SchemaVersion:      schemaVer,
		Schema:             string(schema),
		InputSHA256:        sha256Hex(input),
	}
	if op == OpNormalize {
		// The agent reads CLI help as instructions; bind its exact bytes too.
		record.FindingHelpSHA256 = sha256Hex([]byte(findingToolHelp))
	} else {
		record.ConsolidationHelpSHA256 = sha256Hex([]byte(groupToolHelp))
	}
	record.Input = string(input)
	if err := reserveCall(result, record); err != nil {
		return InspectedRaw{}, err
	}
	const workFolderFailure = "MAR could not create a work folder for this run; check the task's disk space and permissions"
	dir := filepath.Join(work.WorkDir, fmt.Sprintf("call-%02d", seq))
	inputDir := filepath.Join(dir, "input")
	schemaDir := filepath.Join(dir, "schema")
	outputDir := filepath.Join(dir, "output")
	if err := os.MkdirAll(inputDir, 0o755); err != nil || os.MkdirAll(schemaDir, 0o755) != nil || os.MkdirAll(outputDir, 0o755) != nil {
		return InspectedRaw{}, classified(reviewer.LaunchFailed, "output", workFolderFailure)
	}
	inputPath := filepath.Join(inputDir, ModelInputFileName)
	schemaPath := filepath.Join(schemaDir, schemaName)
	outputPath := filepath.Join(outputDir, OutputFileName)
	if err := os.WriteFile(inputPath, input, 0o600); err != nil {
		return InspectedRaw{}, classified(reviewer.LaunchFailed, "output", workFolderFailure)
	}
	if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
		return InspectedRaw{}, classified(reviewer.LaunchFailed, "output", workFolderFailure)
	}
	started := time.Now()
	record.Started = started.UTC()
	evidence := &reviewer.EvidenceReference{}
	runErr := n.Run(nativeCtx, Request{
		Sequence:   seq,
		Agent:      work.Agent,
		Evidence:   evidence,
		InputPath:  inputPath,
		SchemaPath: schemaPath,
		OutputPath: outputPath,
		Model:      work.Model,
		Reasoning:  work.Reasoning,
		Operation:  op,
	})
	// Once the reserve's bound has fired the stage is out of time, so no
	// other classification of a failure matters; secondary failures remain.
	if runErr != nil && reviewer.ReserveEnded(nativeCtx) {
		runErr = reviewer.ReserveFailure(nativeCtx, "normalizer", runErr)
	}
	if evidence.Path != "" {
		record.ExecutionEvidence = evidence
	}
	record.Completed = time.Now().UTC()
	record.ElapsedMS = time.Since(started).Milliseconds()
	historyPath := correctionHistoryPath(outputPath)
	if _, historyErr := os.Lstat(historyPath); historyErr == nil {
		record.Turns, historyErr = readTurnHistory(historyPath)
		if historyErr != nil {
			record.Turns = nil
			runErr = reviewer.WithSecondary(runErr, historyErr)
		}
	} else if !os.IsNotExist(historyErr) {
		runErr = reviewer.WithSecondary(runErr, classified(reviewer.InvalidOutput, "correction", "findings correction history could not be read"))
	}
	record.Classification = string(reviewer.Classify(runErr))
	inspected, inspectErr := InspectRawFile(outputPath)
	var outputError *reviewer.Error
	if errors.As(runErr, &outputError) && outputError.Classification == reviewer.CredentialDetected && outputError.Phase == "output" && outputError.DiscardedSHA256 != "" {
		inspected = InspectedRaw{SHA256: outputError.DiscardedSHA256, CredentialDetected: true, Message: outputError.Message}
		inspectErr = runErr
	}
	if inspected.SHA256 != "" {
		record.OutputSHA256 = inspected.SHA256
	}
	if inspected.CredentialDetected {
		record.DiscardedSHA256 = inspected.SHA256
		record.DiscardedReason = string(reviewer.CredentialDetected)
		if err := appendCall(result, record); err != nil {
			return inspected, err
		}
		if inspectErr != nil {
			return inspected, inspectErr
		}
		return inspected, classified(reviewer.CredentialDetected, "output", inspected.Message)
	}
	if inspected.Body != nil {
		record.Output = string(inspected.Body)
	}
	if err := appendCall(result, record); err != nil {
		return inspected, err
	}
	if runErr != nil {
		var classifiedErr *reviewer.Error
		if !errors.As(runErr, &classifiedErr) || classifiedErr.Phase != "evidence" || inspected.Body == nil {
			return inspected, runErr
		}
	}
	if inspectErr != nil {
		return inspected, inspectErr
	}
	return inspected, nil
}

func reserveCall(result *PipelineResult, record CallRecord) error {
	// Account for the actual JSON encoding of inputs and all optional fields.
	// A retained UTF-8 byte can expand to six bytes (for example '<' to
	// '\u003c'). Reserve that worst case BEFORE producing another response.
	record.OutputSHA256 = strings.Repeat("0", 64)
	record.DiscardedSHA256 = record.OutputSHA256
	record.DiscardedReason = string(reviewer.CredentialDetected)
	record.Output = "x"
	reserve := 6 * OutputLimitBytes
	next := append(append([]CallRecord{}, result.Log...), record)
	encoded, err := encodeCallLog(next)
	if err != nil {
		return err
	}
	if len(encoded)+reserve > CallLogLimitBytes {
		return classified(reviewer.InvalidOutput, "output", "findings call log exceeds the size limit")
	}
	return nil
}

func appendCall(result *PipelineResult, record CallRecord) error {
	next := append(append([]CallRecord{}, result.Log...), record)
	raw, err := encodeCallLog(next)
	if err != nil {
		// Preserve the call, turn metadata and hashes when payloads exhaust
		// the log budget. Only a pinned capture can attest payload retention.
		if ref := record.ExecutionEvidence; ref != nil && len(record.Turns) > 0 {
			pinned := ref.Complete && ref.SHA256 != ""
			snapshot := *ref
			record.ExecutionEvidence = &snapshot
			record.Turns = append([]TurnRecord(nil), record.Turns...)
			dropped := false
			for i := range record.Turns {
				turn := &record.Turns[i]
				if turn.Artifact != "" {
					turn.Artifact = ""
					turn.ArtifactInEvidence = pinned
					dropped = true
				}
				if turn.Output != "" {
					turn.Output = ""
					turn.OutputInEvidence = pinned
					dropped = true
				}
			}
			compactFailure := err
			if dropped && !pinned {
				compactFailure = classified(reviewer.InvalidOutput, "output",
					"findings call log exceeds the size limit. Turn payloads were dropped from the call log without a pinned capture")
			}
			record.ValidationFailure = reviewer.FailureMessage(compactFailure)
			record.Classification = string(reviewer.InvalidOutput)
			next[len(next)-1] = record
			if compact, compactErr := encodeCallLog(next); compactErr == nil {
				result.Log, result.LogBytes = next, compact
				return compactFailure
			}
		}
		return err
	}
	result.Log = next
	result.LogBytes = raw
	return nil
}

func encodeCallLog(log []CallRecord) ([]byte, error) {
	if log == nil {
		log = []CallRecord{}
	}
	raw, err := json.MarshalIndent(log, "", "  ")
	if err != nil {
		return nil, classified(reviewer.InvalidOutput, "output", "findings call log could not be encoded")
	}
	raw = append(raw, '\n')
	if len(raw) > CallLogLimitBytes {
		return nil, classified(reviewer.InvalidOutput, "output", "findings call log exceeds the size limit")
	}
	return raw, nil
}

func EncodeCallLog(log []CallRecord) ([]byte, error) {
	return encodeCallLog(log)
}

// ReadCallLog visits one bounded log record at a time in chronological order.
func ReadCallLog(body io.Reader, visit func(CallRecord, int) error) error {
	d := json.NewDecoder(body)
	d.DisallowUnknownFields()
	if tok, err := d.Token(); err != nil || tok != json.Delim('[') {
		return fmt.Errorf("call log is not a JSON array")
	}
	for i := 1; d.More(); i++ {
		var c CallRecord
		if err := d.Decode(&c); err != nil {
			return fmt.Errorf("invalid call log record %d: %w", i, err)
		}
		if err := visit(c, i); err != nil {
			return err
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim(']') {
		return fmt.Errorf("call log has no closing delimiter")
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("call log contains trailing or corrupt data")
	}
	return nil
}
