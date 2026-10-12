package main

import (
	"bytes"
	"context"

	"errors"
	"io"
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
			if err == nil || store.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, store.writes)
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
					input.StageStartedAt = time.Now().Add(time.Minute)
				}
			case "stage", "stage_future_execution":
				input.StageStartedAt = time.Now().Add(-900*time.Second + 5*time.Second + 200*time.Millisecond)
				if bound == "stage_future_execution" {
					input.ExecutionStartedAt = time.Now().Add(time.Minute)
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
			input.ExecutionStartedAt = before.Add(time.Minute)
			input.StageStartedAt = before.Add(time.Minute)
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
				if !captured || hour.Before(hourEnd) || hour.After(hourEnd.Add(elapsed)) {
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
	input.ExecutionStartedAt = time.Now().Add(time.Minute)
	input.StageStartedAt = time.Now().Add(time.Minute)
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
