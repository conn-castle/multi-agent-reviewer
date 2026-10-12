//go:build linux

package cloudstage

import (
	"context"
	"errors"
	"fmt"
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

// Exercise the fixture stage, not just the capacity classifier: the runner
// returns the kernel's actual ENOSPC at each Git write boundary.
func TestFixtureInitializationCapacityRequiresLiveAuthoritativeAbsence(t *testing.T) {
	for _, kind := range []string{"readme", "init", "add", "commit", "partial", "ambiguous", "unprobed", "stopped", "cancelled", "permission", "timeout", "stderr"} {
		t.Run(kind, func(t *testing.T) {
			memory, raw := useFixtureStorage(t)
			store := &probingStore{memStore: memory}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := false
			host := Host{Store: store, PrepareRoot: prepareWorkRoot, CapacityCheck: IsStorageExhausted,
				CheckAlive: func(context.Context) error {
					if stopped {
						return errors.New("workflow generation changed")
					}
					return nil
				}}
			if kind == "partial" {
				store.objects["runs/abcdefghijklmnop/diff.patch"] = []byte("partial")
			}
			if kind == "ambiguous" {
				store.probeErr = errors.New("artifact probe failed")
			}
			if kind == "unprobed" {
				host.Store = memory
			}
			if kind == "stderr" {
				bin := t.TempDir()
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho 'No space left on device' >&2\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", bin)
			} else {
				host.TokenRunner = func(token string) githubcli.Runner {
					if token != "" {
						t.Fatal("fixture acquired a GitHub token")
					}
					if kind == "readme" {
						dir := filepath.Join(host.PrepareRoot, "prepare", "git")
						if err := os.Mkdir(dir, 0700); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink("/dev/full", filepath.Join(dir, "README")); err != nil {
							t.Fatal(err)
						}
					}
					return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
						if kind == "add" || kind == "commit" {
							if args[0] != kind {
								return githubcli.Run(ctx, name, args, opts)
							}
						}
						switch kind {
						case "permission":
							return nil, &os.PathError{Op: "open", Path: opts.Dir, Err: syscall.EACCES}
						case "timeout":
							return nil, context.DeadlineExceeded
						}
						f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
						if err != nil {
							t.Fatal(err)
						}
						_, err = f.Write([]byte("fixture object"))
						_ = f.Close()
						if !errors.Is(err, syscall.ENOSPC) {
							t.Fatal("missing real kernel capacity evidence", err)
						}
						if kind == "stopped" {
							stopped = true
						}
						if kind == "cancelled" {
							cancel()
						}
						return nil, fmt.Errorf("git object write: %w", err)
					}
				}
			}
			before := len(memory.objects)
			out, err := FixturePrepare(ctx, raw, host)
			var capacity *PrepareCapacity
			wantCapacity := kind == "readme" || kind == "init" || kind == "add" || kind == "commit"
			if err == nil || errors.As(err, &capacity) != wantCapacity || out.Phase != "init_fixture_repo" {
				t.Fatalf("kind=%s outcome=%+v error=%v", kind, out, err)
			}
			if len(memory.objects) != before {
				t.Fatal("failed fixture initialization wrote immutable artifacts")
			}
		})
	}
}
