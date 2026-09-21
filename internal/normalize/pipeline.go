package normalize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// PipelineWork is one host-owned normalization attempt.
type PipelineWork struct {
	Model      string
	Reasoning  string
	ModelInput []byte
	Diff       []byte
	WorkDir    string
	Schemas    OperationSchemas
}

// CallRecord is one retained model call in attempt history.
type CallRecord struct {
	ReviewerID         string                      `json:"reviewer_id,omitempty"`
	Provider           string                      `json:"provider,omitempty"`
	Attempt            string                      `json:"attempt,omitempty"`
	Turns              []TurnRecord                `json:"turns,omitempty"`
	QueueMS            *int64                      `json:"queue_ms,omitempty"`
	ValidationFailure  string                      `json:"validation_failure,omitempty"`
	ExecutionEvidence  *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	Started            time.Time                   `json:"started"`
	Completed          time.Time                   `json:"completed"`
	ElapsedMS          int64                       `json:"elapsed_ms"`
	Classification     string                      `json:"classification"`
	CallID             string                      `json:"call_id"`
	Sequence           int                         `json:"sequence"`
	Operation          string                      `json:"operation"`
	InstructionVersion string                      `json:"instruction_version"`
	Instruction        string                      `json:"instruction,omitempty"`
	SchemaVersion      string                      `json:"schema_version,omitempty"`
	Schema             string                      `json:"schema,omitempty"`
	FindingID          string                      `json:"finding_id,omitempty"`
	InputSHA256        string                      `json:"input_sha256"`
	Input              string                      `json:"input,omitempty"`
	OutputSHA256       string                      `json:"output_sha256,omitempty"`
	Output             string                      `json:"output,omitempty"`
	DiscardedSHA256    string                      `json:"discarded_sha256,omitempty"`
	DiscardedReason    string                      `json:"discarded_reason,omitempty"`
	Decision           string                      `json:"decision,omitempty"`
	TargetID           string                      `json:"target_id,omitempty"`
	AddedContent       string                      `json:"added_content,omitempty"`
	Rationale          string                      `json:"rationale,omitempty"`
}

// PipelineResult is the host-visible outcome of the shared pipeline.
type PipelineResult struct {
	Findings  []SourceFinding `json:"findings,omitempty"`
	Groups    []FindingGroup  `json:"groups,omitempty"`
	Final     *CanonicalResult
	Draft     *CanonicalResult
	DraftRaw  InspectedRaw
	Log       []CallRecord
	LogBytes  []byte
	Inspected *InspectedRaw
}

