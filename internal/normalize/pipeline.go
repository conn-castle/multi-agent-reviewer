package normalize

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	Sequence           int    `json:"sequence"`
	Operation          string `json:"operation"`
	InstructionVersion string `json:"instruction_version"`
	Instruction        string `json:"instruction,omitempty"`
	SchemaVersion      string `json:"schema_version,omitempty"`
	Schema             string `json:"schema,omitempty"`
	FindingID          string `json:"finding_id,omitempty"`
	InputSHA256        string `json:"input_sha256"`
	Input              string `json:"input,omitempty"`
	OutputSHA256       string `json:"output_sha256,omitempty"`
	Output             string `json:"output,omitempty"`
	DiscardedSHA256    string `json:"discarded_sha256,omitempty"`
	DiscardedReason    string `json:"discarded_reason,omitempty"`
	Decision           string `json:"decision,omitempty"`
	TargetID           string `json:"target_id,omitempty"`
	AddedContent       string `json:"added_content,omitempty"`
	Rationale          string `json:"rationale,omitempty"`
}

// PipelineResult is the host-visible outcome of the shared pipeline.
type PipelineResult struct {
	Final     *CanonicalResult
	Draft     *CanonicalResult
	DraftRaw  InspectedRaw
	Log       []CallRecord
	LogBytes  []byte
	Inspected *InspectedRaw
}

type trackedFinding struct {
	ID      string
	Comment InlineComment
}

type resolvedState struct {
	summary string
	event   Event
	inlines []trackedFinding
	general []string
}

