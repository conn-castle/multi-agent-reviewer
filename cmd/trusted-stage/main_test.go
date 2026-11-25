package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda/messages"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/trustedworkflow"
)

type memoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	writes  int
}

func (s *memoryStore) HeadBucket(context.Context, string) error { return nil }
func (s *memoryStore) PutImmutable(ctx context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	n, h := artifacts.HashBytes(raw)
	if n != size || h != sum {
		return artifacts.ErrIntegrity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	s.objects[key] = raw
	s.writes++
	return nil
}
func (s *memoryStore) ExactObjectExists(ctx context.Context, _, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok, ctx.Err()
}
func (s *memoryStore) GetExact(ctx context.Context, _, key string, d io.Writer, max int64) (int64, string, error) {
	s.mu.Lock()
	raw, ok := s.objects[key]
	s.mu.Unlock()
	if ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	if !ok {
		return 0, "", &s3types.NoSuchKey{}
	}
	n, h := artifacts.HashBytes(raw)
	if n > max {
		return 0, "", errors.New("too large")
	}
	_, err := d.Write(raw)
	return n, h, err
}
func (s *memoryStore) GetVerified(ctx context.Context, b, key string, d io.Writer, n int64, h string) error {
	var out bytes.Buffer
	size, sum, err := s.GetExact(ctx, b, key, &out, n)
	if err != nil {
		return err
	}
	if size != n || sum != h {
		return artifacts.ErrIntegrity
	}
	_, err = d.Write(out.Bytes())
	return err
}
func inputFor(run string) preparationInput {
	return preparationInput{Request: `{"run_id":"` + run + `","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"providerattempt0"}]}`, Execution: "arn:aws:states:us-east-1:123456789012:execution:fixture:run", ExecutionDeadline: time.Now().Add(time.Hour).Format(time.RFC3339Nano), StageStartedAt: time.Now()}
}
func runtimeContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func TestPreparationHandlerReplaysExactSnapshotAndRetriesPartialCommit(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	scratch := t.TempDir()
	input := inputFor("abcdefghijklmnop")
	check := func(context.Context) error { return nil }
	host := func(root string) cloudstage.Host { return cloudstage.Host{PrepareRoot: root} }
	if out, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err != nil || out.Classification != "success" {
		t.Fatalf("first invocation: %+v %v", out, err)
	}
	writes := store.writes
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", filepath.Join(scratch, "missing"), store, check, func(string) cloudstage.Host {
		t.Fatal("replay attempted to construct a workspace host")
		return cloudstage.Host{}
	}); err != nil {
		t.Fatal(err)
	}
	if store.writes != writes {
		t.Fatal("replay mutated immutable snapshot")
	}
	input.Request = strings.Replace(input.Request, "acme/widget", "ACME/WIDGET", 1)
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err != nil {
		t.Fatal("logical repository casing broke snapshot replay", err)
	}
	input.Request = strings.Replace(input.Request, `"pull_number":3`, `"pull_number":4`, 1)
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err == nil {
		t.Fatal("different PR accepted committed snapshot")
	}
	input = inputFor("abcdefghijklmnop")
	var snapshotKey string
	for key := range store.objects {
		if strings.HasPrefix(key, "snapshots/abcdefghijklmnop/") {
			snapshotKey = key
		}
	}
	snapshot := store.objects[snapshotKey]
	if snapshot == nil {
		t.Fatal("no snapshot was written")
	}
	store.objects[snapshotKey] = []byte("corrupt")
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err == nil {
		t.Fatal("corrupt immutable input accepted")
	}
	delete(store.objects, snapshotKey)
	_, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, func(string) cloudstage.Host {
		t.Fatal("expired replay attempted to regenerate the checkout")
		return cloudstage.Host{}
	})
	var response messages.InvokeResponse_Error
	const notice = "The saved code snapshot is no longer available. Start a new review to review the current pull request."
	if !errors.As(err, &response) || response.Type != "SnapshotUnavailable" || response.Message != notice || store.writes != writes {
		t.Fatalf("expired replay: %v, writes=%d", err, store.writes)
	}
	store.objects[snapshotKey] = snapshot
	delete(store.objects, "runs/abcdefghijklmnop/"+artifacts.PrepareResultPath)
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err != nil {
		t.Fatalf("retry after interrupted commitment: %v", err)
	}
}
func TestStoppedPreparationHasNoEffectsAndPollerJoins(t *testing.T) {
	for _, kind := range []string{"cancelled", "stopped", "poller"} {
		t.Run(kind, func(t *testing.T) {
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			ctx := runtimeContext(t)
			if kind == "cancelled" {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			var calls int
			var mu sync.Mutex
			check := func(ctx context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				calls++
				if kind == "stopped" || (kind == "poller" && calls > 1) {
					return errors.New("workflow stopped")
				}
				return ctx.Err()
			}
			makeHost := func(root string) cloudstage.Host {
				if kind != "poller" {
					t.Fatal("expired/stopped invocation created host")
				}
				return cloudstage.Host{PrepareRoot: root, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) { <-ctx.Done(); return "", ctx.Err() }}
			}
			_, err := handlePreparation(ctx, input, "prepare", t.TempDir(), store, check, makeHost)
			if err == nil || store.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, store.writes)
			}
			mu.Lock()
			atReturn := calls
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if calls != atReturn {
				t.Fatal("poller active after handler return")
			}
		})
	}
}
func TestWarmPreparationRunnerKeepsTokensAndWorkspacesPrivate(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("HOME", "ambient-home")
	scratch := t.TempDir()
	old := filepath.Join(scratch, "mar-prepare-abandoned")
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cleanWorkspaces(scratch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("abandoned workspace retained")
	}
	var roots []string
	for _, token := range []string{"first-token", "second-token"} {
		root, err := os.MkdirTemp(scratch, "mar-prepare-")
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
		run := scopedRunner(token, root, func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			env := map[string]string{}
			for _, pair := range opts.Env {
				k, v, _ := strings.Cut(pair, "=")
				if _, ok := env[k]; ok {
					t.Fatal("duplicate environment key", k)
				}
				env[k] = v
			}
			if env["GH_TOKEN"] != token || env["HOME"] != root || env["TMPDIR"] != root || env["GH_CONFIG_DIR"] != root+"/gh" || env["GH_ENTERPRISE_TOKEN"] != "" {
				t.Fatal("invocation token/workspace leaked", env)
			}
			return githubcli.Run(ctx, "sh", []string{"-c", "test \"$GH_TOKEN\" = \"" + token + "\" && test \"$HOME\" = \"" + root + "\""}, opts)
		})
		if _, err := run(runtimeContext(t), "git", nil, githubcli.RunOpts{Env: []string{"PATH=" + os.Getenv("PATH"), "GH_TOKEN=old", "HOME=old", "GH_ENTERPRISE_TOKEN=old"}}); err != nil {
			t.Fatal(err)
		}
	}
	if roots[0] == roots[1] || os.Getenv("GH_TOKEN") != "ambient-token" || os.Getenv("HOME") != "ambient-home" {
		t.Fatal("warm invocation changed shared state")
	}
}
func TestPreparationChecksWorkflowImmediatelyBeforeImmutableWrite(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	ctx := runtimeContext(t)
	s := checkedStore{Store: store, check: func(context.Context) error { return errors.New("stopped") }}
	raw := []byte("commit")
	n, h := artifacts.HashBytes(raw)
	if err := s.PutImmutable(ctx, "mar-dev-bucket", "key", bytes.NewReader(raw), n, h, "text/plain"); err == nil || store.writes != 0 {
		t.Fatal("stopped execution committed")
	}
}