func callModel(ctx context.Context, n Normalizer, work PipelineWork, op Operation, input []byte, findingID string, result *PipelineResult) (InspectedRaw, CanonicalResult, error) {
	if ctx.Err() != nil {
		return InspectedRaw{}, CanonicalResult{}, ctx.Err()
	}
	instruction, instrVer, err := InstructionFor(op)
	if err != nil {
		return InspectedRaw{}, CanonicalResult{}, err
	}
	schemaName, schemaVer, err := SchemaFileFor(op)
	if err != nil {
		return InspectedRaw{}, CanonicalResult{}, err
	}
	schema, err := schemaBytesFor(work.Schemas, op)
	if err != nil {
		return InspectedRaw{}, CanonicalResult{}, err
	}
	seq := len(result.Log) + 1
	record := CallRecord{
		CallID:             filepath.Base(work.WorkDir) + fmt.Sprintf("-call-%02d", seq),
		Sequence:           seq,
		Operation:          string(op),
		InstructionVersion: instrVer,
		Instruction:        instruction,
		SchemaVersion:      schemaVer,
		Schema:             string(schema),
		FindingID:          findingID,
		InputSHA256:        sha256Hex(input),
	}
	record.Input = string(input)
	if err := reserveCall(result, record); err != nil {
		return InspectedRaw{}, CanonicalResult{}, err
	}
	dir := filepath.Join(work.WorkDir, fmt.Sprintf("call-%02d", seq))
	inputDir := filepath.Join(dir, "input")
	schemaDir := filepath.Join(dir, "schema")
	outputDir := filepath.Join(dir, "output")
	if err := os.MkdirAll(inputDir, 0o755); err != nil || os.MkdirAll(schemaDir, 0o755) != nil || os.MkdirAll(outputDir, 0o755) != nil {
		return InspectedRaw{}, CanonicalResult{}, classified(reviewer.LaunchFailed, "output", "normalizer directories could not be created")
	}
	inputPath := filepath.Join(inputDir, ModelInputFileName)
	schemaPath := filepath.Join(schemaDir, schemaName)
	outputPath := filepath.Join(outputDir, OutputFileName)
	if err := os.WriteFile(inputPath, input, 0o600); err != nil {
		return InspectedRaw{}, CanonicalResult{}, classified(reviewer.LaunchFailed, "output", "normalizer directories could not be created")
	}
	if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
		return InspectedRaw{}, CanonicalResult{}, classified(reviewer.LaunchFailed, "output", "normalizer directories could not be created")
	}
	started := time.Now()
	record.Started = started.UTC()
	evidence := &reviewer.EvidenceReference{}
	runErr := n.Normalize(ctx, Request{
		Evidence:   evidence,
		InputPath:  inputPath,
		SchemaPath: schemaPath,
		OutputPath: outputPath,
		Model:      work.Model,
		Reasoning:  work.Reasoning,
		Operation:  op,
	})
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
		runErr = reviewer.WithSecondary(runErr, classified(reviewer.InvalidOutput, "correction", "normalization correction history could not be read"))
	}
	record.Classification = string(reviewer.Classify(runErr))
	inspected, inspectErr := InspectRawFile(outputPath)
	var outputError *reviewer.Error
	if errors.As(runErr, &outputError) && outputError.Classification == reviewer.CredentialDetected && outputError.DiscardedSHA256 != "" {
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
			return inspected, CanonicalResult{}, err
		}
		if inspectErr != nil {
			return inspected, CanonicalResult{}, inspectErr
		}
		return inspected, CanonicalResult{}, classified(reviewer.CredentialDetected, "output", inspected.Message)
	}
	if inspected.Body != nil {
		record.Output = string(inspected.Body)
	}
	if err := appendCall(result, record); err != nil {
		return inspected, CanonicalResult{}, err
	}
	if runErr != nil {
		var classifiedErr *reviewer.Error
		if !errors.As(runErr, &classifiedErr) || classifiedErr.Phase != "evidence" || inspected.Body == nil {
			return inspected, CanonicalResult{}, runErr
		}
	}
	if inspectErr != nil {
		return inspected, CanonicalResult{}, inspectErr
	}
	return inspected, CanonicalResult{}, nil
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
		return classified(reviewer.InvalidOutput, "output", "normalization call log exceeds the size limit")
	}
	return nil
}

func appendCall(result *PipelineResult, record CallRecord) error {
	next := append(append([]CallRecord{}, result.Log...), record)
	raw, err := encodeCallLog(next)
	if err != nil {
		// Never lose the correlation to native evidence when repeated invalid
		// responses exhaust the aggregate log budget. Keep all turn metadata
		// and hashes; the indexed native streams retain the response bytes.
		if record.ExecutionEvidence != nil && record.ExecutionEvidence.Complete && len(record.Turns) > 0 {
			record.Turns = append([]TurnRecord(nil), record.Turns...)
			for i := range record.Turns {
				if record.Turns[i].Artifact != "" {
					record.Turns[i].Artifact = ""
					record.Turns[i].ArtifactInEvidence = true
				}
				if record.Turns[i].Output != "" {
					record.Turns[i].Output = ""
					record.Turns[i].OutputInEvidence = true
				}
			}
			record.ValidationFailure = reviewer.FailureMessage(err)
			record.Classification = string(reviewer.InvalidOutput)
			next[len(next)-1] = record
			if compact, compactErr := encodeCallLog(next); compactErr == nil {
				result.Log, result.LogBytes = next, compact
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
		return nil, classified(reviewer.InvalidOutput, "output", "normalization call log could not be encoded")
	}
	raw = append(raw, '\n')
	if len(raw) > CallLogLimitBytes {
		return nil, classified(reviewer.InvalidOutput, "output", "normalization call log exceeds the size limit")
	}
	return raw, nil
}

func EncodeCallLog(log []CallRecord) ([]byte, error) {
	return encodeCallLog(log)
}