// RunPipeline synthesizes a draft, disposes each non-inline finding, then
// reconciles summary and event. Native children do not make accounting
// authoritative. Partial log is returned on failure.
func RunPipeline(ctx context.Context, n Normalizer, work PipelineWork) (PipelineResult, error) {
	if n == nil {
		return PipelineResult{}, classified(reviewer.InvalidRequest, "request", "normalizer is required")
	}
	if strings.TrimSpace(work.Model) == "" || strings.TrimSpace(work.Reasoning) == "" {
		return PipelineResult{}, classified(reviewer.InvalidRequest, "request", "model is required")
	}
	if len(work.ModelInput) < 1 {
		return PipelineResult{}, classified(reviewer.InvalidRequest, "input", "composed model input is missing")
	}
	if work.WorkDir == "" {
		return PipelineResult{}, classified(reviewer.InvalidRequest, "request", "normalization work directory is required")
	}
	membership, err := ParseMembership(work.Diff)
	if err != nil {
		return PipelineResult{}, err
	}

	result := PipelineResult{}
	draftInspected, draftCanonical, err := callModel(ctx, n, work, OpDraft, work.ModelInput, "", &result)
	result.DraftRaw = draftInspected
	result.Inspected = &result.DraftRaw
	if err != nil {
		return result, err
	}
	result.Draft = &draftCanonical

	state := partitionDraft(draftCanonical.Review, membership)
	for _, finding := range state.outside {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		payload, err := dispositionInput(state, finding)
		if err != nil {
			return result, err
		}
		inspected, _, callErr := callModel(ctx, n, work, OpDisposition, payload, finding.ID, &result)
		result.Inspected = &inspected
		if callErr != nil {
			return result, callErr
		}
		decision, err := parseDisposition(inspected.Body)
		if err != nil {
			return result, err
		}
		if err := applyDisposition(&state.resolvedState, finding, decision); err != nil {
			return result, err
		}
		if err := setLastDecision(&result, decision); err != nil {
			return result, err
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}

	payload, err := reconcileInput(state)
	if err != nil {
		return result, err
	}
	inspected, _, err := callModel(ctx, n, work, OpReconcile, payload, "", &result)
	result.Inspected = &inspected
	if err != nil {
		return result, err
	}
	recon, err := parseReconciliation(inspected.Body)
	if err != nil {
		return result, err
	}
	finalReview, err := finishResolved(state.resolvedState, recon)
	if err != nil {
		return result, err
	}
	canonical, err := encodeReview(finalReview)
	if err != nil {
		return result, err
	}
	if reviewer.ContainsCredential(canonical) {
		zero(canonical)
		return result, classified(reviewer.CredentialDetected, "output", "normalized output contained a credential and was discarded")
	}
	result.Final = &CanonicalResult{Review: finalReview, Canonical: canonical}
	logBytes, err := encodeCallLog(result.Log)
	if err != nil {
		return result, err
	}
	result.LogBytes = logBytes
	return result, nil
}

type partition struct {
	resolvedState
	outside []trackedFinding
}

func partitionDraft(draft Review, membership Membership) partition {
	state := resolvedState{
		summary: draft.OverallMarkdown,
		event:   draft.Event,
	}
	var outside []trackedFinding
	for i, comment := range draft.InlineComments {
		item := trackedFinding{ID: findingID(i), Comment: comment}
		if membership.Contains(comment.Path, comment.Side, comment.Line) {
			state.inlines = append(state.inlines, item)
			continue
		}
		outside = append(outside, item)
	}
	return partition{resolvedState: state, outside: outside}
}

func applyDisposition(state *resolvedState, finding trackedFinding, decision Disposition) error {
	switch decision.Outcome {
	case OutcomeDrop:
		return nil
	case OutcomeGeneral:
		body := finding.Comment.Body
		if added := dispositionString(decision.AddedContent); strings.TrimSpace(added) != "" {
			body = added
		}
		state.general = append(state.general, body)
		return nil
	case OutcomeReference:
		if len(state.inlines) == 0 {
			return classified(reviewer.InvalidOutput, "output", "disposition target is invalid")
		}
		targetID := dispositionString(decision.TargetID)
		idx := -1
		for i, item := range state.inlines {
			if item.ID == targetID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return classified(reviewer.InvalidOutput, "output", "disposition target is invalid")
		}
		added := dispositionString(decision.AddedContent)
		if strings.TrimSpace(added) == "" {
			return nil
		}
		combined := state.inlines[idx].Comment.Body + "\n\n" + added
		if err := validateLocated(combined, state.inlines[idx].Comment.Path, state.inlines[idx].Comment.Line, state.inlines[idx].Comment.Side, "inline comment"); err != nil {
			return err
		}
		if strings.Contains(combined, MarkerSentinel) {
			return classified(reviewer.InvalidOutput, "output", "normalized output contains the publication marker sentinel")
		}
		state.inlines[idx].Comment.Body = combined
		return nil
	default:
		return classified(reviewer.InvalidOutput, "output", "disposition outcome is invalid")
	}
}

func finishResolved(state resolvedState, recon Reconciliation) (Review, error) {
	overall := recon.OverallMarkdown
	if len(state.general) > 0 {
		overall = strings.TrimRight(recon.OverallMarkdown, "\n") + "\n\n" + strings.Join(state.general, "\n\n")
	}
	inlines := make([]InlineComment, 0, len(state.inlines))
	for _, item := range state.inlines {
		inlines = append(inlines, item.Comment)
	}
	review := Review{
		OverallMarkdown: overall,
		Event:           recon.Event,
		InlineComments:  inlines,
	}
	if err := validateReview(review, MaxInlineComments); err != nil {
		return Review{}, err
	}
	if ContainsMarkerSentinel(review) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "normalized output contains the publication marker sentinel")
	}
	return review, nil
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
		Sequence:           seq,
		Operation:          string(op),
		InstructionVersion: instrVer,
		Instruction:        instruction,
		SchemaVersion:      schemaVer,
		Schema:             string(schema),
		FindingID:          findingID,
		InputSHA256:        sha256Hex(input),
	}
	if op != OpDraft {
		record.Input = string(input)
	}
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
	runErr := n.Normalize(ctx, Request{
		InputPath:  inputPath,
		SchemaPath: schemaPath,
		OutputPath: outputPath,
		Model:      work.Model,
		Reasoning:  work.Reasoning,
		Operation:  op,
	})
	inspected, inspectErr := InspectRawFile(outputPath)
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
		return inspected, CanonicalResult{}, runErr
	}
	if inspectErr != nil {
		return inspected, CanonicalResult{}, inspectErr
	}
	var canonical CanonicalResult
	if op == OpDraft {
		canonical, err = CanonicalizeDraft(inspected.Body)
		if err != nil {
			return inspected, CanonicalResult{}, err
		}
	}
	return inspected, canonical, nil
}

