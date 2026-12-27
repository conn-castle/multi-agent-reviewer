package reviewer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type sharedAuthRunner struct {
	ready   *sync.WaitGroup
	rotated chan struct{}
	writer  bool
}

func (r sharedAuthRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	auth := envValue(spec, "GROK_AUTH_PATH")
	private := envValue(spec, "GROK_HOME")
	if _, err := os.Stat(filepath.Join(private, "prior-session")); !os.IsNotExist(err) {
		return ProcessResult{}, fmt.Errorf("private state was inherited")
	}
	if err := os.WriteFile(filepath.Join(private, "prior-session"), []byte("this review only"), 0600); err != nil {
		return ProcessResult{}, err
	}
	r.ready.Done()
	r.ready.Wait()
	if r.writer {
		if err := atomicReplaceFile(auth, []byte(`{"access_token":"renewed-synthetic"}`), 0600, nil); err != nil {
			return ProcessResult{}, err
		}
		close(r.rotated)
	} else {
		select {
		case <-r.rotated:
		case <-ctx.Done():
			return ProcessResult{}, ctx.Err()
		}
		body, err := os.ReadFile(auth)
		if err != nil || string(body) != `{"access_token":"renewed-synthetic"}` {
			return ProcessResult{}, fmt.Errorf("peer could not see shared refresh")
		}
	}
	return ProcessResult{Stdout: []byte(`{"stopReason":"end_turn","text":"native review"}`)}, nil
}

func TestConcurrentReviewsShareCredentialsButNotSessionState(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"access_token":"old-synthetic"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ready sync.WaitGroup
	ready.Add(2)
	rotated := make(chan struct{})
	results := make(chan error, 2)
	// Enter both real adapter invocations before allowing either native writer
	// to complete, reproducing the old stale-copy-back ordering.
	for i := 0; i < 2; i++ {
		req, _ := testRequest(t)
		adapter := GrokReviewer{Config: Config{Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, fmt.Sprint(i)), Runner: sharedAuthRunner{&ready, rotated, i == 0}}}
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
	body, err := os.ReadFile(filepath.Join(auth, "auth.json"))
	if err != nil || string(body) != `{"access_token":"renewed-synthetic"}` {
		t.Fatalf("stale writeback: %q %v", body, err)
	}
	entries, err := os.ReadDir(auth)
	if err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
		t.Fatalf("non-auth state persisted: %v %v", entries, err)
	}
}

func TestLostCredentialLinkFailsEvenWhenOldCredentialStillExists(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	inv, err := openInvocation(Codex, Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(inv.Auth, "auth.json")); err != nil {
		t.Fatal(err)
	}
	err = inv.checkAuth()
	if err == nil {
		t.Fatal("lost shared credential link was reported as success")
	}
	if Classify(err) != LaunchFailed || !strings.Contains(err.Error(), "could not confirm that this provider's updated sign-in was saved") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(auth, "auth.json")); statErr != nil {
		t.Fatal(statErr)
	}
}

func TestHostedClaudeEnvironmentAuthDoesNotLinkOrValidateCredentialFiles(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	inv, err := openInvocation(Claude, Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime"), ClaudeOAuthToken: "synthetic-setup-token"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(inv.Auth, ".credentials.json")
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("environment auth received a credential link")
	}
	if err := os.WriteFile(path, []byte("native-private-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := inv.checkAuth(); err != nil {
		t.Fatalf("native private file affected setup-token auth: %v", err)
	}
	if files, err := os.ReadDir(auth); err != nil || len(files) != 0 {
		t.Fatal("environment auth changed shared storage")
	}
}
