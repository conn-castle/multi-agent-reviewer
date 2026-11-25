// Package findings implements Normalize and Consolidate.
package findings

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	// SchemaVersion is the published consolidated review contract.
	SchemaVersion = "normalized-review.v3"
	// SchemaFileName is the final schema filename mounted for Consolidate.
	SchemaFileName = "normalized-review.v3.schema.json"
	// SchemaObjectName is the attempt-relative S3 name for the published output schema.
	SchemaObjectName = "output-schema"
	// InstructionFileName is the attempt-relative S3 name for the operation instruction.
	InstructionFileName = "instruction"
	// OutputFileName is the stored name for the consolidated output.
	OutputFileName = "normalized-output"
	// CallLogFileName is the ordered per-call history artifact name.
	CallLogFileName = "call-log"
	// ModelInputFileName is the per-call model input file name.
	ModelInputFileName = "model-input"

	// DefaultTimeout is the product hard limit for Normalize or Consolidate.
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
	// MarkerSentinel is forbidden in consolidated output.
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

// Operation selects one instruction and schema for one Normalize or Consolidate call.
type Operation string

const (
	EventApprove        Event = "APPROVE"
	EventRequestChanges Event = "REQUEST_CHANGES"
	EventComment        Event = "COMMENT"
	SideLeft            Side  = "LEFT"
	SideRight           Side  = "RIGHT"
)

func (op Operation) phase() string {
	switch op {
	case OpNormalize:
		return "normalize"
	case OpConsolidate:
		return "consolidate"
	default:
		return "request"
	}
}

// Event is the consolidated GitHub review event.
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

// Request is the provider-neutral request for a Normalize or Consolidate call.
type Request struct {
	Sequence   int
	Evidence   *reviewer.EvidenceReference
	Agent      string
	InputPath  string
	SchemaPath string
	OutputPath string
	Model      string
	Reasoning  string
	Operation  Operation
}

// Agent converts one call's labeled input into schema-shaped JSON.
type Agent interface {
	Run(context.Context, Request) error
}

// NewDispatch runs either controlled stage through the selected native agent.
func NewDispatch(cfg reviewer.Config) Agent { return DispatchAgent{Config: cfg} }

// InstructionFor returns the static instruction bytes for one operation.
// Instruction versions identify prompt bytes and are independent of the
// document versions returned by SchemaFileFor.
func InstructionFor(op Operation) (string, string, error) {
	switch op {
	case OpNormalize:
		return normalizationInstruction, NormalizationInstructionVersion, nil
	case OpConsolidate:
		return consolidationInstruction, ConsolidationInstructionVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "findings operation is invalid")
	}
}

// SchemaFileFor returns the schema filename and version for one operation.
func SchemaFileFor(op Operation) (string, string, error) {
	switch op {
	case OpNormalize:
		return NormalizationSchemaVersion + ".schema.json", NormalizationSchemaVersion, nil
	case OpConsolidate:
		return ConsolidationSchemaVersion + ".schema.json", ConsolidationSchemaVersion, nil
	default:
		return "", "", classified(reviewer.InvalidRequest, "request", "findings operation is invalid")
	}
}

// OperationSchemas holds the published consolidated review schema bytes.
type OperationSchemas struct {
	Final []byte
}

// LoadOperationSchemas reads the published contract. Per-call normalization and
// consolidation schemas are embedded with their instructions.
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
		return nil, classified(reviewer.LaunchFailed, "schema", "consolidated review schema is missing")
	}
	return data, nil
}

func schemaBytesFor(op Operation) ([]byte, error) {
	switch op {
	case OpNormalize:
		return []byte(normalizationSchema), nil
	case OpConsolidate:
		return []byte(consolidationSchema), nil
	default:
		return nil, classified(reviewer.InvalidRequest, "request", "findings operation is invalid")
	}
}
