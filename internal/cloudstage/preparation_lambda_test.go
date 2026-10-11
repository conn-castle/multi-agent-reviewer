//go:build linux

package cloudstage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

func TestPreparationFallsBackOnlyForRealLocalPreuploadCapacity(t *testing.T) {
	for _, kind := range []string{"capacity", "partial", "ordinary", "stderr", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			usePrepareWorkRoot(t)
			store := &probingStore{memStore: &memStore{objects: map[string][]byte{}}}
			raw := storeAdmission(t, store.objects, nil)
			ctx := context.Background()
			host := Host{Store: store, PrepareRoot: t.TempDir(), Mint: mintedToken, TokenRunner: func(string) prepare.Runner { return githubcli.Run }, CapacityCheck: IsStorageExhausted}
			host.Prepare = func(ctx context.Context, r prepare.Request, _ prepare.Deps) (prepare.Result, error) {
				if kind == "ordinary" {
					return prepare.Result{}, errors.New("permission denied")
				}
				if kind == "stderr" {
					return prepare.Result{}, &githubcli.CommandError{Name: "git", ExitCode: 1, Stderr: []byte("No space left on device")}
				}
				if kind == "cancelled" {
					return prepare.Result{}, context.Canceled
				}
				// A real kernel ENOSPC is propagated through the public stage boundary.
				if err := os.WriteFile(filepath.Join(r.WorkDir, "file"), []byte(strings.Repeat("data", 200)), 0600); err != nil {
					t.Fatal(err)
				}
				f, openErr := os.OpenFile("/dev/full", os.O_WRONLY, 0)
				if openErr != nil {
					t.Fatal(openErr)
				}
				_, err := f.Write([]byte("capacity"))
				_ = f.Close()
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatal("kernel capacity evidence lost", err)
				}
				if kind == "partial" {
					store.objects["runs/abcdefghijklmnop/diff.patch"] = []byte("partial")
				}
				return prepare.Result{}, err
			}
			_, err := Prepare(ctx, raw, host)
			var capacity *PrepareCapacity
			if errors.As(err, &capacity) != (kind == "capacity") {
				t.Fatalf("kind=%s err=%v", kind, err)
			}
			if _, ok := store.objects["runs/abcdefghijklmnop/run-manifest.json"]; ok {
				t.Fatal("failed preparation committed manifest")
			}
		})
	}
}
