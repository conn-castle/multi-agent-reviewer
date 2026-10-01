package reviewpr

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// deniedBucketStore answers HeadBucket with an S3 AccessDenied.
type deniedBucketStore struct{ *memoryStore }

func (deniedBucketStore) HeadBucket(ctx context.Context, bucket string) error {
	return artifacts.ServiceFailure(ctx, "S3", "HeadBucket", bucket, &smithy.GenericAPIError{Code: "AccessDenied", Message: "private SDK text"})
}

type identityFailingPublisher struct{ testPublisher }

func (identityFailingPublisher) Identity(context.Context) (string, error) {
	return "", failure.New("GitHub publisher identity could not be read")
}

// Each preflight fails before a run ID is minted or a run directory is
// created, with a specific MAR-authored message and a stable reason.
func TestRunPreflightFailuresNameTheirCauseBeforeAnyRunState(t *testing.T) {
	for name, tc := range map[string]struct {
		env    func(Env) Env
		opts   func(Options) Options
		root   func(t *testing.T, root string)
		detail string
		reason string
		check  func(t *testing.T, err error)
	}{
		"invalid provider selection": {
			opts:   func(o Options) Options { o.Providers = []string{"not-a-provider"}; return o },
			detail: "provider selection names an unknown provider; use codex, claude, antigravity, grok, muse",
			reason: "options_invalid",
		},
		"github auth unavailable": {
			env: func(e Env) Env {
				e.GitHubAuth = func(context.Context) error { return failure.New("gh is not installed") }
				return e
			},
			detail: "gh is not installed",
			reason: "github_auth_unavailable",
		},
		"region not configured": {
			env:    func(e Env) Env { e.Region = ""; return e },
			detail: "AWS Region is not configured",
			reason: "aws_region_missing",
		},
		"bucket denied": {
			env:    func(e Env) Env { e.Store = deniedBucketStore{newMemoryStore()}; return e },
			reason: "bucket_unavailable",
			check: func(t *testing.T, err error) {
				detail, ok := artifacts.ServiceDetails(err)
				if !ok || detail.Operation != "HeadBucket" || detail.Code != "AccessDenied" {
					t.Fatalf("detail=%+v err=%v", detail, err)
				}
			},
		},
		"codex auth missing": {
			root: func(t *testing.T, root string) {
				_ = os.RemoveAll(containerrun.AuthPath(root, reviewer.Codex))
			},
			detail: "codex auth-source: authentication_required: normalizer subscription auth source is absent",
			reason: "codex_auth_missing",
		},
		"schemas missing": {
			root:   func(t *testing.T, root string) { _ = os.RemoveAll(filepath.Join(root, "schemas")) },
			detail: "normalized review schema is missing",
			reason: "schemas_unavailable",
		},
		"database not configured": {
			env:    func(e Env) Env { e.Database = nil; return e },
			detail: "database URL is not configured",
			reason: "database_unavailable",
		},
		"publisher identity unavailable": {
			env:    func(e Env) Env { e.Publisher = identityFailingPublisher{}; return e },
			detail: "GitHub publisher identity could not be read",
			reason: "publisher_identity_unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// An unset database URL is a deterministic Open failure.
			t.Setenv(postgres.DatabaseURLEnv, "")
			root := t.TempDir()
			setupRepo(t, root, reviewer.Codex)
			if tc.root != nil {
				tc.root(t, root)
			}
			minted := false
			env := withHistory(Env{
				Store:      newMemoryStore(),
				Region:     "us-east-1",
				GitHubAuth: func(context.Context) error { return nil },
				NewID:      func() (string, error) { minted = true; return "abcdefghijklmnop", nil },
				Printer:    func(string) {},
			})
			if tc.env != nil {
				env = tc.env(env)
			}
			opts := Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex}}
			if tc.opts != nil {
				opts = tc.opts(opts)
			}
			result, err := Run(context.Background(), opts, env)
			if err == nil {
				t.Fatal("preflight failure was accepted")
			}
			if result.Reason != tc.reason {
				t.Fatalf("reason=%q want %q", result.Reason, tc.reason)
			}
			if tc.detail != "" && reviewer.FailureMessage(err) != tc.detail {
				t.Fatalf("detail=%q err=%v", reviewer.FailureMessage(err), err)
			}
			if tc.check != nil {
				tc.check(t, err)
			}
			if minted || result.RunID != "" || result.RunDir != "" {
				t.Fatalf("preflight created run state: minted=%t result=%+v", minted, result)
			}
			if entries, _ := os.ReadDir(filepath.Join(root, ".agent-layer", "tmp")); len(entries) != 0 {
				t.Fatalf("run directory created: %v", entries)
			}
		})
	}
}

// A run that ends after its ID is minted but before completion keeps the run
// ID and names the failed step with a stable reason.
func TestRunEarlyFailuresAfterMintingNameTheirStep(t *testing.T) {
	for name, tc := range map[string]struct {
		env    func(Env) Env
		reason string
	}{
		"preparation failed": {
			env: func(e Env) Env {
				e.Prepare = func(context.Context, prepare.Request, prepare.Deps) (prepare.Result, error) {
					return prepare.Result{}, failure.New("pull request could not be read")
				}
				return e
			},
			reason: "prepare_failed",
		},
		"image build failed": {
			env: func(e Env) Env {
				e.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
					return writePrepared(t, req)
				}
				e.BuildImages = func(context.Context, string, string, []string) error {
					return failure.New("provider image build failed")
				}
				return e
			},
			reason: "image_build_failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, reviewer.Codex)
			env := tc.env(withHistory(Env{
				Store:      newMemoryStore(),
				Region:     "us-east-1",
				GitHubAuth: func(context.Context) error { return nil },
				NewID:      func() (string, error) { return "abcdefghijklmnop", nil },
				Printer:    func(string) {},
			}))
			result, err := Run(context.Background(), Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex}}, env)
			if err == nil || !result.Failed || result.Completed || result.RunID != "abcdefghijklmnop" || result.Reason != tc.reason {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}
