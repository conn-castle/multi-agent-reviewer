package prepare

import (
	"context"
	"encoding/json"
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

// PackCheckout skips entries deleted mid-walk instead of failing. Background
// git maintenance creates and removes lock files (for example
// .git/objects/maintenance.lock) while a checkout is packed; that race twice
// failed qualification with "lstat ... maintenance.lock: no such file or
// directory".
func TestPackCheckoutSkipsEntriesDeletedMidWalk(t *testing.T) {
	root := t.TempDir()
	objects := filepath.Join(root, ".git", "objects")
	if err := os.MkdirAll(objects, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%02d", i)), []byte("stable"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				name := filepath.Join(objects, fmt.Sprintf("maintenance-%d-%d.lock", w, i%8))
				_ = os.WriteFile(name, []byte("lock"), 0o600)
				_ = os.Remove(name)
			}
		}(w)
	}
	defer func() { close(stop); wg.Wait() }()
	for i := 0; i < 100; i++ {
		archive := filepath.Join(t.TempDir(), fmt.Sprintf("checkout-%d.tar.gz", i))
		if err := PackCheckout(root, archive); err != nil {
			t.Fatalf("pack %d: %v", i, err)
		}
	}
}
