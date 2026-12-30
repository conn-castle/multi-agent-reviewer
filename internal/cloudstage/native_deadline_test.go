package cloudstage

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func stageRaw(t *testing.T, req any) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type runnerFunc func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error)

func (f runnerFunc) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	return f(ctx, spec)
}

func endedWork(records []map[string]any) []any {
	var deadlines []any
	for _, record := range records {
		if record["msg"] == "stage_deadline_ended_work" {
			deadlines = append(deadlines, record["deadline"])
		}
	}
	return deadlines
}

// A stage that reaches its agent boundary inside the reserve records one
// timeout outcome with the reserve's stop reason and starts no agent. Its
// stage context is live, so no stage deadline is logged as ending work.
func TestStagesInsideReserveRecordOneNativeDeadlineOutcome(t *testing.T) {
	want := Outcome{Status: StatusRecorded, Classification: "timed_out", Phase: "native_work", Message: "the provider did not finish within the time allowed"}
	passed := func() context.Context { return WithNativeDeadline(context.Background(), time.Now().Add(-time.Second)) }
	for _, kind := range []struct {
		name       string
		completion string
		run        func(t *testing.T) Outcome
	}{
		{"Review", "review_completion", func(t *testing.T) Outcome {
			_, raw, host := hostedReviewRun(t, runnerFunc(func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				t.Error("native review started inside the reserve")
				return reviewer.ProcessResult{}, nil
			}))
			out, err := Review(passed(), raw, host)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}},
		{"Normalize", "normalize_completion", func(t *testing.T) Outcome {
			store, providers := fixtureRun(t, "codex")
			reviewBranch(t, store, providers[0], "")
			useTaskWorkRoot(t)
			req := normalizeRequest(providers[0])
			req.Fixture = false
			out, err := Normalize(passed(), stageRaw(t, req), Host{Store: store, Schemas: repoSchemas})
			if err != nil {
				t.Fatal(err)
			}
			if m, ok := normalizationManifest(t, store, "codex"); !ok || m.ExecutionEvidence != nil {
				t.Fatalf("Normalize started an agent: %+v", m)
			}
			return out
		}},
		{"Consolidate", "consolidate_completion", func(t *testing.T) Outcome {
			store, providers := fixtureRun(t, "codex")
			reviewBranch(t, store, providers[0], "")
			if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Classification != "success" {
				t.Fatalf("Normalize: %+v, %v", out, err)
			}
			useTaskWorkRoot(t)
			req := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Agent: "codex"}
			out, err := Consolidate(passed(), stageRaw(t, req), Host{Store: store, Schemas: repoSchemas})
			if err != nil {
				t.Fatal(err)
			}
			if result := storedConsolidate(t, store); result.Capture != nil {
				t.Fatal("Consolidate started a model call after the reserve began")
			}
			return out
		}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			records := logctxtest.Capture(t, "cloudstage")
			out := kind.run(t)
			if got := (Outcome{Status: out.Status, Classification: out.Classification, Phase: out.Phase, Message: out.Message}); got != want {
				t.Fatalf("outcome = %+v, want %+v", out, want)
			}
			all := logctxtest.Lines(t, records.Bytes())
			// Review records the stop reason; normalization and consolidation record
			// the phase, which only the cutoff produces.
			completion := logctxtest.OnlyRecord(t, records.Bytes(), kind.completion)
			if completion["phase"] != "native_work" || kind.name == "Review" && completion["reason"] != "deadline_reserve" {
				t.Fatalf("completion record = %v, want phase native_work and, for review, reason deadline_reserve", completion)
			}
			if got := endedWork(all); len(got) != 0 {
				t.Fatalf("stage_deadline_ended_work = %v, want none", got)
			}
		})
	}
}

// hostedReview is what a hosted review leaves behind: its outcome, stored
// manifest, completion record, ended-work lines, and the stop reason its
// native process sees when its bound ends it (the reason the native runner
// logs in stop_requested).
type hostedReview struct {
	Outcome    Outcome
	Manifest   []byte
	Completion map[string]any
	Ended      []any
	Reason     string
}

