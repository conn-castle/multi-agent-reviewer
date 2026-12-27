package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// antigravityLayouts are the durable credential layouts Antigravity accepts:
// the flat token, and the same token nested under antigravity-cli.
var antigravityLayouts = map[string][]string{
	"flat":   {antigravityOAuthTokenName},
	"nested": {antigravityOAuthTokenName, filepath.Join("antigravity-cli", antigravityOAuthTokenName)},
}

func seedAntigravityAuth(t *testing.T, durable string, rels []string) {
	t.Helper()
	for _, rel := range rels {
		path := filepath.Join(durable, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"token":"seed-synthetic"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// antigravityAuthRunner stands in for agy. It can replace its projected
// credential links with regular files (the unsafe native writer behavior)
// and exit nonzero.
type antigravityAuthRunner struct {
	replace  bool
	exitCode int
}

func (r antigravityAuthRunner) Run(_ context.Context, spec ProcessSpec) (ProcessResult, error) {
	auth := filepath.Join(envValue(spec, "HOME"), ".gemini")
	if r.replace {
		for _, rel := range CredentialRelPaths(Antigravity) {
			link := filepath.Join(auth, rel)
			if _, err := os.Lstat(link); err != nil {
				continue
			}
			if err := os.Remove(link); err != nil {
				return ProcessResult{}, err
			}
			if err := os.WriteFile(link, []byte(`{"token":"private-copy"}`), 0o600); err != nil {
				return ProcessResult{}, err
			}
		}
	}
	return ProcessResult{Stdout: []byte(recoveryStream(recoveryConversation, "SUCCESS", "native review\n", "")), ExitCode: r.exitCode}, nil
}

func TestAntigravityReplacedCredentialLinkFailsReview(t *testing.T) {
	for layout, rels := range antigravityLayouts {
		t.Run(layout, func(t *testing.T) {
			req, root := testRequest(t)
			durable := filepath.Join(root, "auth")
			seedAntigravityAuth(t, durable, rels)
			adapter := testAdapter(t, Antigravity, Config{Binary: "/bin/true", AuthSource: durable, Runtime: filepath.Join(root, "runtime"), Runner: antigravityAuthRunner{replace: true}})
			err := adapter.Review(context.Background(), req)
			if Classify(err) != LaunchFailed || !strings.Contains(err.Error(), "could not confirm that this provider's updated sign-in was saved") {
				t.Fatalf("err=%v", err)
			}
			for _, rel := range rels {
				body, readErr := os.ReadFile(filepath.Join(durable, rel))
				if readErr != nil || string(body) != `{"token":"seed-synthetic"}` {
					t.Fatalf("durable %s changed: %q %v", rel, body, readErr)
				}
			}
		})
	}
}

// A native failure and a lost credential link are both reported: the native
// failure stays primary and the credential failure is a secondary failure.
func TestAntigravityJoinsNativeAndCredentialFailures(t *testing.T) {
	req, root := testRequest(t)
	durable := filepath.Join(root, "auth")
	seedAntigravityAuth(t, durable, antigravityLayouts["flat"])
	adapter := testAdapter(t, Antigravity, Config{Binary: "/bin/true", AuthSource: durable, Runtime: filepath.Join(root, "runtime"), Runner: antigravityAuthRunner{replace: true, exitCode: 2}})
	err := adapter.Review(context.Background(), req)
	var primary *Error
	if !errors.As(err, &primary) || primary.Classification != NativeFailed || primary.Reason != "native_exit_nonzero" || primary.ExitCode == nil || *primary.ExitCode != 2 {
		t.Fatalf("primary=%+v err=%v", primary, err)
	}
	secondary := SecondaryFailures(err)
	if len(secondary) != 1 || secondary[0].Classification != LaunchFailed || secondary[0].Phase != "auth-source" {
		t.Fatalf("secondary=%+v", secondary)
	}
	summary := FailureSummary(err)
	if !strings.Contains(summary, "the provider's tool stopped with an error") || !strings.Contains(summary, "could not confirm that this provider's updated sign-in was saved") {
		t.Fatalf("summary=%q", summary)
	}
}

// antigravityRefreshRunner lets one review refresh the shared token through
// its projected link while a concurrent review observes the refresh, and
// proves neither inherits the other's private session state.
type antigravityRefreshRunner struct {
	ready   *sync.WaitGroup
	rotated chan struct{}
	writer  bool
}

func (r antigravityRefreshRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	home := envValue(spec, "HOME")
	token := filepath.Join(envValue(spec, "JETSKI_APP_DATA_DIR"), antigravityOAuthTokenName)
	if _, err := os.Stat(filepath.Join(home, "prior-session")); !os.IsNotExist(err) {
		return ProcessResult{}, fmt.Errorf("private state was inherited")
	}
	if err := os.WriteFile(filepath.Join(home, "prior-session"), []byte("this review only"), 0o600); err != nil {
		return ProcessResult{}, err
	}
	r.ready.Done()
	r.ready.Wait()
	if r.writer {
		// The native writer updates the shared store through the link.
		if err := os.WriteFile(token, []byte(`{"token":"renewed-synthetic"}`), 0o600); err != nil {
			return ProcessResult{}, err
		}
		close(r.rotated)
	} else {
		select {
		case <-r.rotated:
		case <-ctx.Done():
			return ProcessResult{}, ctx.Err()
		}
		body, err := os.ReadFile(token)
		if err != nil || string(body) != `{"token":"renewed-synthetic"}` {
			return ProcessResult{}, fmt.Errorf("peer could not see shared refresh")
		}
	}
	return ProcessResult{Stdout: []byte(recoveryStream(recoveryConversation, "SUCCESS", "native review\n", ""))}, nil
}

func TestConcurrentAntigravityReviewsShareCredentialsButNotSessionState(t *testing.T) {
	for layout, rels := range antigravityLayouts {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			durable := filepath.Join(root, "auth")
			seedAntigravityAuth(t, durable, rels)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var ready sync.WaitGroup
			ready.Add(2)
			rotated := make(chan struct{})
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				req, _ := testRequest(t)
				adapter := AntigravityReviewer{Config: Config{Binary: "/bin/true", AuthSource: durable, Runtime: filepath.Join(root, fmt.Sprint(i)), Runner: antigravityRefreshRunner{&ready, rotated, i == 0}}}
				go func() { results <- adapter.Review(ctx, req) }()
			}
			for i := 0; i < 2; i++ {
				select {
				case err := <-results:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			// The refresh landed in the token the native process reads: the
			// nested token when that layout exists, else the flat one.
			written := rels[len(rels)-1]
			body, err := os.ReadFile(filepath.Join(durable, written))
			if err != nil || string(body) != `{"token":"renewed-synthetic"}` {
				t.Fatalf("stale writeback of %s: %q %v", written, body, err)
			}
			var names []string
			_ = filepath.WalkDir(durable, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					rel, _ := filepath.Rel(durable, path)
					names = append(names, rel)
				}
				return nil
			})
			if len(names) != len(rels) {
				t.Fatalf("non-auth state persisted in shared storage: %v", names)
			}
		})
	}
}
