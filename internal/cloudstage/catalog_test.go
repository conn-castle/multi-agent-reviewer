package cloudstage

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type catalogFixtureStore struct {
	current     modelcatalog.Catalog
	connection  string
	completions int
	reason      string
	result      *modelcatalog.Choices
	completeErr error
}

func (s *catalogFixtureStore) Load(context.Context, string) (modelcatalog.Catalog, error) {
	return s.current, nil
}
func (s *catalogFixtureStore) Connection(context.Context, string) (string, error) {
	return s.connection, nil
}
func (s *catalogFixtureStore) Begin(context.Context, modelcatalog.Job, string, *maintenance.ExecutionFence) (modelcatalog.Catalog, bool, error) {
	panic("worker must not allocate a claim")
}
func (s *catalogFixtureStore) Complete(ctx context.Context, _ modelcatalog.Job, c *modelcatalog.Choices, reason string, _ time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.completions++
	s.reason = reason
	s.result = c
	return s.completeErr
}
func TestCatalogWorkerChecksClaimAndConnectionBeforeCredentials(t *testing.T) {
	for _, scenario := range []string{"stale claim", "reconnected", "reconnected with retirement failure", "success", "failed discovery", "canceled", "completion conflict", "completion failed"} {
		t.Run(scenario, func(t *testing.T) {
			var logs bytes.Buffer
			if strings.HasPrefix(scenario, "reconnected") {
				t.Setenv("MAR_LOG_LEVEL", "DEBUG")
			} else {
				t.Setenv("MAR_LOG_LEVEL", "INFO")
			}
			old := slog.Default()
			logctx.Start(&logs, "catalog", logctx.TaskARN, logbudget.TaskARN)
			t.Cleanup(func() { slog.SetDefault(old) })
			job := modelcatalog.Job{Provider: "codex", ID: strings.Repeat("a", 32), Image: "sha256:" + strings.Repeat("b", 64), Connection: modelcatalog.ConnectionHash("original"), Started: time.Now().Unix(), Expires: time.Now().Add(modelcatalog.RefreshWindow).Unix()}
			store := &catalogFixtureStore{current: modelcatalog.Catalog{Pending: &job}, connection: "original"}
			if scenario == "stale claim" {
				store.current.Pending = nil
			}
			if strings.HasPrefix(scenario, "reconnected") {
				store.connection = "replacement"
			}
			if scenario == "completion conflict" {
				store.completeErr = modelcatalog.ErrConflict
			}
			if scenario == "completion failed" || scenario == "reconnected with retirement failure" {
				store.completeErr = errors.New("storage unavailable")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			_, err := refreshCatalog(ctx, job, store, func(ctx context.Context) (modelcatalog.Choices, error) {
				calls++
				deadline, ok := ctx.Deadline()
				if !ok || deadline.Unix() != job.Expires {
					t.Fatal("claim deadline not honored")
				}
				if scenario == "failed discovery" {
					return modelcatalog.Choices{}, errors.New("native unavailable")
				}
				if scenario == "canceled" {
					cancel()
				}
				return modelcatalog.Choices{Models: []string{"gpt-6.1-sol"}, Efforts: []string{"low"}}, nil
			})
			switch scenario {
			case "stale claim":
				if err != nil || calls != 0 || store.completions != 0 {
					t.Fatal(calls, store.completions, err)
				}
			case "reconnected", "reconnected with retirement failure":
				if err == nil || calls != 0 || store.completions != 1 || store.result != nil || store.reason != "discovery_failed" {
					t.Fatal(calls, store.completions, err)
				}
				var discovery, failures []map[string]any
				for _, record := range logctxtest.Lines(t, logs.Bytes()) {
					if record["msg"] == "model_catalog_discovery_failed" {
						discovery = append(discovery, record)
					}
					if record["level"] == "ERROR" {
						failures = append(failures, record)
					}
				}
				if len(discovery) != 1 {
					t.Fatalf("discovery records = %v", discovery)
				}
				// A failed retirement is one Error, not also a commit failure.
				if scenario == "reconnected with retirement failure" && len(failures) != 1 {
					t.Fatalf("retirement failure Errors = %v", failures)
				}
				record := discovery[0]
				if scenario == "reconnected" {
					if record["level"] != "DEBUG" || record["reason"] != "connection_changed" {
						t.Fatalf("obsolete job = %v", record)
					}
				} else if !errors.Is(err, store.completeErr) || record["level"] != "ERROR" || record["operation"] != "retire_obsolete_refresh" {
					t.Fatalf("retirement failure = %v, %v", err, record)
				}
			case "completion conflict":
				if err != nil || calls != 1 || store.completions != 1 {
					t.Fatal(calls, store.completions, err)
				}
			case "completion failed":
				if !errors.Is(err, store.completeErr) || calls != 1 || store.completions != 1 {
					t.Fatal(calls, store.completions, err)
				}
				var failures []map[string]any
				for _, record := range logctxtest.Lines(t, logs.Bytes()) {
					if record["level"] == "ERROR" {
						failures = append(failures, record)
					}
				}
				if len(failures) != 1 || failures[0]["msg"] != "model_catalog_commit_failed" || failures[0]["operation"] != "commit_catalog_result" ||
					failures[0]["discovered"] != true || failures[0]["task_arn"] != logbudget.TaskARN {
					t.Fatalf("commit failure records = %v", failures)
				}
			case "success":
				if err != nil || calls != 1 || store.completions != 1 || store.result == nil {
					t.Fatal(calls, store.completions, err)
				}
			default:
				if err == nil || calls != 1 || store.completions != 1 || store.result != nil || store.reason != "discovery_failed" {
					t.Fatal(calls, store.completions, err)
				}
			}
			if scenario == "success" {
				logbudgettest.Shared(t, "catalog worker refresh per provider", 5, 0, logs.Bytes())
			}
		})
	}
}

func TestCatalogJobExpiryStopsDiscoveryProcess(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "catalog"))
	defer slog.SetDefault(old)
	job := modelcatalog.Job{Provider: "codex", Connection: modelcatalog.ConnectionHash("original"), Expires: time.Now().Add(2 * time.Second).Unix()}
	store := &catalogFixtureStore{current: modelcatalog.Catalog{Pending: &job}, connection: "original"}
	var native reviewer.ProcessResult
	_, err := refreshCatalog(context.Background(), job, store, func(ctx context.Context) (modelcatalog.Choices, error) {
		var err error
		native, err = (reviewer.NativeRunner{}).Run(ctx, reviewer.ProcessSpec{
			Path: "/bin/sh", Args: []string{"-c", `trap 'exit 42' TERM; while :; do sleep 1; done`},
		})
		return modelcatalog.Choices{}, err
	})
	if !errors.Is(err, context.DeadlineExceeded) || store.completions != 1 || store.reason != "discovery_failed" ||
		store.result != nil || native.ExitCode != 42 {
		t.Fatalf("deadline outcome changed: err=%v native exit=%d store=%+v", err, native.ExitCode, store)
	}
	var stops []map[string]any
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "stop_requested" {
			stops = append(stops, line)
		}
	}
	if len(stops) != 1 || stops[0]["reason"] != "job_expired" || stops[0]["target"] != "native_process" ||
		stops[0]["level"] != "WARN" || stops[0]["output_saved"] != nil {
		t.Fatalf("catalog stop diagnostics: %v", stops)
	}
}