func TestPreparationNestedDeadlineDoesNotExhaustOriginalHour(t *testing.T) {
	for _, phase := range []string{"check", "poller", "mint"} {
		t.Run(phase, func(t *testing.T) {
			scratch := t.TempDir()
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			input.ExecutionDeadline = time.Now().Add(-time.Hour + 10*time.Second).Add(time.Hour).Format(time.RFC3339Nano)
			dependency := func(ctx context.Context) error {
				short, cancel := context.WithTimeout(ctx, time.Millisecond)
				defer cancel()
				<-short.Done()
				if ctx.Err() != nil {
					t.Error("handler expired before shorter dependency")
				}
				return short.Err()
			}
			var checks atomic.Int32
			check := func(ctx context.Context) error {
				if phase == "check" || (phase == "poller" && checks.Add(1) > 1) {
					return dependency(ctx)
				}
				return nil
			}
			host := func(root string) cloudstage.Host {
				if phase == "check" {
					t.Fatal("failed initial check created host")
				}
				return cloudstage.Host{PrepareRoot: root, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
					if phase == "mint" {
						return "", dependency(ctx)
					}
					<-ctx.Done()
					return "", context.Cause(ctx)
				}}
			}
			_, err := handlePreparation(runtimeContext(t), input, "prepare", scratch, store, check, host)
			if typed, ok := err.(messages.InvokeResponse_Error); !ok || typed.Type != "PreparationFailed" {
				t.Fatalf("short dependency must remain a preparation failure: %v", err)
			}
		})
	}
}

