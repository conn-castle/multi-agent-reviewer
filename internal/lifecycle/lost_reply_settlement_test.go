package lifecycle

import (
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func TestBoundedLostReplySettlementAllowsPauseAfterVisibilityWindow(t *testing.T) {
	token := strings.Repeat("5", 64)

	t.Run("workflow recent lost reply stays an error", func(t *testing.T) {
		for _, state := range []string{"pending", "uncertain"} {
			t.Run(state, func(t *testing.T) {
				r := newCloseRig(t)
				execution := executionNamed("recent-lost-" + state)
				w := maintenance.Writer{
					ID:          maintenance.ExecutionWriterID(execution),
					Kind:        "sfn",
					Native:      execution,
					Request:     `{"name":"x"}`,
					LaunchState: state,
					Started:     time.Now().Add(-time.Minute).Unix(),
				}
				if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
					t.Fatal(e)
				}
				done, _, e := r.a.Drain(r.ctx)
				if done || e == nil || !strings.Contains(SafeDiagnostic(e), "reply to its launch was lost") || !r.open(t, w.ID) {
					t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
				}
			})
		}
	})

	t.Run("workflow past visibility window stops orphaned ECS tasks then finishes", func(t *testing.T) {
		for _, state := range []string{"pending", "uncertain"} {
			t.Run(state, func(t *testing.T) {
				r := newCloseRig(t)
				execution := executionNamed("old-lost-" + state)
				w := maintenance.Writer{
					ID:          maintenance.ExecutionWriterID(execution),
					Kind:        "sfn",
					Native:      execution,
					Request:     `{"name":"x"}`,
					LaunchState: state,
					Started:     time.Now().Add(-launchVisibility - time.Minute).Unix(),
				}
				if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
					t.Fatal(e)
				}
				orphan := taskNamed("orphan-" + state)
				r.fake.task(orphan, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})

				done, _, e := r.a.Drain(r.ctx)
				if e != nil || done || !r.open(t, w.ID) || len(r.fake.stops) != 1 || r.fake.stops[0] != orphan {
					t.Fatalf("first Drain=%v,%v; open=%v stops=%v", done, e, r.open(t, w.ID), r.fake.stops)
				}

				r.fake.mu.Lock()
				r.fake.tasks[orphan].last = "STOPPED"
				r.fake.mu.Unlock()

				done, _, e = r.a.Drain(r.ctx)
				if e != nil || !done || r.open(t, w.ID) {
					t.Fatalf("second Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
				}
				row := readWriter(t, r.store, w.ID)
				if row["launch_state"] != "finished" {
					t.Fatalf("archived row state=%q, want finished", row["launch_state"])
				}
			})
		}
	})

	t.Run("task recent lost reply stays an error, past visibility finishes", func(t *testing.T) {
		for _, state := range []string{"pending", "uncertain"} {
			t.Run(state+"/recent", func(t *testing.T) {
				r := newCloseRig(t)
				w := maintenance.Writer{
					ID:          "ecs-auth",
					Kind:        "ecs-request",
					Native:      reviewClusterName,
					Token:       token,
					Definition:  authDefinition,
					Request:     `{"clientToken":"x"}`,
					LaunchState: state,
					Started:     time.Now().Add(-time.Minute).Unix(),
				}
				if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
					t.Fatal(e)
				}
				done, _, e := r.a.Drain(r.ctx)
				if done || e == nil || !strings.Contains(SafeDiagnostic(e), "ECS shows no task launched") || !r.open(t, w.ID) {
					t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
				}
			})
			t.Run(state+"/past_visibility", func(t *testing.T) {
				r := newCloseRig(t)
				w := maintenance.Writer{
					ID:          "ecs-auth",
					Kind:        "ecs-request",
					Native:      reviewClusterName,
					Token:       token,
					Definition:  authDefinition,
					Request:     `{"clientToken":"x"}`,
					LaunchState: state,
					Started:     time.Now().Add(-launchVisibility - time.Minute).Unix(),
				}
				if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
					t.Fatal(e)
				}
				done, _, e := r.a.Drain(r.ctx)
				if e != nil || !done || r.open(t, w.ID) {
					t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
				}
				row := readWriter(t, r.store, w.ID)
				if row["launch_state"] != "finished" {
					t.Fatalf("archived row state=%q, want finished", row["launch_state"])
				}
			})
		}
	})
}
