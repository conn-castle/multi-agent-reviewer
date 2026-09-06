package normalize

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	// SchemaVersion is the published normalized review contract.
	SchemaVersion = "normalized-review.v3"
	// SchemaFileName is the final schema filename mounted into the normalizer.
	SchemaFileName = "normalized-review.v3.schema.json"
	// DraftSchemaVersion is the draft synthesis contract.
	DraftSchemaVersion = "normalized-review-draft.v1"
	// DraftSchemaFileName is the draft schema filename.
	DraftSchemaFileName = "normalized-review-draft.v1.schema.json"
	// DispositionSchemaVersion is the per-finding outcome contract.
	DispositionSchemaVersion = "finding-disposition.v1"
	// DispositionSchemaFileName is the disposition schema filename.
	DispositionSchemaFileName = "finding-disposition.v1.schema.json"
	// ReconcileSchemaVersion is the summary/event reconciliation contract.
	ReconcileSchemaVersion = "review-reconciliation.v1"
	// ReconcileSchemaFileName is the reconciliation schema filename.
	ReconcileSchemaFileName = "review-reconciliation.v1.schema.json"
	// SchemaObjectName is the attempt-relative S3 name for the published output schema.
	SchemaObjectName = "output-schema"
	// InstructionFileName is the attempt-relative S3 name for the static draft instruction.
	InstructionFileName = "instruction"
	// InstructionVersion identifies the static draft instruction bytes.
	InstructionVersion = "normalization-instruction.v5"
	// DispositionInstructionVersion identifies the disposition instruction bytes.
	DispositionInstructionVersion = "finding-disposition-instruction.v2"
	// ReconcileInstructionVersion identifies the reconciliation instruction bytes.
	ReconcileInstructionVersion = "review-reconciliation-instruction.v1"
	// OutputFileName is the canonical normalized artifact name.
	OutputFileName = "normalized-output"
	// DraftOutputFileName is the canonical draft artifact name.
	DraftOutputFileName = "draft-output"
	// CallLogFileName is the ordered per-call history artifact name.
	CallLogFileName = "call-log"
	// ModelInputFileName is the composed labeled normalizer input.
	ModelInputFileName = "model-input"

	// Instruction is the static draft synthesis prompt prefix. Codex and the
	// retained attempt artifact must use these exact bytes.
	Instruction = `Synthesize one review from all available provider reviews below into one JSON object that matches the provided output schema.

Classification:
- Use REQUEST_CHANGES if any available review identifies a substantive correction required before merge.
- Use APPROVE when remaining items are only nits, style preferences, questions, or optional suggestions.
- Use COMMENT only when combined evidence cannot support a responsible decision.

Line-specific findings:
- Put every line-specific finding in inline_comments with the provider's file path, line, and side.
- path is a repository-relative file path.
- side LEFT is a line in the merge-base (old/a) file.
- side RIGHT is a line in the reviewed head (new/b) file.
- Preserve the file, line, and side of the provider's finding.
- Do not invent or retarget locations.
- Put genuine PR-wide feedback in overall_markdown, not as a line-specific finding.
- Do not omit a line-specific finding because its location may be outside the diff.

Use only the labeled provider reviews and reviewed diff provided below. Preserve source labels in the input. Do not invent an additional findings schema. Do not read other files. Make no file changes and do not publish a review. Do not include credentials.`

	// DispositionInstruction is the closed three-outcome prompt for one non-inline finding.
	DispositionInstruction = `Decide exactly one outcome for the single non-inline finding below. The finding's location is not on a supplied diff hunk. That does not prove the finding is incorrect.

Outcomes:
- reference: the finding is the same issue as an existing valid inline finding. Supply that finding's id as target_id and any distinct useful information to add as added_content. Use null when the target already contains all useful information; do not invent text or repeat the target's existing body. If there are no valid inline findings, reference is invalid.
- drop: the finding should not be published.
- general: the finding belongs in the overall review body rather than on a line. Supply self-contained PR-wide feedback as added_content, preserving useful file/line context when it helps the reader understand the issue. Do not assert that an unverified or nonexistent location is valid.

Return one JSON object matching the provided schema. Include a short rationale. Do not invent or change locations. Do not read other files. Make no file changes and do not publish a review. Do not include credentials.`

	// ReconcileInstruction is the summary/event-only reconciliation prompt.
	ReconcileInstruction = `Reconcile the overall summary and review event with the retained evidence below. Update only overall_markdown and event.

Classification:
- Use REQUEST_CHANGES if any retained evidence identifies a substantive correction required before merge.
- Use APPROVE when remaining items are only nits, style preferences, questions, or optional suggestions.
- Use COMMENT only when combined evidence cannot support a responsible decision.

Return only the updated summary in overall_markdown. The host preserves inline comments and appends general_additions separately after your summary. Use those additions as evidence for classification, but do not copy or repeat them in overall_markdown. Do not return combined_overall_body as your summary. Dropping a finding must not by itself turn REQUEST_CHANGES into APPROVE. Return one JSON object matching the provided schema. Do not invent locations. Do not read other files. Make no file changes and do not publish a review. Do not include credentials.`

	// DefaultTimeout is the product hard limit for one normalization attempt.
	DefaultTimeout = 30 * time.Minute

	// OutputLimitBytes is the maximum accepted raw model output.
	OutputLimitBytes = reviewer.OutputLimitBytes
	// NativeBodyLimitBytes is the maximum accepted native provider body.
	NativeBodyLimitBytes = reviewer.OutputLimitBytes
	// DiffLimitBytes is the maximum accepted unified diff.
	DiffLimitBytes = 8 << 20
	// ModelInputLimitBytes is the maximum accepted composed model input.
	ModelInputLimitBytes = 13 << 20
	// CallLogLimitBytes bounds the retained per-call history object.
	CallLogLimitBytes = 32 << 20
	// GitHubReviewBodyLimit is a conservative UTF-8 byte bound for a pull
	// request review body. The official create-review OpenAPI schema does not
	// declare maxLength; GitHub's published OpenAPI uses 65535 for other
	// Markdown comment bodies (gist comments and check-run summaries).
	GitHubReviewBodyLimit = 65535
	// PublicationReserveBytes reserves space for the run heading,
	// separators, and hidden publication marker.
	PublicationReserveBytes = 128
	// MarkerSentinel is forbidden in normalized content.
	MarkerSentinel = "<!-- mar-review"
	// MaxOverallMarkdownBytes bounds the model-produced overall body.
	MaxOverallMarkdownBytes = GitHubReviewBodyLimit - PublicationReserveBytes
	// GitHubInlineCommentBodyLimit is the independent conservative byte bound
	// for one pull-request review comment.
	GitHubInlineCommentBodyLimit = 65535
	// MaxInlineBodyBytes bounds one inline comment body.
	MaxInlineBodyBytes = GitHubInlineCommentBodyLimit
	// MaxInlineComments bounds the published inline comment list.
	MaxInlineComments = 100
	// MaxDraftFindings bounds located findings in the draft (the former 100
	// inline plus 100 file-level capacity).
	MaxDraftFindings = 200
	// MaxPathBytes bounds a repository-relative inline path.
	MaxPathBytes = 512
	// MaxLine is the maximum accepted inline line number.
	MaxLine = 10_000_000
	// MaxRationaleBytes bounds a disposition rationale.
	MaxRationaleBytes = GitHubInlineCommentBodyLimit
)

