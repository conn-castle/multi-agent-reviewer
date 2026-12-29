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
	"time"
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
	if err := PackCheckoutContext(t.Context(), dest, archive); err != nil {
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

// PackCheckout tolerates entries vanishing mid-walk by retrying the pack
// from scratch. Background git maintenance creates and removes lock files
// (for example .git/objects/maintenance.lock) while a checkout is packed;
// that race twice failed qualification with "lstat ... maintenance.lock: no
// such file or directory". Churn runs in bursts and stops before the final
// packs, so a bounded retry always converges; every produced archive is
// extracted and its stable files verified, so a partial pack cannot pass.
func TestPackCheckoutToleratesConcurrentMaintenance(t *testing.T) {
	root := t.TempDir()
	objects := filepath.Join(root, ".git", "objects")
	if err := os.MkdirAll(objects, 0o755); err != nil {
		t.Fatal(err)
	}
	stable := map[string]string{}
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("file-%02d", i)
		stable[name] = fmt.Sprintf("stable-%d", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte(stable[name]), 0o644); err != nil {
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
			time.Sleep(2 * time.Millisecond)
		}
	}()
	out := t.TempDir()
	for i := 0; i < 40; i++ {
		if i == 30 {
			close(stop)
			wg.Wait()
		}
		archive := filepath.Join(out, fmt.Sprintf("checkout-%d.tar.gz", i))
		if err := PackCheckoutContext(t.Context(), root, archive); err != nil {
			chain := []string{err.Error()}
			for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
				chain = append(chain, e.Error())
			}
			t.Fatalf("pack %d: %s", i, strings.Join(chain, ": "))
		}
		restored := filepath.Join(out, fmt.Sprintf("restored-%d", i))
		if err := ExtractCheckout(archive, restored); err != nil {
			t.Fatalf("pack %d does not extract: %v", i, err)
		}
		for name, want := range stable {
			got, err := os.ReadFile(filepath.Join(restored, name))
			if err != nil || string(got) != want {
				t.Fatalf("pack %d lost %s: %q, %v", i, name, got, err)
			}
		}
	}
}

// Packing a missing checkout root must fail, not publish an empty archive.
func TestPackCheckoutMissingRootFails(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "checkout.tar.gz")
	if err := PackCheckoutContext(t.Context(), filepath.Join(t.TempDir(), "absent"), dest); err == nil {
		t.Fatal("missing checkout packed successfully")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("missing checkout published an archive")
	}
}

func TestPackUnstableRetriesConcurrentModification(t *testing.T) {
	if !packUnstable(errCheckoutChanged) {
		t.Fatal("errCheckoutChanged must retry")
	}
	// archive/tar reports an overlong body as ErrWriteTooLong; the copy
	// path maps it first, and matching the raw error here is a backstop.
	if !packUnstable(tar.ErrWriteTooLong) {
		t.Fatal("tar.ErrWriteTooLong must retry")
	}
	if !packUnstable(fmt.Errorf("pack root: %w", errCheckoutChanged)) {
		t.Fatal("wrapped errCheckoutChanged must retry")
	}
	if packUnstable(fmt.Errorf("pack root: %w", os.ErrNotExist)) {
		t.Fatal("wrapped unrelated errors must not retry")
	}
	if packUnstable(os.ErrNotExist) {
		t.Fatal("unrelated errors must not retry")
	}
	if packUnstable(nil) {
		t.Fatal("nil must not retry")
	}
}
