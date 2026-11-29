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
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

func TestPreparationFallsBackOnlyForRealLocalPreuploadCapacity(t *testing.T) {
	for _, kind := range []string{"capacity", "interrupted snapshot", "existing result", "ordinary", "stderr", "cancelled"} {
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

// Exercise the preparation stage, not just the capacity classifier: the runner
// returns the kernel's actual ENOSPC at each Git write boundary.
func TestPreparationCapacityRequiresLiveAuthoritativeAbsence(t *testing.T) {
	for _, kind := range []string{"readme", "init", "add", "commit", "ambiguous", "unprobed", "stopped", "cancelled", "permission", "timeout", "capacity_timeout", "stderr"} {
		t.Run(kind, func(t *testing.T) {
			usePrepareWorkRoot(t)
			memory := &memStore{objects: map[string][]byte{}}
			raw := storeAdmission(t, memory.objects, nil)
			store := &probingStore{memStore: memory}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := false
			host := Host{
				Store:         store,
				PrepareRoot:   t.TempDir(),
				Mint:          mintedToken,
				CapacityCheck: IsStorageExhausted,
				CheckAlive: func(context.Context) error {
					if stopped {
						return errors.New("workflow generation changed")
					}
					return nil
				},
			}
			if kind == "ambiguous" {
				store.prepareProbeErr = errors.New("artifact probe failed")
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
				host.Prepare = func(ctx context.Context, r prepare.Request, _ prepare.Deps) (prepare.Result, error) {
					_, err := githubcli.Run(ctx, "git", []string{"status"}, githubcli.RunOpts{Dir: r.WorkDir})
					return prepare.Result{}, err
				}
			} else {
				host.TokenRunner = func(string) githubcli.Runner {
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
						_, err = f.Write([]byte("checkout object"))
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
				host.Prepare = func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
					if kind == "readme" {
						readme := filepath.Join(r.WorkDir, "README")
						if err := os.Symlink("/dev/full", readme); err != nil {
							t.Fatal(err)
						}
						f, err := os.OpenFile(readme, os.O_WRONLY, 0)
						if err != nil {
							t.Fatal(err)
						}
						_, err = f.Write([]byte("checkout object"))
						_ = f.Close()
						return prepare.Result{}, err
					}
					if kind == "add" || kind == "commit" {
						for _, args := range [][]string{
							{"init"},
							{"config", "user.name", "fixture"},
							{"config", "user.email", "fixture@example.com"},
							{"config", "commit.gpgsign", "false"},
						} {
							if _, err := deps.Run(ctx, "git", args, githubcli.RunOpts{Dir: r.WorkDir}); err != nil {
								return prepare.Result{}, err
							}
						}
						if err := os.WriteFile(filepath.Join(r.WorkDir, "README"), []byte("checkout object"), 0600); err != nil {
							return prepare.Result{}, err
						}
						if _, err := deps.Run(ctx, "git", []string{"add", "README"}, githubcli.RunOpts{Dir: r.WorkDir}); err != nil {
							return prepare.Result{}, err
						}
						_, err := deps.Run(ctx, "git", []string{"commit", "-m", "snapshot"}, githubcli.RunOpts{Dir: r.WorkDir})
						return prepare.Result{}, err
					}
					_, err := deps.Run(ctx, "git", []string{"init"}, githubcli.RunOpts{Dir: r.WorkDir})
					return prepare.Result{}, err
				}
			}
			before := len(memory.objects)
			out, err := Prepare(ctx, raw, host)
			var capacity *PrepareCapacity
			wantCapacity := kind == "readme" || kind == "init" || kind == "add" || kind == "commit"
			if err == nil || errors.As(err, &capacity) != wantCapacity || (out.Phase != "prepare_snapshot" && out.Phase != "verify_preparation_replay") {
				t.Fatalf("kind=%s outcome=%+v error=%v", kind, out, err)
			}
			if len(memory.objects) != before {
				t.Fatal("failed preparation wrote immutable artifacts")
			}
		})
	}
}

func TestReplayPreparationSettingsJSONRoundTrip(t *testing.T) {
	usePrepareWorkRoot(t)
	memory := &memStore{objects: map[string][]byte{}}
	store := &probingStore{memStore: memory}
	document := reviewsettings.Empty()
	snapshot, err := document.Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Settings.Instances = snapshot.Settings.ReviewerInstances()
	req := PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", ConsolidationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, Settings: &snapshot}
	handoff := AdmissionHandoff{Schema: AdmissionSchema, InputSHA256: admissionInputHash(req), RepositoryID: 1, Admission: reviewprogress.Admission{RunID: req.RunID, Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
	raw := putAdmission(t, req, handoff, memory.objects, nil)
	prepareHost := Host{Store: store, Mint: mintedToken, Prepare: func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
		p, err := stubSnapshot(ctx, r, deps)
		if err != nil {
			return p, err
		}
		p.Manifest.Settings = r.Settings
		p.ManifestBytes, err = json.Marshal(p.Manifest)
		if err != nil {
			return p, err
		}
		p.ManifestSize, p.ManifestSHA256 = artifacts.HashBytes(p.ManifestBytes)
		return p, nil
	}}
	if _, err := Prepare(context.Background(), raw, prepareHost); err != nil {
		t.Fatal(err)
	}
	if replayed, err := ReplayPreparation(context.Background(), raw, Host{Store: store}); err != nil || !replayed {
		t.Fatalf("settings round trip: replayed=%t err=%v", replayed, err)
	}
}

func TestReplayPreparationRestoresVerifiedRecoveryGeneration(t *testing.T) {
	usePrepareWorkRoot(t)
	store := &memStore{objects: map[string][]byte{}}
	baseReq := admissionRequest()
	storedBody, err := json.Marshal(baseReq)
	if err != nil {
		t.Fatal(err)
	}
	storedKey := artifacts.RunPrefix(baseReq.RunID) + "/" + StoredInputPath
	store.objects[storedKey] = storedBody
	storedSize, storedSum := artifacts.HashBytes(storedBody)
	compact := baseReq
	compact.Providers = nil
	compact.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: storedSize, SHA256: storedSum}
	handoff := AdmissionHandoff{Schema: AdmissionSchema, InputSHA256: admissionInputHash(baseReq), RepositoryID: 42, Admission: reviewprogress.Admission{RunID: baseReq.RunID, Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
	raw := putAdmission(t, compact, handoff, store.objects, nil)
	req, err := DecodePrepare(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), raw, Host{Store: store, Mint: mintedToken, Prepare: stubSnapshot}); err != nil {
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
	req.Admission = nil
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

func TestPrepareCallSiteLivenessProtectsUnguardedStores(t *testing.T) {
	usePrepareWorkRoot(t)
	memory := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, memory.objects, nil)
	before := len(memory.objects)
	out, err := Prepare(context.Background(), raw, Host{Store: memory, Mint: mintedToken, Prepare: stubSnapshot, CheckAlive: func(context.Context) error { return errors.New("workflow no longer running") }})
	if err == nil || out.Phase != "commit_snapshot" || len(memory.objects) != before {
		t.Fatalf("unguarded store crossed stopped workflow boundary: %+v err=%v before=%d after=%d", out, err, before, len(memory.objects))
	}
}

func TestPrepareCustomRunnerRetainsCancellationAndHourCause(t *testing.T) {
	for _, kind := range []string{"cancel", "stage", "hour"} {
		t.Run(kind, func(t *testing.T) {
			usePrepareWorkRoot(t)
			store := &memStore{objects: map[string][]byte{}}
			raw := storeAdmission(t, store.objects, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var timerCancel context.CancelFunc
			host := Host{
				Store: store,
				Mint:  mintedToken,
				TokenRunner: func(string) githubcli.Runner {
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
				},
				Prepare: func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
					_, err := deps.Run(ctx, "git", []string{"status"}, githubcli.RunOpts{Dir: r.WorkDir})
					return prepare.Result{}, err
				},
			}
			if kind != "cancel" {
				cause := errStageDeadline
				if kind == "hour" {
					cause = ErrExecutionDeadline
				}
				ctx, timerCancel = context.WithTimeoutCause(ctx, 30*time.Millisecond, cause)
				defer timerCancel()
			}
			out, err := Prepare(ctx, raw, host)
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

func TestPreparePermissionBeforeCleanupCannotBecomeHourTimeout(t *testing.T) {
	usePrepareWorkRoot(t)
	store := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, store.objects, nil)
	ctx, cancel := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, ErrExecutionDeadline)
	defer cancel()
	permission := &os.PathError{Op: "open", Path: "prepare config", Err: syscall.EACCES}
	live := false
	out, err := Prepare(ctx, raw, Host{
		Store: store,
		Mint:  mintedToken,
		TokenRunner: func(string) githubcli.Runner {
			return func(runCtx context.Context, _ string, _ []string, _ githubcli.RunOpts) ([]byte, error) {
				live = runCtx.Err() == nil
				<-runCtx.Done() // runner cleanup outlives the earlier permission error
				return nil, permission
			}
		},
		Prepare: func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
			_, err := deps.Run(ctx, "git", []string{"status"}, githubcli.RunOpts{Dir: r.WorkDir})
			return prepare.Result{}, err
		},
	})
	if !live || !errors.Is(err, syscall.EACCES) || errors.Is(err, ErrExecutionDeadline) || out.Classification == "timed_out" || out.Phase != "prepare_snapshot" {
		t.Fatalf("independent prepare permission cause lost: live=%t out=%+v err=%v", live, out, err)
	}
}
