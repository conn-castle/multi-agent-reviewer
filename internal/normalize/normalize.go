package normalize

import (
	"context"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	// SchemaVersion is the model-produced normalized review contract.
	SchemaVersion = "normalized-review.v2"
	// SchemaFileName is the schema filename mounted into the normalizer.
	SchemaFileName = "normalized-review.v2.schema.json"
	// SchemaObjectName is the attempt-relative S3 name for the output schema.
	SchemaObjectName = "output-schema"
	// InstructionFileName is the attempt-relative S3 name for the static instruction.
	InstructionFileName = "instruction"
	// InstructionVersion identifies the static instruction bytes.
	InstructionVersion = "normalization-instruction.v4"
	// OutputFileName is the canonical normalized artifact name.
	OutputFileName = "normalized-output"
	// ModelInputFileName is the composed labeled normalizer input.
	ModelInputFileName = "model-input"

	// Instruction is the static aggregate normalization prompt prefix. Codex
	// and the retained attempt artifact must use these exact bytes.
	Instruction = `Synthesize one review from all available provider reviews below into one JSON object that matches the provided output schema.

Classification:
- Use REQUEST_CHANGES if any available review identifies a substantive correction required before merge.
- Use APPROVE when remaining items are only nits, style preferences, questions, or optional suggestions.
- Use COMMENT only when combined evidence cannot support a responsible decision.

Comment locations:
- path is a repository-relative file path.
- side LEFT is a line in the merge-base (old/a) file.
- side RIGHT is a line in the reviewed head (new/b) file.
- Preserve the file, line, and side of the provider's finding.
- Do not invent or retarget locations.
- Do not move a line-specific finding into the overall review because its location is outside the diff.
- Use inline_comments only for a line that appears in a supplied diff hunk. GitHub can attach those as inline review comments.
- Use file_comments for a line-specific finding in a changed file that is not on a supplied diff hunk. Those become file-level threads with an exact-commit line link.
- Invalid or unsupported locations fail publication. They are not repaired.

Use only the labeled provider reviews and reviewed diff provided below. Preserve source labels in the input. Do not invent an additional findings schema. Do not read other files. Make no file changes and do not publish a review. Do not include credentials.`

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
	// MaxInlineComments bounds the inline comment list.
	MaxInlineComments = 100
	// MaxFileComments bounds the file-level comment list.
	MaxFileComments = 100
	// MaxPathBytes bounds a repository-relative inline path.
	MaxPathBytes = 512
	// MaxLine is the maximum accepted inline line number.
	MaxLine = 10_000_000
)

// Event is the normalized GitHub review event.
type Event string

const (
	EventApprove        Event = "APPROVE"
	EventRequestChanges Event = "REQUEST_CHANGES"
	EventComment        Event = "COMMENT"
	SideLeft            Side  = "LEFT"
	SideRight           Side  = "RIGHT"
)

// Side is a GitHub diff side.
type Side string

// Review is the trusted canonical normalized review.
type Review struct {
	OverallMarkdown string          `json:"overall_markdown"`
	Event           Event           `json:"event"`
	InlineComments  []InlineComment `json:"inline_comments"`
	FileComments    []FileComment   `json:"file_comments"`
}

// InlineComment is one GitHub inline review comment.
type InlineComment struct {
	Body string `json:"body"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Side Side   `json:"side"`
}

// FileComment is one GitHub file-level review thread with a preserved line.
type FileComment struct {
	Body string `json:"body"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Side Side   `json:"side"`
}

// Request is the provider-neutral aggregate normalizer operation contract.
type Request struct {
	InputPath  string
	SchemaPath string
	OutputPath string
	Model      string
	Reasoning  string
}

// Normalizer converts the composed labeled input into schema-shaped JSON.
type Normalizer interface {
	Normalize(context.Context, Request) error
}

// NewCodex returns the Milestone 1 Codex normalizer adapter.
func NewCodex(cfg reviewer.Config) Normalizer {
	return CodexNormalizer{Config: cfg}
}