// The public handlers retain original-hour expiry while a dependency's own
// timeout remains an ordinary stage failure even when the hour is the cap.
func TestPreparationClockSkewAllowsFixtureAndImmutableReplay(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	input := inputFor("abcdefghijklmnop")
	input.ExecutionDeadline = time.Now().Add(cloudstage.ExecutionClockSkewAllowance).Add(time.Hour).Format(time.RFC3339Nano)
	input.StageStartedAt = time.Now().Add(cloudstage.ExecutionClockSkewAllowance)
	scratch := t.TempDir()
	check := func(ctx context.Context) error { return ctx.Err() }
	if out, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, func(root string) cloudstage.Host {
		return cloudstage.Host{PrepareRoot: root}
	}); err != nil || out.Classification != "success" {
		t.Fatalf("skewed fixture: %+v %v", out, err)
	}
	writes := store.writes
	if out, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, func(string) cloudstage.Host {
		t.Fatal("skewed replay recreated snapshot")
		return cloudstage.Host{}
	}); err != nil || out.Classification != "success" || store.writes != writes {
		t.Fatalf("skewed replay: %+v %v writes=%d want=%d", out, err, store.writes, writes)
	}
}

// The published skew allowance validates metadata; canonical original-hour
// identity remains distinct from the local work and physical ceilings.
func TestStoppedWorkflowGuardsBothPrepareWrites(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	guard := checkedStore{Store: store, check: func(context.Context) error { return failure.New("workflow generation stopped") }}
	body := []byte("synthetic")
	n, sum := artifacts.HashBytes(body)
	for _, key := range []string{"runs/abcdefghijklmnop/" + artifacts.PrepareResultPath, "snapshots/abcdefghijklmnop/" + sum + ".tar.gz"} {
		if err := guard.PutImmutable(t.Context(), "mar-dev-bucket", key, bytes.NewReader(body), n, sum, "application/gzip"); err == nil {
			t.Fatalf("stopped workflow wrote %s", key)
		}
	}
	if store.writes != 0 {
		t.Fatalf("writes=%d", store.writes)
	}
}

func TestPreparationCleanupRetainsPrimaryInvocationFailure(t *testing.T) {
	for _, kind := range []string{"capacity", "stop", "success"} {
		t.Run(kind, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("requires ordinary user directory permissions")
			}
			scratch := t.TempDir()
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			stopped := false
			check := func(context.Context) error {
				if stopped {
					return failure.New("workflow generation stopped")
				}
				return nil
			}
			var locked string
			makeHost := func(root string) cloudstage.Host {
				locked = filepath.Join(root, "locked")
				if err := os.Mkdir(locked, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(locked, "file"), []byte("owned"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(locked, 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
				return cloudstage.Host{PrepareRoot: root, CapacityCheck: cloudstage.IsStorageExhausted, TokenRunner: func(string) githubcli.Runner {
					return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
						if kind == "success" {
							return githubcli.Run(ctx, name, args, opts)
						}
						if kind == "stop" {
							stopped = true
							return nil, failure.New("workflow generation stopped")
						}
						f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
						if err != nil {
							t.Fatal(err)
						}
						_, err = f.Write([]byte("fixture object"))
						_ = f.Close()
						return nil, fmt.Errorf("fixture object: %w", err)
					}
				}}
			}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "fixture-prepare"))
			t.Cleanup(func() { slog.SetDefault(previous) })
			_, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, makeHost)
			found := 0
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == "preparation_workspace_cleanup_failed" {
					found++
					if line["level"] != "ERROR" || line["operation"] != "unlinkat" || line["errno"] != syscall.EACCES.Error() ||
						line["cause"] != nil || !strings.Contains(fmt.Sprint(line["error_types"]), "syscall.Errno") {
						t.Fatalf("cleanup lost the OS diagnosis: %v", line)
					}
				}
			}
			if found != 1 {
				t.Fatalf("wanted one workspace cleanup error: %s", &logs)
			}
			var response messages.InvokeResponse_Error
			want := "PreparationFailed"
			if kind == "capacity" {
				want = "PrepareCapacity"
			}
			if !errors.As(err, &response) || response.Type != want || !strings.Contains(response.Message, "workspace cleanup failed") {
				t.Fatalf("cleanup replaced primary protocol/cause: %v", err)
			}
			if kind == "stop" && !strings.Contains(response.Message, "fixture git init failed") {
				t.Fatalf("primary stop operation lost: %v", err)
			}
		})
	}
}

