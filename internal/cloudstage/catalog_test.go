package cloudstage

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"strings"
	"testing"
	"time"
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
func (s *catalogFixtureStore) Begin(context.Context, modelcatalog.Job, string) (modelcatalog.Catalog, bool, error) {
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
	for _, scenario := range []string{"stale claim", "reconnected", "success", "failed discovery", "canceled", "completion conflict", "completion failed"} {
		t.Run(scenario, func(t *testing.T) {
			job := modelcatalog.Job{Provider: "codex", ID: strings.Repeat("a", 32), Image: "sha256:" + strings.Repeat("b", 64), Connection: modelcatalog.ConnectionHash("original"), Started: time.Now().Unix(), Expires: time.Now().Add(modelcatalog.RefreshWindow).Unix()}
			store := &catalogFixtureStore{current: modelcatalog.Catalog{Pending: &job}, connection: "original"}
			if scenario == "stale claim" {
				store.current.Pending = nil
			}
			if scenario == "reconnected" {
				store.connection = "replacement"
			}
			if scenario == "completion conflict" {
				store.completeErr = modelcatalog.ErrConflict
			}
			if scenario == "completion failed" {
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
			case "reconnected":
				if err == nil || calls != 0 || store.completions != 1 || store.result != nil {
					t.Fatal(calls, store.completions, err)
				}
			case "completion conflict":
				if err != nil || calls != 1 || store.completions != 1 {
					t.Fatal(calls, store.completions, err)
				}
			case "completion failed":
				if !errors.Is(err, store.completeErr) || calls != 1 || store.completions != 1 {
					t.Fatal(calls, store.completions, err)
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
		})
	}
}
