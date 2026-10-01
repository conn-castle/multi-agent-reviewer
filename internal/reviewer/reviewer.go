package reviewer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Canonical provider identifiers used in manifests, paths, and the adapter map.
const (
	Codex       = "codex"
	Claude      = "claude"
	Antigravity = "antigravity"
	Grok        = "grok"
	Muse        = "muse"
)

// DefaultTimeout is the product hard limit for one native review.
const DefaultTimeout = 30 * time.Minute

// IDs is the stable provider set for Pull Request 1.
var IDs = []string{Codex, Claude, Antigravity, Grok, Muse}

// Reviewer is the common native review boundary for all providers.
// Review validates ReviewRequest before launching a native process. Success
// creates OutputPath exclusively with nonempty, bounded UTF-8 native review
// prose, screened for credentials. Provider transport envelopes are extracted;
// MAR does not require structured findings or rewrite the review into a schema.
// Failures are classified errors; callers must not consume output on failure.
// The trusted host revalidates output with InspectNativeFile before committing
// the common provider-attempt manifest and checks checkout integrity separately.
type Reviewer interface {
	Review(context.Context, ReviewRequest) error
}

// ReviewRequest is the shared input contract. Paths must be absolute: checkout
// is an existing Git directory pinned to HeadCommit, and output must not exist
// but its parent directory must. BaseCommit and
// HeadCommit are distinct lowercase SHA-1 IDs. Model and Reasoning are required
// native selections validated by reviewsettings; ReviewIntensity is Claude-only.
type ReviewRequest struct {
	CheckoutPath    string
	BaseCommit      string
	HeadCommit      string
	OutputPath      string
	Model           string
	Reasoning       string
	ReviewIntensity string
}

// Config is per-invocation adapter configuration. Empty fields use container
// conventions and process environment.
type Config struct {
	Binary     string
	AuthSource string
	Runtime    string
	Runner     Runner
	// ClaudeOAuthToken is passed only to the Claude native child. It is never logged.
	ClaudeOAuthToken string
	// Credential, when set, is the unprivileged identity for the native child.
	Credential *syscall.Credential
	Evidence   *EvidenceConfig
}

func (c Config) runner() Runner {
	if c.Evidence != nil {
		return evidenceRunner{cfg: c}
	}
	if c.Runner != nil {
		return c.Runner
	}
	return NativeRunner{}
}

type evidenceRunner struct{ cfg Config }

func (r evidenceRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	spec.Evidence = r.cfg.Evidence
	base := r.cfg.Runner
	if base == nil {
		base = NativeRunner{}
	}
	return base.Run(ctx, spec)
}

// ProcessRunner returns the configured process runner, defaulting to NativeRunner.
func (c Config) ProcessRunner() Runner {
	return c.runner()
}

// ResolveBinary resolves the native CLI path using adapter, environment, and container conventions.
func (c Config) ResolveBinary(provider, defaultName, containerPath string) (string, error) {
	return c.resolvedBinary(provider, defaultName, containerPath)
}

// Map returns the explicit provider-to-reviewer map. The interface has no
// identity method; callers select an adapter by canonical provider ID.
func Map(cfg Config) map[string]Reviewer {
	return map[string]Reviewer{
		Codex:       CodexReviewer{Config: cfg},
		Claude:      ClaudeReviewer{Config: cfg},
		Antigravity: AntigravityReviewer{Config: cfg},
		Grok:        GrokReviewer{Config: cfg},
		Muse:        MuseReviewer{Config: cfg},
	}
}

// Lookup returns the adapter for a canonical provider ID.
func Lookup(provider string, cfg Config) (Reviewer, error) {
	reviewer, ok := Map(cfg)[provider]
	if !ok {
		// provider is caller input; it is never repeated in the failure.
		return nil, &Error{
			Classification: InvalidRequest,
			Phase:          "select",
			Reason:         "provider_unknown",
			Message:        "unknown provider; use " + strings.Join(IDs, ", "),
		}
	}
	return reviewer, nil
}

func (c Config) resolvedBinary(provider, defaultName, containerPath string) (string, error) {
	candidates := []string{c.Binary, os.Getenv("REVIEWER_BINARY"), containerPath, defaultName}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		path, err := absoluteCommand(candidate)
		if err != nil {
			continue
		}
		return path, nil
	}
	return "", &Error{
		Provider:       provider,
		Classification: LaunchFailed,
		Phase:          "resolve-binary",
		Message:        "native CLI is not available",
	}
}

func (c Config) resolvedAuth(provider string) (string, error) {
	src := c.AuthSource
	if src == "" {
		src = os.Getenv("REVIEWER_AUTH_SOURCE")
	}
	if src == "" {
		return "", &Error{
			Provider:       provider,
			Classification: AuthenticationRequired,
			Phase:          "auth-source",
			Message:        "subscription auth source is absent",
		}
	}
	if !filepath.IsAbs(src) {
		return "", &Error{
			Provider:       provider,
			Classification: InvalidRequest,
			Phase:          "auth-source",
			Message:        "auth source must be an absolute path",
		}
	}
	info, err := os.Lstat(src)
	if err != nil || !info.IsDir() {
		return "", &Error{
			Provider:       provider,
			Classification: AuthenticationRequired,
			Phase:          "auth-source",
			Message:        "subscription auth source is absent",
		}
	}
	return src, nil
}

func (c Config) resolvedRuntime(provider string) (string, error) {
	root := c.Runtime
	if root == "" {
		root = os.Getenv("REVIEWER_RUNTIME")
	}
	if root == "" {
		return "", &Error{
			Provider:       provider,
			Classification: LaunchFailed,
			Phase:          "runtime",
			Message:        "private runtime directory is required",
		}
	}
	if !filepath.IsAbs(root) {
		return "", &Error{
			Provider:       provider,
			Classification: InvalidRequest,
			Phase:          "runtime",
			Message:        "runtime directory must be an absolute path",
		}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", &Error{
			Provider:       provider,
			Classification: LaunchFailed,
			Phase:          "runtime",
			Message:        "private runtime directory could not be created",
		}
	}
	return root, nil
}
