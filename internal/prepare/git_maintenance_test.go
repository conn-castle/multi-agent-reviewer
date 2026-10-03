package prepare

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFetchedCheckoutDoesNotLaunchBackgroundMaintenance(t *testing.T) {
	origin, _, head := localRepo(t)
	dest := t.TempDir()
	trace := filepath.Join(t.TempDir(), "git-trace.jsonl")
	deps := Deps{Run: func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		opts.Env = append(opts.Env, "GIT_TRACE2_EVENT="+trace)
		return hostRunner(ctx, name, args, opts)
	}}
	ctx := context.Background()
	if _, err := deps.git(ctx, dest, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	if err := deps.gitFetch(ctx, dest, origin, []string{head + ":refs/mar/head"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	fetchObserved := false
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event struct {
			Event string   `json:"event"`
			Name  string   `json:"name"`
			Argv  []string `json:"argv"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "cmd_name" && event.Name == "fetch" {
			fetchObserved = true
		}
		if event.Event == "child_start" {
			for _, arg := range event.Argv {
				if arg == "maintenance" || arg == "gc" {
					t.Fatalf("fetch launched a background object-database writer: %s", line)
				}
			}
		}
	}
	if !fetchObserved {
		t.Fatal("trace did not capture the real fetch")
	}
	archive := filepath.Join(t.TempDir(), "checkout.tar.gz")
	if err := PackCheckout(dest, archive); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if err := ExtractCheckout(archive, restored); err != nil {
		t.Fatal(err)
	}
	if got, err := deps.git(ctx, restored, "rev-parse", "refs/mar/head"); err != nil || got != head {
		t.Fatalf("archive lost pinned commit: %q, %v", got, err)
	}
	if _, err := deps.git(ctx, restored, "fsck", "--full"); err != nil {
		t.Fatal(err)
	}
}

// PackCheckout tolerates entries vanishing mid-walk. Background git
// maintenance creates and removes lock files (for example
// .git/objects/maintenance.lock) while a checkout is packed; that race twice
// failed qualification with "lstat ... maintenance.lock: no such file or
// directory". The churn here stays light: the pre-fix code collides within a
// few packs, while the bounded retry makes post-fix failure require three
// consecutive colliding attempts on one pack.
func TestPackCheckoutSkipsEntriesDeletedMidWalk(t *testing.T) {
	root := t.TempDir()
	objects := filepath.Join(root, ".git", "objects")
	if err := os.MkdirAll(objects, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%02d", i)), []byte("stable"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			name := filepath.Join(objects, fmt.Sprintf("maintenance-%d.lock", i%4))
			_ = os.WriteFile(name, []byte("lock"), 0o600)
			_ = os.Remove(name)
		}
	}()
	defer func() { close(stop); wg.Wait() }()
	for i := 0; i < 40; i++ {
		archive := filepath.Join(t.TempDir(), fmt.Sprintf("checkout-%d.tar.gz", i))
		if err := PackCheckout(root, archive); err != nil {
			chain := []string{err.Error()}
			for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
				chain = append(chain, e.Error())
			}
			t.Fatalf("pack %d: %s", i, strings.Join(chain, ": "))
		}
	}
}

func TestPackUnstableRetriesConcurrentModification(t *testing.T) {
	if !packUnstable(errCheckoutChanged) {
		t.Fatal("errCheckoutChanged must retry")
	}
	// An overlong file's sticky tar error can surface from a later header
	// write, so it retries wherever it appears.
	if !packUnstable(tar.ErrWriteTooLong) {
		t.Fatal("tar.ErrWriteTooLong must retry")
	}
	if packUnstable(os.ErrNotExist) {
		t.Fatal("unrelated errors must not retry")
	}
	if packUnstable(nil) {
		t.Fatal("nil must not retry")
	}
}
