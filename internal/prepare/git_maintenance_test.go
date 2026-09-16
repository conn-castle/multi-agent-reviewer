package prepare

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