// Operation selects one single-call normalizer instruction and schema.
type Operation string

const (
	OpDraft             Operation = "draft"
	OpDisposition       Operation = "disposition"
	OpReconcile         Operation = "reconcile"
	EventApprove        Event     = "APPROVE"
	EventRequestChanges Event     = "REQUEST_CHANGES"
	EventComment        Event     = "COMMENT"
	SideLeft            Side      = "LEFT"
	SideRight           Side      = "RIGHT"
	OutcomeReference              = "reference"
	OutcomeDrop                   = "drop"
	OutcomeGeneral                = "general"
)

// Event is the normalized GitHub review event.
type Event string

// Side is a GitHub diff side.
type Side string

// Review is the trusted canonical published review.
type Review struct {
	OverallMarkdown string          `json:"overall_markdown"`
	Event           Event           `json:"event"`
	InlineComments  []InlineComment `json:"inline_comments"`
}

// InlineComment is one GitHub inline review comment.
type InlineComment struct {
	Body string `json:"body"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Side Side   `json:"side"`
}

// Disposition is one closed three-way outcome for a non-inline finding.
type Disposition struct {
	Outcome      string  `json:"outcome"`
	TargetID     *string `json:"target_id"`
	AddedContent *string `json:"added_content"`
	Rationale    string  `json:"rationale"`
}

func dispositionString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// Reconciliation is the model-produced summary and event after dispositions.
type Reconciliation struct {
	OverallMarkdown string `json:"overall_markdown"`
	Event           Event  `json:"event"`
}

// Request is the provider-neutral aggregate normalizer operation contract.
type Request struct {
	InputPath  string
	SchemaPath string
	OutputPath string
	Model      string
	Reasoning  string
	Operation  Operation
}

// Normalizer converts one call's labeled input into schema-shaped JSON.
type Normalizer interface {
	Normalize(context.Context, Request) error
}

// NewCodex returns the Milestone 1 Codex normalizer adapter.
func NewCodex(cfg reviewer.Config) Normalizer {
	return CodexNormalizer{Config: cfg}
}

// InstructionFor returns the static instruction bytes for one operation.
func InstructionFor(op Operation) (string, string, error) {
	switch op {
	case OpDraft:
		return Instruction, InstructionVersion, nil
	case OpDisposition:
		return DispositionInstruction, DispositionInstructionVersion, nil
	case OpReconcile:
		return ReconcileInstruction, ReconcileInstructionVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}

// SchemaFileFor returns the schema filename and version for one operation.
func SchemaFileFor(op Operation) (string, string, error) {
	switch op {
	case OpDraft:
		return DraftSchemaFileName, DraftSchemaVersion, nil
	case OpDisposition:
		return DispositionSchemaFileName, DispositionSchemaVersion, nil
	case OpReconcile:
		return ReconcileSchemaFileName, ReconcileSchemaVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}

// OperationSchemas holds the static JSON schema bytes for each call kind.
type OperationSchemas struct {
	Draft       []byte
	Disposition []byte
	Reconcile   []byte
	Final       []byte
}

// LoadOperationSchemas reads the four current normalization schemas from dir.
func LoadOperationSchemas(dir string) (OperationSchemas, error) {
	var out OperationSchemas
	var err error
	if out.Draft, err = readSchemaFile(dir, DraftSchemaFileName); err != nil {
		return OperationSchemas{}, err
	}
	if out.Disposition, err = readSchemaFile(dir, DispositionSchemaFileName); err != nil {
		return OperationSchemas{}, err
	}
	if out.Reconcile, err = readSchemaFile(dir, ReconcileSchemaFileName); err != nil {
		return OperationSchemas{}, err
	}
	if out.Final, err = readSchemaFile(dir, SchemaFileName); err != nil {
		return OperationSchemas{}, err
	}
	return out, nil
}

func readSchemaFile(dir, name string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || len(data) == 0 {
		return nil, classified(reviewer.LaunchFailed, "schema", "normalized review schema is missing")
	}
	return data, nil
}

func schemaBytesFor(schemas OperationSchemas, op Operation) ([]byte, error) {
	switch op {
	case OpDraft:
		return schemas.Draft, nil
	case OpDisposition:
		return schemas.Disposition, nil
	case OpReconcile:
		return schemas.Reconcile, nil
	default:
		return nil, classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}