// hostedReviews runs hosted reviews of one verified snapshot. Each review's
// native process runs until its bound ends it, under the stage context bound
// returns, on a fake clock so bounds fire at exact, repeatable times.
func hostedReviews(t *testing.T) func(bound func(context.Context) context.Context) hostedReview {
	t.Helper()
	base, raw, host := hostedReviewRun(t, nil)
	snapshot := map[string][]byte{}
	for key, body := range base.Objects {
		snapshot[key] = body
	}
	configure := host.ReviewerConfig
	return func(bound func(context.Context) context.Context) hostedReview {
		t.Helper()
		var r hostedReview
		store := newMemStore()
		for key, body := range snapshot {
			store.Objects[key] = body
		}
		useTaskWorkRoot(t)
		restoreWritable(t, taskWorkRoot)
		run := host
		run.Store = store
		run.ReviewerConfig = func(provider string) (reviewer.Config, error) {
			cfg, err := configure(provider)
			cfg.Runtime = t.TempDir()
			cfg.Runner = runnerFunc(func(ctx context.Context, _ reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				<-ctx.Done()
				r.Reason = logctx.StopReason(ctx)
				// NativeRunner's result when its context ends.
				return reviewer.ProcessResult{}, ctx.Err()
			})
			return cfg, err
		}
		records := logctxtest.Capture(t, "cloudstage")
		synctest.Test(t, func(t *testing.T) {
			out, err := Review(bound(context.Background()), raw, run)
			if err != nil {
				t.Fatal(err)
			}
			r.Outcome = out
		})
		r.Manifest, _ = json.Marshal(storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001").Manifest)
		all := logctxtest.Lines(t, records.Bytes())
		r.Completion = logctxtest.OnlyRecord(t, records.Bytes(), "review_completion")
		r.Ended = endedWork(all)
		return r
	}
}

// nativeTimeout bounds work as main's native timeout does. Its timer fires
// inside the fake-clock test, so the cancel function is not needed.
func nativeTimeout(after time.Duration) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		bounded, cancel := context.WithTimeout(ctx, after)
		_ = cancel
		return logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
	}
}

// A native timeout that comes before the cutoff binds exactly as without one.
func TestNativeTimeoutBeforeCutoffIsUnchanged(t *testing.T) {
	reviewUnder := hostedReviews(t)
	timeout := reviewUnder(nativeTimeout(time.Minute))
	both := reviewUnder(func(ctx context.Context) context.Context {
		return nativeTimeout(time.Minute)(WithNativeDeadline(ctx, time.Now().Add(2*time.Minute)))
	})
	if !reflect.DeepEqual(timeout, both) || both.Reason != "native_timeout" {
		t.Fatalf("a later cutoff changed the native timeout:\nwithout cutoff: %+v\nwith cutoff:    %+v", timeout, both)
	}
}

// Fixture normalization and consolidation run no agent, so the cutoff does not bound
// them: inside the reserve they complete as they do without it.
func TestFixtureWorkInsideReserveCompletes(t *testing.T) {
	passed := WithNativeDeadline(context.Background(), time.Now().Add(-time.Second))
	store, providers := fixtureRun(t, "codex")
	reviewBranch(t, store, providers[0], "")
	if out, err := Normalize(passed, stageRaw(t, normalizeRequest(providers[0])), Host{Store: store, Schemas: repoSchemas}); err != nil || out.Classification != "success" {
		t.Fatalf("fixture Normalize inside the reserve: %+v, %v", out, err)
	}
	req := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true}
	if out, err := Consolidate(passed, stageRaw(t, req), Host{Store: store, Schemas: repoSchemas}); err != nil || out.Classification != "success" {
		t.Fatalf("fixture combining inside the reserve: %+v, %v", out, err)
	}
}
