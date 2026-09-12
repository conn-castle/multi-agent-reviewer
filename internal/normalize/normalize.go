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
	InstructionVersion = "normalization-instruction.v6"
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

	// Instruction documents the complete post-native normalization contract.
	Instruction = extractionInstruction + "\n\n" + groupingInstruction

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
	// provider ranges, separators, and hidden publication marker.
	PublicationReserveBytes = 2048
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

// Request is the provider-neutral aggregate normalizer operation contract.
type Request struct {
	Evidence   *reviewer.EvidenceReference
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
	case OpExtract:
		return extractionInstruction, "source-extraction.v2", nil
	case OpGroup:
		return groupingInstruction, "duplicate-selection.v1", nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}

// SchemaFileFor returns the schema filename and version for one operation.
func SchemaFileFor(op Operation) (string, string, error) {
	switch op {
	case OpExtract:
		return "source-extraction.v2.schema.json", "source-extraction.v2", nil
	case OpGroup:
		return "duplicate-selection.v1.schema.json", "duplicate-selection.v1", nil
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

// LoadOperationSchemas reads the published contract. Per-call extraction and
// grouping schemas are embedded with their instructions; obsolete synthesis
// schemas remain historical artifacts, not runtime dependencies.
func LoadOperationSchemas(dir string) (OperationSchemas, error) {
	var out OperationSchemas
	var err error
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
	case OpExtract:
		return []byte(extractionSchema), nil
	case OpGroup:
		return []byte(groupingSchema), nil
	default:
		return nil, classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}
