//go:build linux

package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

func TestPreparationFallsBackOnlyForRealLocalPreuploadCapacity(t *testing.T) {
	for _, kind := range []string{"capacity", "interrupted snapshot", "existing result", "legacy commit", "legacy partial", "ordinary", "stderr", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			usePrepareWorkRoot(t)
			store := &probingStore{memStore: &memStore{objects: map[string][]byte{}}}
			raw := storeAdmission(t, store.objects, nil)
			var orphanKey string
			if kind == "interrupted snapshot" {
				_, digest := artifacts.HashBytes([]byte("prior checkout"))
				var err error
				orphanKey, err = artifacts.SnapshotKey("abcdefghijklmnop", digest)
				if err != nil {
					t.Fatal(err)
				}
				store.objects[orphanKey] = []byte("prior checkout")
			}
			logs := logbudgettest.Capture(t, "prepare")
			ctx := logctx.With(context.Background(), logctx.LambdaRequestID, logbudget.RequestID)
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
				switch kind {
				case "existing result":
					store.objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath] = []byte("existing")
				case "legacy commit":
					store.objects["runs/abcdefghijklmnop/run-manifest.json"] = []byte("existing")
				case "legacy partial":
					store.objects["runs/abcdefghijklmnop/diff.patch"] = []byte("partial")
				}
				return prepare.Result{}, err
			}
			_, err := Prepare(ctx, raw, host)
			var capacity *PrepareCapacity
			if errors.As(err, &capacity) != (kind == "capacity" || kind == "interrupted snapshot") {
				t.Fatalf("kind=%s err=%v", kind, err)
			}
			if got := string(store.objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath]); (kind == "existing result" && got != "existing") || (kind != "existing result" && got != "") {
				t.Fatal("failed preparation modified the commit key")
			}
			if orphanKey != "" && string(store.objects[orphanKey]) != "prior checkout" {
				t.Fatal("fallback modified the earlier snapshot")
			}
			if kind == "capacity" {
				logbudgettest.Check(t, logbudget.PrepareCapacity, logs.Bytes())
			}
		})
	}
}

// Exercise the fixture stage, not just the capacity classifier: the runner
// returns the kernel's actual ENOSPC at each Git write boundary.
func TestFixtureInitializationCapacityRequiresLiveAuthoritativeAbsence(t *testing.T) {
	for _, kind := range []string{"readme", "init", "add", "commit", "partial", "ambiguous", "unprobed", "stopped", "cancelled", "permission", "timeout", "capacity_timeout", "stderr"} {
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
				// Hide the embedded exact-key probe capability.
				host.Store = struct{ artifacts.Store }{memory}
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
						if kind == "capacity_timeout" {
							err = errors.Join(err, context.DeadlineExceeded)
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
			if err == nil || errors.As(err, &capacity) != wantCapacity || (out.Phase != "init_fixture_repo" && out.Phase != "verify_preparation_replay") {
				t.Fatalf("kind=%s outcome=%+v error=%v", kind, out, err)
			}
			if len(memory.objects) != before {
				t.Fatal("failed fixture initialization wrote immutable artifacts")
			}
		})
	}
}

func TestReplayPreparationSettingsJSONRoundTrip(t *testing.T) {
	for _, kind := range []string{"legacy_map", "instances"} {
		t.Run(kind, func(t *testing.T) {
			memory, _ := useFixtureStorage(t)
			store := &probingStore{memStore: memory}
			document := reviewsettings.Empty()
			snapshot, err := document.Resolve(1)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "instances" {
				snapshot.Settings.Instances = snapshot.Settings.ReviewerInstances()

			}
			req := PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", ConsolidationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, Settings: &snapshot}
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := FixturePrepare(context.Background(), raw, Host{Store: store}); err != nil {
				t.Fatal(err)
			}
			if replayed, err := ReplayPreparation(context.Background(), raw, Host{Store: store}); err != nil || !replayed {
				t.Fatalf("valid %s round trip: replayed=%t err=%v", kind, replayed, err)
			}
		})
	}
}