func dispositionInput(state partition, finding trackedFinding) ([]byte, error) {
	targets := make([]map[string]any, 0, len(state.inlines))
	for _, item := range state.inlines {
		targets = append(targets, map[string]any{
			"id":   item.ID,
			"body": item.Comment.Body,
			"path": item.Comment.Path,
			"line": item.Comment.Line,
			"side": item.Comment.Side,
		})
	}
	payload := map[string]any{
		"current_review": map[string]any{
			"overall_markdown": currentOverall(state.resolvedState),
			"event":            state.event,
			"inline_comments":  targets,
		},
		"valid_inline_ids": validIDs(state.inlines),
		"finding": map[string]any{
			"id":   finding.ID,
			"body": finding.Comment.Body,
			"path": finding.Comment.Path,
			"line": finding.Comment.Line,
			"side": finding.Comment.Side,
		},
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, classified(reviewer.InvalidOutput, "input", "disposition input could not be encoded")
	}
	raw = append(raw, '\n')
	if int64(len(raw)) > ModelInputLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "input", "composed model input exceeds the size limit")
	}
	return raw, nil
}

func reconcileInput(state partition) ([]byte, error) {
	inlines := make([]map[string]any, 0, len(state.inlines))
	for _, item := range state.inlines {
		inlines = append(inlines, map[string]any{
			"id":   item.ID,
			"body": item.Comment.Body,
			"path": item.Comment.Path,
			"line": item.Comment.Line,
			"side": item.Comment.Side,
		})
	}
	payload := map[string]any{
		"overall_markdown":      state.summary,
		"event":                 state.event,
		"inline_comments":       inlines,
		"general_additions":     append([]string(nil), state.general...),
		"combined_overall_body": currentOverall(state.resolvedState),
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, classified(reviewer.InvalidOutput, "input", "reconciliation input could not be encoded")
	}
	raw = append(raw, '\n')
	if int64(len(raw)) > ModelInputLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "input", "composed model input exceeds the size limit")
	}
	return raw, nil
}

func currentOverall(state resolvedState) string {
	if len(state.general) == 0 {
		return state.summary
	}
	return strings.TrimRight(state.summary, "\n") + "\n\n" + strings.Join(state.general, "\n\n")
}

func validIDs(inlines []trackedFinding) []string {
	out := make([]string, 0, len(inlines))
	for _, item := range inlines {
		out = append(out, item.ID)
	}
	return out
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
	if record.Operation == string(OpDisposition) {
		record.Decision = OutcomeReference
		record.TargetID = findingID(MaxDraftFindings)
		record.AddedContent = "x"
		record.Rationale = "x"
		reserve += 6 * (MaxInlineBodyBytes + MaxRationaleBytes)
	}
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

func setLastDecision(result *PipelineResult, decision Disposition) error {
	if len(result.Log) == 0 {
		return classified(reviewer.InvalidOutput, "output", "normalization call log is missing")
	}
	last := &result.Log[len(result.Log)-1]
	last.Decision = decision.Outcome
	last.TargetID = dispositionString(decision.TargetID)
	last.AddedContent = dispositionString(decision.AddedContent)
	last.Rationale = decision.Rationale
	raw, err := encodeCallLog(result.Log)
	if err != nil {
		return err
	}
	result.LogBytes = raw
	return nil
}

func appendCall(result *PipelineResult, record CallRecord) error {
	next := append(append([]CallRecord{}, result.Log...), record)
	raw, err := encodeCallLog(next)
	if err != nil {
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