func TestPreparationDependencyTimeoutAfterCleanupDoesNotClaimHour(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	input := inputFor("abcdefghijklmnop")
	input.ExecutionDeadline = time.Now().Add(-time.Hour + 5*time.Second + 200*time.Millisecond).Add(time.Hour).Format(time.RFC3339Nano)
	store := &memoryStore{objects: map[string][]byte{}}
	_, err := handlePreparation(runtimeContext(t), input, "prepare", t.TempDir(), store, func(ctx context.Context) error { return ctx.Err() }, func(root string) cloudstage.Host {
		return cloudstage.Host{PrepareRoot: root, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			_, dependency := (&http.Client{Timeout: 10 * time.Millisecond}).Do(req)
			if dependency == nil || ctx.Err() != nil {
				t.Fatalf("dependency=%v handler=%v", dependency, ctx.Err())
			}
			<-ctx.Done() // detached dependency cleanup outlives original-hour work
			return "", dependency
		}}
	})
	var response messages.InvokeResponse_Error
	if !errors.As(err, &response) || response.Type != "PreparationFailed" {
		t.Fatalf("earlier dependency error relabeled by cleanup: %v", err)
	}
}

func TestPreparationGuardJoinsCancelledCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	calls := 0
	g, err := trustedworkflow.Start(ctx, func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return nil
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	cancel()
	done := make(chan struct{})
	go func() { g.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("owned liveness poller not joined")
	}
}

// The actual SDK resolves these endpoints and attempts a signed HTTP request.
// A recording transport returns an error, so no external AWS call occurs.

func TestPreparationStopsManagedGitOnLivenessLossOrBound(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("Linux process-group cleanup")
	}
	for _, reason := range []string{"liveness_lost", "stage_deadline", "runtime_deadline"} {
		t.Run(reason, func(t *testing.T) {
			root := t.TempDir()
			ready := filepath.Join(root, "git.pid")
			git := filepath.Join(root, "git")
			if err := os.WriteFile(git, []byte(`#!/bin/sh
printf '%s\n' "$$" > "`+ready+`"
exec /bin/sleep 60
`), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "fixture-prepare"))
			defer slog.SetDefault(old)
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			if reason == "stage_deadline" {
				input.StageStartedAt = time.Now().Add(-895*time.Second + 2*time.Second)
			}
			check := func(ctx context.Context) error {
				if reason == "liveness_lost" {
					if _, err := os.Stat(ready); err == nil {
						return errors.New("PRIVATE_LIVENESS_FAILURE")
					}
				}
				return ctx.Err()
			}
			runtime := runtimeContext(t)
			if reason == "runtime_deadline" {
				// The function runtime, less its 5s exit reserve, ends before the stage limit.
				var cancel context.CancelFunc
				runtime, cancel = context.WithTimeout(runtime, 7*time.Second)
				defer cancel()
			}
			_, err := handlePreparation(runtime, input, "fixture-prepare", t.TempDir(), store, check, func(root string) cloudstage.Host {
				return cloudstage.Host{PrepareRoot: root}
			})
			var response messages.InvokeResponse_Error
			if !errors.As(err, &response) || response.Type != "PreparationFailed" {
				t.Fatalf("preparation failure changed: %v", err)
			}
			if _, exists := store.objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath]; exists {
				t.Fatal("stopped preparation committed a run")
			}
			raw, err := os.ReadFile(ready)
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || parseErr != nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Fatalf("Git command was not reaped: pid=%d, read=%v, parse=%v", pid, err, parseErr)
			}
			var stops []map[string]any
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == "stop_requested" {
					stops = append(stops, line)
				}
			}
			if len(stops) != 1 || stops[0]["level"] != "WARN" || stops[0]["reason"] != reason ||
				stops[0]["target"] != "native_process" || stops[0]["output_saved"] != nil || stops[0]["run_id"] != "abcdefghijklmnop" ||
				strings.Contains(logs.String(), "PRIVATE_LIVENESS_FAILURE") {
				t.Fatalf("unexpected preparation stop logs: %v", stops)
			}
		})
	}
}