func TestReplayPreparationRestoresVerifiedRecoveryGeneration(t *testing.T) {
	store, raw := useFixtureStorage(t)
	req, err := DecodePrepare(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FixturePrepare(t.Context(), raw, Host{Store: store}); err != nil {
		t.Fatal(err)
	}

	const generation = int64(3)
	recovery := RecoveryReference{Generation: generation, OriginalInput: *req.StoredInput}
	input, err := DecodePrepare(store.objects[artifacts.RunPrefix(req.RunID)+"/"+StoredInputPath])
	if err != nil {
		t.Fatal(err)
	}
	input.Recovery = &recovery
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(body)
	req.StoredInput.SizeBytes, req.StoredInput.SHA256 = size, sum
	req.StoredInputPath = RecoveryInputPath(generation)
	store.objects[artifacts.RunPrefix(req.RunID)+"/"+req.StoredInputPath] = body
	checked, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, progress := stageprogress.With(t.Context(), false)
	replayed, err := ReplayPreparation(ctx, checked, Host{Store: store})
	if err != nil || !replayed || progress.Generation.Load() != generation {
		t.Fatalf("replayed=%t generation=%d err=%v", replayed, progress.Generation.Load(), err)
	}
}

func TestFallbackPreparationUsesActualOriginalHourCause(t *testing.T) {
	for _, kind := range []string{"hour_expired", "stage_expired", "hour_active", "stage_active"} {
		t.Run(kind, func(t *testing.T) {
			store := &memStore{objects: map[string][]byte{}}
			raw := storeAdmission(t, store.objects, nil)
			hour := time.Now().Add(time.Hour)
			stageEnd := time.Now().Add(-time.Second)
			if strings.HasPrefix(kind, "hour") {
				hour = time.Now().Add(5*time.Second - time.Second)
				stageEnd = hour.Add(-5 * time.Second)
			}
			if strings.HasSuffix(kind, "active") {
				stageEnd = time.Now().Add(30 * time.Millisecond)
				if kind == "hour_active" {
					hour = stageEnd.Add(5 * time.Second)
				}
			}
			t.Setenv("MAR_PREPARATION_DEADLINE", stageEnd.Format(time.RFC3339Nano))
			ctx, cancel := WithExecutionDeadline(context.Background(), hour)
			defer cancel()
			host := Host{Store: store, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) { <-ctx.Done(); return "", ctx.Err() }}
			out, err := Prepare(ctx, raw, host)
			if err == nil {
				t.Fatal("expired fallback succeeded")
			}
			if strings.HasPrefix(kind, "hour") && (out.Classification != "timed_out" || out.Phase != "execution_deadline") {
				t.Fatalf("hour cause lost: %+v %v", out, err)
			}
			if strings.HasPrefix(kind, "stage") && out.Phase == "execution_deadline" {
				t.Fatalf("stage impersonated hour: %+v %v", out, err)
			}
		})
	}
}

func TestFixtureCallSiteLivenessProtectsUnguardedStores(t *testing.T) {
	memory, raw := useFixtureStorage(t)
	before := len(memory.objects)
	out, err := FixturePrepare(context.Background(), raw, Host{Store: memory, CheckAlive: func(context.Context) error { return errors.New("workflow no longer running") }})
	if err == nil || out.Phase != "commit_snapshot" || len(memory.objects) != before {
		t.Fatalf("unguarded store crossed stopped workflow boundary: %+v err=%v before=%d after=%d", out, err, before, len(memory.objects))
	}
}

func TestFixtureCustomRunnerRetainsCancellationAndHourCause(t *testing.T) {
	for _, kind := range []string{"cancel", "stage", "hour"} {
		t.Run(kind, func(t *testing.T) {
			store, raw := useFixtureStorage(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var timerCancel context.CancelFunc
			host := Host{Store: store, TokenRunner: func(string) githubcli.Runner {
				return func(runCtx context.Context, _ string, _ []string, _ githubcli.RunOpts) ([]byte, error) {
					cmd := exec.CommandContext(runCtx, "sleep", "60")
					cmd.Env = []string{}
					if err := cmd.Start(); err != nil {
						return nil, err
					}
					if kind == "cancel" {
						cancel()
					}
					return nil, cmd.Wait() // plain exec.ExitError, no githubcli wrapper
				}
			}}
			if kind != "cancel" {
				cause := errStageDeadline
				if kind == "hour" {
					cause = ErrExecutionDeadline
				}
				ctx, timerCancel = context.WithTimeoutCause(ctx, 30*time.Millisecond, cause)
				defer timerCancel()
			}
			out, err := FixturePrepare(ctx, raw, host)
			want := context.DeadlineExceeded
			if kind == "cancel" {
				want = context.Canceled
			}
			if !errors.Is(err, want) {
				t.Fatalf("custom runner lost context errno: %+v %v", out, err)
			}
			if kind == "hour" && (!errors.Is(err, ErrExecutionDeadline) || out.Phase != "execution_deadline" || out.Classification != "timed_out") {
				t.Fatalf("custom runner lost actual hour cause: %+v %v", out, err)
			}
		})
	}
}

func TestFixturePermissionBeforeCleanupCannotBecomeHourTimeout(t *testing.T) {
	store, raw := useFixtureStorage(t)
	ctx, cancel := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, ErrExecutionDeadline)
	defer cancel()
	permission := &os.PathError{Op: "open", Path: "fixture config", Err: syscall.EACCES}
	live := false
	out, err := FixturePrepare(ctx, raw, Host{Store: store, TokenRunner: func(string) githubcli.Runner {
		return func(runCtx context.Context, _ string, _ []string, _ githubcli.RunOpts) ([]byte, error) {
			live = runCtx.Err() == nil
			<-runCtx.Done() // runner cleanup outlives the earlier permission error
			return nil, permission
		}
	}})
	if !live || !errors.Is(err, syscall.EACCES) || errors.Is(err, ErrExecutionDeadline) || out.Classification == "timed_out" || out.Phase != "init_fixture_repo" {
		t.Fatalf("independent fixture permission cause lost: live=%t out=%+v err=%v", live, out, err)
	}
}
