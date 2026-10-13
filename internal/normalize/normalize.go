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
	// SchemaObjectName is the attempt-relative S3 name for the published output schema.
	SchemaObjectName = "output-schema"
	// InstructionFileName is the attempt-relative S3 name for the operation instruction.
	InstructionFileName = "instruction"
	// OutputFileName is the canonical normalized artifact name.
	OutputFileName = "normalized-output"
	// DraftOutputFileName names the draft artifact in released v5 history.
	DraftOutputFileName = "draft-output"
	// CallLogFileName is the ordered per-call history artifact name.
	CallLogFileName = "call-log"
	// ModelInputFileName is the per-call model input file name; released v5/v6
	// history also used it for the composed aggregate input.
	ModelInputFileName = "model-input"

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
	// MaxOverallMarkdownBytes bounds the host-rendered overall body.
	MaxOverallMarkdownBytes = GitHubReviewBodyLimit - PublicationReserveBytes
	// GitHubInlineCommentBodyLimit is the independent conservative byte bound
	// for one pull-request review comment.
	GitHubInlineCommentBodyLimit = 65535
	// MaxInlineBodyBytes bounds one inline comment body.
	MaxInlineBodyBytes = GitHubInlineCommentBodyLimit
	// MaxInlineComments bounds the published inline comment list.
	MaxInlineComments = 100
	// MaxPathBytes bounds a repository-relative inline path.
	MaxPathBytes = 512
	// MaxLine is the maximum accepted inline line number.
	MaxLine = 10_000_000
)

// Operation selects one single-call normalizer instruction and schema.
type Operation string

const (
	EventApprove        Event = "APPROVE"
	EventRequestChanges Event = "REQUEST_CHANGES"
	EventComment        Event = "COMMENT"
	SideLeft            Side  = "LEFT"
	SideRight           Side  = "RIGHT"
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

// Request is the provider-neutral single-call normalizer operation contract.
type Request struct {
	Evidence   *reviewer.EvidenceReference
	Agent      string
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

// NewCodex preserves the historical constructor; absent agent selections use Codex.
func NewCodex(cfg reviewer.Config) Normalizer {
	return NewDispatch(cfg)
}

// NewDispatch runs either controlled stage through the selected native agent.
func NewDispatch(cfg reviewer.Config) Normalizer { return DispatchNormalizer{Config: cfg} }

// SelectedAgent resolves the historical omitted selection to Codex.
func (r Request) SelectedAgent() string {
	if r.Agent == "" {
		return reviewer.Codex
	}
	return r.Agent
}

// InstructionFor returns the static instruction bytes for one operation.
// Instruction versions identify prompt bytes and are independent of the
// document versions returned by SchemaFileFor.
func InstructionFor(op Operation) (string, string, error) {
	switch op {
	case OpExtract:
		return extractionInstruction, ExtractionInstructionVersion, nil
	case OpGroup:
		return groupingInstruction, GroupingInstructionVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}

// SchemaFileFor returns the schema filename and version for one operation.
func SchemaFileFor(op Operation) (string, string, error) {
	switch op {
	case OpExtract:
		return ExtractionSchemaVersion + ".schema.json", ExtractionSchemaVersion, nil
	case OpGroup:
		return GroupingSchemaVersion + ".schema.json", GroupingSchemaVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}

// OperationSchemas holds the published normalized review schema bytes.
type OperationSchemas struct {
	Final []byte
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

func schemaBytesFor(op Operation) ([]byte, error) {
	switch op {
	case OpExtract:
		return []byte(extractionSchema), nil
	case OpGroup:
		return []byte(groupingSchema), nil
	default:
		return nil, classified(reviewer.InvalidRequest, "request", "normalization operation is invalid")
	}
}
