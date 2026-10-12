package main

import (
	"bytes"
	"context"
	"fmt"

	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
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
		return 0, "", errors.New("absent")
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
	return preparationInput{Request: `{"run_id":"` + run + `","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"providerattempt0"}]}`, Execution: "arn:aws:states:us-east-1:123456789012:execution:fixture:run", ExecutionStartedAt: time.Now(), StageStartedAt: time.Now()}
}
func runtimeContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func TestPreparationHandlerReplaysExactSnapshotAndRejectsPartialOrChangedIdentity(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	scratch := t.TempDir()
	input := inputFor("abcdefghijklmnop")
	check := func(context.Context) error { return nil }
	host := func(root string) cloudstage.Host { return cloudstage.Host{PrepareRoot: root} }
	if out, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err != nil || out.Classification != "success" {
		t.Fatalf("first invocation: %+v %v", out, err)
	}
	writes := store.writes
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, func(string) cloudstage.Host { t.Fatal("replay recloned snapshot"); return cloudstage.Host{} }); err != nil {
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
	store.objects["runs/abcdefghijklmnop/diff.patch"] = []byte("corrupt")
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err == nil {
		t.Fatal("corrupt immutable input accepted")
	}
	delete(store.objects, "runs/abcdefghijklmnop/run-manifest.json")
	if _, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, host); err == nil {
		t.Fatal("partial upload recloned")
	}
}
func TestExpiredOrStoppedPreparationHasNoEffectsAndPollerJoins(t *testing.T) {
	for _, kind := range []string{"stage", "hour", "hour_and_stage", "no_runtime", "cancelled", "stopped", "poller"} {
		t.Run(kind, func(t *testing.T) {
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			ctx := runtimeContext(t)
			if kind == "stage" {
				input.StageStartedAt = time.Now().Add(-901 * time.Second)
			}
			if kind == "hour" || kind == "hour_and_stage" {
				input.ExecutionStartedAt = time.Now().Add(-time.Hour - time.Second)
			}
			if kind == "hour_and_stage" {
				input.StageStartedAt = time.Now().Add(-2 * time.Hour)
			}
			if kind == "no_runtime" {
				ctx = context.Background()
			}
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
			productWrites := 0
			for key := range store.objects {
				if !strings.HasPrefix(key, "runs/abcdefghijklmnop/preparation/timing/") {
					productWrites++
				}
			}
			if err == nil || productWrites != 0 {
				t.Fatalf("err=%v product_writes=%d diagnostic_writes=%d", err, productWrites, store.writes-productWrites)
			}
			if kind == "hour" || kind == "hour_and_stage" {
				if calls != 0 {
					t.Fatal("expired original hour checked workflow")
				}
				if typed, ok := err.(messages.InvokeResponse_Error); !ok || typed.Type != cloudstage.ExecutionDeadlineFailure {
					t.Fatalf("hour expiry must retain the orchestration timeout type: %v", err)
				}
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
			input.ExecutionStartedAt = time.Now().Add(-time.Hour + 10*time.Second)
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

func TestPreparationActiveDeadlineClassification(t *testing.T) {
	for _, bound := range []string{"hour", "stage", "runtime", "hour_future_stage", "stage_future_execution"} {
		t.Run(bound, func(t *testing.T) {
			scratch := t.TempDir()
			store := &memoryStore{objects: map[string][]byte{}}
			input := inputFor("abcdefghijklmnop")
			ctx := runtimeContext(t)
			switch bound {
			case "hour", "hour_future_stage":
				input.ExecutionStartedAt = time.Now().Add(-time.Hour + 5*time.Second + 200*time.Millisecond)
				if bound == "hour_future_stage" {
					input.StageStartedAt = time.Now().Add(cloudstage.ExecutionClockSkewAllowance)
				}
			case "stage", "stage_future_execution":
				input.StageStartedAt = time.Now().Add(-900*time.Second + 5*time.Second + 200*time.Millisecond)
				if bound == "stage_future_execution" {
					input.ExecutionStartedAt = time.Now().Add(cloudstage.ExecutionClockSkewAllowance)
				}
			case "runtime":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 5*time.Second+200*time.Millisecond)
				defer cancel()
			}
			check := func(ctx context.Context) error {
				if ctx.Err() != nil {
					t.Fatal("handler was not active before cutoff")
				}
				<-ctx.Done()
				return ctx.Err()
			}
			_, err := handlePreparation(ctx, input, "prepare", scratch, store, check, func(string) cloudstage.Host {
				t.Fatal("expired check created host")
				return cloudstage.Host{}
			})
			want := "PreparationFailed"
			if strings.HasPrefix(bound, "hour") {
				want = cloudstage.ExecutionDeadlineFailure
			}
			if typed, ok := err.(messages.InvokeResponse_Error); !ok || typed.Type != want || store.writes != 0 {
				t.Fatalf("%s cutoff: err=%v writes=%d", bound, err, store.writes)
			}
		})
	}
}

func TestPreparationRemoteClockSkewKeepsLocalAndCapturedCeilings(t *testing.T) {
	for _, kind := range []string{"future_stage", "future_execution", "both_future", "captured_stage", "captured_hour", "runtime"} {
		t.Run(kind, func(t *testing.T) {
			before := time.Now()
			input := inputFor("abcdefghijklmnop")
			input.ExecutionStartedAt = before.Add(cloudstage.ExecutionClockSkewAllowance)
			input.StageStartedAt = before.Add(cloudstage.ExecutionClockSkewAllowance)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			stageEnd := before.Add(900 * time.Second)
			hourEnd := before.Add(time.Hour)
			switch kind {
			case "future_stage":
				input.ExecutionStartedAt = before.Add(-10 * time.Second)
				hourEnd = input.ExecutionStartedAt.Add(time.Hour)
			case "future_execution":
				input.StageStartedAt = before.Add(-10 * time.Second)
				stageEnd = input.StageStartedAt.Add(900 * time.Second)
			case "captured_stage":
				input.StageStartedAt = before.Add(-890 * time.Second)
				stageEnd = input.StageStartedAt.Add(900 * time.Second)
			case "captured_hour":
				input.ExecutionStartedAt = before.Add(-time.Hour + 10*time.Second)
				hourEnd = input.ExecutionStartedAt.Add(time.Hour)
				stageEnd = hourEnd
			case "runtime":
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				stageEnd, _ = ctx.Deadline()
			}
			hourEnd = input.ExecutionStartedAt.Add(time.Hour)
			store := &memoryStore{objects: map[string][]byte{}}
			checks := 0
			check := func(ctx context.Context) error {
				checks++
				deadline, ok := ctx.Deadline()
				hour, captured := cloudstage.ExecutionBound(ctx)
				// Locally clamped bounds are captured inside the handler; permit
				// only the measured elapsed time, not any remote-clock extension.
				elapsed := time.Since(before)
				if !ok || deadline.Before(stageEnd.Add(-5*time.Second)) || deadline.After(stageEnd.Add(-5*time.Second).Add(elapsed)) {
					t.Fatalf("stage bound=%s expected=%s..%s", deadline, stageEnd.Add(-5*time.Second), stageEnd.Add(-5*time.Second).Add(elapsed))
				}
				if !captured || !hour.Equal(hourEnd) {
					t.Fatalf("original hour bound=%s expected=%s..%s", hour, hourEnd, hourEnd.Add(elapsed))
				}
				return errors.New("stop after observing public handler budgets")
			}
			_, err := handlePreparation(ctx, input, "fixture-prepare", t.TempDir(), store, check, func(string) cloudstage.Host {
				t.Fatal("failed initial check created host")
				return cloudstage.Host{}
			})
			if typed, ok := err.(messages.InvokeResponse_Error); !ok || typed.Type != "PreparationFailed" || checks != 1 || store.writes != 0 {
				t.Fatalf("clock skew failed before check or changed cause: err=%v checks=%d writes=%d", err, checks, store.writes)
			}
		})
	}
}

func TestPreparationClockSkewAllowsFixtureAndImmutableReplay(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	input := inputFor("abcdefghijklmnop")
	input.ExecutionStartedAt = time.Now().Add(cloudstage.ExecutionClockSkewAllowance)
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

func TestPreparationTimingSurvivesStoppedWorkflowWithoutProductWrites(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	checks := 0
	guard := checkedStore{Store: store, check: func(context.Context) error { checks++; return failure.New("workflow generation stopped") }, timingPrefix: "runs/abcdefghijklmnop/preparation/timing/"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = context.WithoutCancel(ctx) // telemetry’s existing bounded evidence context
	body := []byte("diagnostic")
	n, sum := artifacts.HashBytes(body)
	for _, key := range []string{"runs/abcdefghijklmnop/preparation/timing/attempt/0001.json", "runs/abcdefghijklmnop/run-manifest.json", "runs/other-run/preparation/timing/attempt/0001.json", "runs/abcdefghijklmnop/preparation.json"} {
		err := guard.PutImmutable(ctx, "mar-dev-bucket", key, bytes.NewReader(body), n, sum, "application/json")
		if strings.Contains(key, "/abcdefghijklmnop/preparation/timing/") != (err == nil) {
			t.Fatalf("guard bypass boundary: key=%s err=%v", key, err)
		}
	}
	if checks != 3 || store.writes != 1 {
		t.Fatalf("checks=%d writes=%d", checks, store.writes)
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
			_, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", scratch, store, check, makeHost)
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

func TestPreparationRejectsFutureMetadataBeforeEffects(t *testing.T) {
	for _, field := range []string{"execution", "stage"} {
		for _, offset := range []time.Duration{6 * time.Second, time.Minute, time.Hour} {
			t.Run(field+"_"+offset.String(), func(t *testing.T) {
				input := inputFor("abcdefghijklmnop")
				future := time.Now().Add(offset)
				if field == "execution" {
					input.ExecutionStartedAt = future
				} else {
					input.StageStartedAt = future
				}
				_, err := handlePreparation(runtimeContext(t), input, "fixture-prepare", filepath.Join(t.TempDir(), "uncreated"), nil, func(context.Context) error { t.Fatal("invalid metadata checked workflow"); return nil }, func(string) cloudstage.Host { t.Fatal("invalid metadata created host"); return cloudstage.Host{} })
				var response messages.InvokeResponse_Error
				if !errors.As(err, &response) || response.Type != "PreparationFailed" || !strings.Contains(response.Message, "five-second clock skew allowance") || !strings.Contains(response.Message, "verify") {
					t.Fatalf("invalid metadata not actionable: %v", err)
				}
			})
		}
		t.Run(field+"_absurd", func(t *testing.T) {
			input := inputFor("abcdefghijklmnop")
			future := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
			if field == "execution" {
				input.ExecutionStartedAt = future
			} else {
				input.StageStartedAt = future
			}
			_, err := handlePreparation(runtimeContext(t), input, "prepare", t.TempDir(), nil, func(context.Context) error { t.Fatal("absurd metadata checked workflow"); return nil }, func(string) cloudstage.Host { t.Fatal("absurd metadata created host"); return cloudstage.Host{} })
			var response messages.InvokeResponse_Error
			if !errors.As(err, &response) || response.Type != "PreparationFailed" || !strings.Contains(response.Message, "five-second clock skew allowance") {
				t.Fatalf("absurd timestamp accepted: %v", err)
			}
		})
	}
}

func TestPreparationRetriesRetainImmutableSkewedEnvelopes(t *testing.T) {
	for _, bound := range []string{"stage", "hour"} {
		t.Run(bound, func(t *testing.T) {
			before := time.Now()
			input := inputFor("abcdefghijklmnop")
			input.StageStartedAt = before.Add(cloudstage.ExecutionClockSkewAllowance)
			input.ExecutionStartedAt = before.Add(cloudstage.ExecutionClockSkewAllowance)
			if bound == "hour" {
				input.ExecutionStartedAt = before.Add(-time.Hour + 10*time.Second)
			}
			originalHour := input.ExecutionStartedAt.Add(time.Hour)
			originalStage := input.StageStartedAt.Add(900 * time.Second)
			var ends []time.Time
			for attempt := 0; attempt < 2; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
				_, err := handlePreparation(ctx, input, "fixture-prepare", t.TempDir(), nil, func(ctx context.Context) error {
					end, _ := ctx.Deadline()
					ends = append(ends, end)
					captured, ok := cloudstage.ExecutionBound(ctx)
					if !ok || !captured.Equal(originalHour) || end.After(originalHour.Add(-5*time.Second)) || end.After(originalStage.Add(-5*time.Second)) || end.After(before.Add(900*time.Second)) {
						t.Fatalf("attempt=%d escaped original envelope: hour=%s stage=%s work=%s captured=%s", attempt, originalHour, originalStage, end, captured)
					}
					return failure.New("stop after inspecting retry budget")
				}, func(string) cloudstage.Host { t.Fatal("failed retry check created host"); return cloudstage.Host{} })
				cancel()
				var response messages.InvokeResponse_Error
				if !errors.As(err, &response) || response.Type != "PreparationFailed" {
					t.Fatalf("retry check cause changed: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if bound == "hour" && !ends[0].Equal(ends[1]) {
				t.Fatalf("hour deadline reset across retries: %s %s", ends[0], ends[1])
			}
		})
	}
}

func TestPreparationSlightSkewIsValidationOnly(t *testing.T) {
	for _, skew := range []time.Duration{time.Millisecond, 4900 * time.Millisecond, 5 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			before := time.Now()
			input := inputFor("abcdefghijklmnop")
			input.ExecutionStartedAt = before.Add(skew)
			input.StageStartedAt = before.Add(skew)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			calls := 0
			_, err := handlePreparation(ctx, input, "fixture-prepare", t.TempDir(), nil, func(ctx context.Context) error {
				calls++
				end, _ := ctx.Deadline()
				original, ok := cloudstage.ExecutionBound(ctx)
				if !ok || !original.Equal(input.ExecutionStartedAt.Add(time.Hour)) || end.After(input.StageStartedAt.Add(900*time.Second-5*time.Second)) || end.After(time.Now().Add(900*time.Second-5*time.Second)) || end.After(before.Add(900*time.Second)) {
					t.Fatalf("skew=%s original=%s end=%s", skew, original, end)
				}
				return failure.New("stop after validating slight skew")
			}, func(string) cloudstage.Host { t.Fatal("failed check created host"); return cloudstage.Host{} })
			if err == nil || calls != 1 {
				t.Fatalf("valid slight skew rejected before check: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestPreparationDependencyTimeoutAfterCleanupDoesNotClaimHour(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	input := inputFor("abcdefghijklmnop")
	input.ExecutionStartedAt = time.Now().Add(-time.Hour + 5*time.Second + 200*time.Millisecond)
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

func TestPreparationLocalCeilingDoesNotImpersonateOriginalHour(t *testing.T) {
	input := inputFor("abcdefghijklmnop")
	_, err := handlePreparation(runtimeContext(t), input, "prepare", t.TempDir(), nil, func(ctx context.Context) error {
		local, cancel := context.WithTimeoutCause(ctx, time.Millisecond, cloudstage.ErrLocalExecutionCeiling)
		defer cancel()
		<-local.Done()
		return context.Cause(local)
	}, func(string) cloudstage.Host { t.Fatal("failed local ceiling created host"); return cloudstage.Host{} })
	var response messages.InvokeResponse_Error
	if !errors.As(err, &response) || response.Type != "PreparationFailed" {
		t.Fatalf("local safety cap claimed original hour: %v", err)
	}
}

// This store blocks the first timing tail until the original work reserve
// expires, while retaining telemetry’s own bounded detached write context.
type permissionTimingTailStore struct {
	*memoryStore
	work    context.Context
	crossed bool
}

func (s *permissionTimingTailStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if s.work != nil && !s.crossed && strings.Contains(key, "/preparation/timing/") {
		<-s.work.Done()
		s.crossed = true
	}
	return s.memoryStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}
func TestPreparationPermissionBeforeTimingTailRetainsPrimaryFailure(t *testing.T) {
	store := &permissionTimingTailStore{memoryStore: &memoryStore{objects: map[string][]byte{}}}
	input := inputFor("abcdefghijklmnop")
	input.ExecutionStartedAt = time.Now().Add(-time.Hour + 6*time.Second)
	liveAtFailure := false
	out, err := handlePreparation(runtimeContext(t), input, "prepare", t.TempDir(), store, func(ctx context.Context) error { return ctx.Err() }, func(root string) cloudstage.Host {
		return cloudstage.Host{PrepareRoot: root, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
			liveAtFailure = ctx.Err() == nil
			store.work = ctx
			return "", failure.New("independent token permission failure")
		}}
	})
	var response messages.InvokeResponse_Error
	if !liveAtFailure || !store.crossed || !errors.As(err, &response) || response.Type != "PreparationFailed" || !strings.Contains(response.Message, "independent token permission failure") || out.Classification == "timed_out" || out.Phase != "acquire_github_credentials" {
		t.Fatalf("timing tail replaced primary permission failure: live=%t crossed=%t out=%+v err=%v", liveAtFailure, store.crossed, out, err)
	}
}
