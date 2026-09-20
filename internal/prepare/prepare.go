package prepare

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Request is one trusted GitHub preparation.
type Request struct {
	ReviewerIDs  []string
	RepositoryID int64 // Expected repository identity; zero leaves local requests unbound.
	Admission    *reviewprogress.Admission
	ReviewRange  *ReviewRange
	Settings     *reviewsettings.Snapshot
	Owner        string
	Name         string
	PullNumber   int
	RunID        string
	WorkDir      string
}

// Result is the local prepared snapshot plus its completion manifest.
type Result struct {
	Owner          string
	Name           string
	RepositoryID   int64
	PullNumber     int
	BaseCommit     string
	HeadCommit     string
	MergeBase      string
	PreparedAt     time.Time
	CheckoutDir    string
	Manifest       Manifest
	ManifestBytes  []byte
	ManifestSHA256 string
	ManifestSize   int64
}

// Deps are the injectable git/gh boundaries.
type Deps struct {
	Run       Runner
	Now       func() time.Time
	RemoteURL func(owner, name string) string
}

func (d Deps) defaults() Deps {
	if d.Run == nil {
		d.Run = hostRunner
	}
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	if d.RemoteURL == nil {
		d.RemoteURL = githubRemoteURL
	}
	return d
}

func githubRemoteURL(owner, name string) string {
	return "https://github.com/" + owner + "/" + name + ".git"
}

// ParseRepository accepts owner/name or a github.com URL.
func ParseRepository(value string) (owner, name string, err error) {
	value = strings.TrimSpace(value)
	value = strings.TrimSuffix(value, ".git")
	value = strings.TrimSuffix(value, "/")
	switch {
	case strings.HasPrefix(value, "https://github.com/"):
		value = strings.TrimPrefix(value, "https://github.com/")
	case strings.HasPrefix(value, "http://github.com/"):
		value = strings.TrimPrefix(value, "http://github.com/")
	}
	owner, name, ok := strings.Cut(value, "/")
	if !ok || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("repository must be owner/name")
	}
	if err := validRepoSegment(owner); err != nil {
		return "", "", fmt.Errorf("repository owner is invalid")
	}
	if err := validRepoSegment(name); err != nil {
		return "", "", fmt.Errorf("repository name is invalid")
	}
	return owner, name, nil
}

// RequireGitHubAuth fails closed when gh is missing or unauthenticated.
func RequireGitHubAuth(ctx context.Context, run Runner) error {
	if run == nil {
		run = hostRunner
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return fmt.Errorf("gh is not installed")
	}
	_, err := run(ctx, "gh", []string{"auth", "status"}, RunOpts{Env: githubcli.Env()})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("GitHub authentication is required")
	}
	return nil
}

// Prepare resolves, materializes, sanitizes, and manifests one PR snapshot.
func Prepare(ctx context.Context, req Request, deps Deps) (Result, error) {
	deps = deps.defaults()
	baseRunner := deps.Run
	deps.Run = func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name != "git" {
			return baseRunner(ctx, name, args, opts)
		}
		label := "git"
		if len(args) > 0 {
			switch args[0] {
			case "clone", "fetch", "diff", "rev-parse", "archive":
				label += "_" + args[0]
			}
		}
		end := telemetry.Start(ctx, label)
		out, err := baseRunner(ctx, name, args, opts)
		end(err)
		return out, err
	}
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}

	observed := deps.Now().UTC()
	hub := githubCLI{run: deps.Run}
	resolved, err := resolvePullRequest(ctx, hub, req.Owner, req.Name, req.PullNumber)
	if err != nil {
		return Result{}, err
	}
	req.Owner = resolved.Owner
	req.Name = resolved.Name
	if req.RepositoryID != 0 && req.RepositoryID != resolved.RepositoryID {
		return Result{}, fmt.Errorf("preparation repository differs from admission")
	}
	if err := validateResolvedSettings(req, resolved); err != nil {
		return Result{}, err
	}
	if a := req.Admission; a != nil {
		if !validCommit(a.Head) || !validCommit(a.Base) {
			return Result{}, fmt.Errorf("admitted commits are invalid")
		}
		resolved.HeadCommit, resolved.BaseCommit = a.Head, a.Base
	}

	checkout := filepath.Join(req.WorkDir, "checkout")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		return Result{}, fmt.Errorf("checkout directory could not be created")
	}
	if err := materializeCheckout(ctx, deps, hub, req, &resolved, checkout); err != nil {
		return Result{}, err
	}
	req.ReviewRange, err = reviewRange(ctx, deps, req, resolved, checkout)
	if err != nil {
		return Result{}, err
	}

	contextDir := filepath.Join(req.WorkDir, "context")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("context directory could not be created")
	}
	if err := writeContext(ctx, deps, hub, req, &resolved, checkout, contextDir, observed); err != nil {
		return Result{}, err
	}

	diffPath := filepath.Join(req.WorkDir, "diff.patch")
	if err := writeDiff(ctx, deps, checkout, resolved.MergeBase, resolved.HeadCommit, diffPath); err != nil {
		return Result{}, err
	}

	archivePath := filepath.Join(req.WorkDir, "checkout.tar.gz")
	if err := PackCheckout(checkout, archivePath); err != nil {
		return Result{}, err
	}

	manifest, raw, err := buildManifest(req, &resolved, observed, req.WorkDir)
	if err != nil {
		return Result{}, err
	}
	manifestPath := filepath.Join(req.WorkDir, "run-manifest.json")
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		return Result{}, fmt.Errorf("run manifest could not be written")
	}
	size, sum := artifacts.HashBytes(raw)
	return Result{
		Owner:          resolved.Owner,
		Name:           resolved.Name,
		RepositoryID:   resolved.RepositoryID,
		PullNumber:     req.PullNumber,
		BaseCommit:     resolved.BaseCommit,
		HeadCommit:     resolved.HeadCommit,
		MergeBase:      resolved.MergeBase,
		PreparedAt:     observed,
		CheckoutDir:    checkout,
		Manifest:       manifest,
		ManifestBytes:  raw,
		ManifestSHA256: sum,
		ManifestSize:   size,
	}, nil
}

func validateRequest(req Request) error {
	if !artifacts.ValidID(req.RunID) {
		return fmt.Errorf("run id is invalid")
	}
	if err := validRepoSegment(req.Owner); err != nil {
		return fmt.Errorf("repository owner is invalid")
	}
	if err := validRepoSegment(req.Name); err != nil {
		return fmt.Errorf("repository name is invalid")
	}
	if req.PullNumber < 1 {
		return fmt.Errorf("pull request number is invalid")
	}
	if len(req.ReviewerIDs) == 0 {
		return fmt.Errorf("reviewer selection is required")
	}
	if req.WorkDir == "" || !filepath.IsAbs(req.WorkDir) {
		return fmt.Errorf("preparation directory must be an absolute path")
	}
	return nil
}

func validRepoSegment(value string) error {
	if value == "" || len(value) > 100 {
		return fmt.Errorf("invalid")
	}
	for i, r := range value {
		ok := r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
		if !ok || (i == 0 && r == '-') || (i == 0 && r == '.' && value != ".github") {
			return fmt.Errorf("invalid")
		}
	}
	return nil
}

func validCommit(value string) bool {
	if len(value) != 40 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

func lowerHex(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
