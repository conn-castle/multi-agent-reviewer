package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestBackupStepWaitsForChildrenWithoutReplacingCopy(t *testing.T) {
	for _, kind := range []string{"s3", "efs"} {
		for _, children := range []map[string]int64{
			{"RUNNING": 1}, {"CREATED": 1}, {"PENDING": 1}, {"ABORTING": 1},
			{"UNKNOWN": 1}, {"COMPLETED": 1}, nil,
		} {
			t.Run(kind+"/"+fingerprint(children)[:8], func(t *testing.T) {
				b, m, n := encryptedBackupFixture(t, kind)
				completeOtherBackupCoverage(&m)
				n.job.NumberOfChildJobs = aws.Int64(2)
				n.job.ChildJobsInState = children
				original := m.Resources[0]
				done, err := b.Step(context.Background(), &m, 0)
				if done || err != nil || m.Resources[0].Status != "COPYING" || m.Usable() == nil {
					t.Fatalf("pending children were failed or accepted: done=%v err=%v receipt=%+v", done, err, m.Resources[0])
				}
				m.retryComponents(2)
				if len(m.Resources) != 4 || m.Resources[0].Job != original.Job || m.Resources[0].Superseded || n.start != nil {
					t.Fatal("pending child proof caused a replacement backup")
				}
				n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
				done, err = b.Step(context.Background(), &m, 0)
				if !done || err != nil || m.Usable() != nil || n.pointRead == nil || n.start != nil || !m.Hold {
					t.Fatalf("same exact encrypted copy did not become usable: done=%v err=%v manifest=%+v", done, err, m)
				}
			})
		}
	}
}

func TestBackupStepTerminalChildFailureWinsOverPendingChildren(t *testing.T) {
	for _, state := range []string{"FAILED", "ABORTED", "EXPIRED", "PARTIAL"} {
		t.Run(state, func(t *testing.T) {
			b, m, n := encryptedBackupFixture(t, "s3")
			n.job.NumberOfChildJobs = aws.Int64(2)
			n.job.ChildJobsInState = map[string]int64{"RUNNING": 1, state: 1}
			done, err := b.Step(context.Background(), &m, 0)
			if done || !errors.Is(err, errUnusableBackup) || m.Resources[0].Status != "INCOMPLETE" || n.start != nil || !m.Hold {
				t.Fatalf("terminal failure was hidden: done=%v err=%v receipt=%+v", done, err, m.Resources[0])
			}
			a := &AWS{Store: Store{API: emptyBackupReconciliationStore{}}, Backups: b}
			o := &Operation{Source: Binding{Account: m.Account, Region: m.Region}, Backup: &m, Hold: true, Cancel: true}
			if done, err = a.Reconcile(context.Background(), o); done || err != nil {
				t.Fatalf("cancellation ignored running sibling: done=%v err=%v", done, err)
			}
			n.job.ChildJobsInState = map[string]int64{"COMPLETED": 1, state: 1}
			if done, err = a.Reconcile(context.Background(), o); !done || err != nil || !m.Hold {
				t.Fatalf("terminal children did not reconcile safely: done=%v err=%v", done, err)
			}
		})
	}
}

func TestSummaryInstalledVersionMatchesMaintenanceHold(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	if err := store.Record(ctx, "availability", availability{Checked: time.Now().Unix()}, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		phase string
		hold  bool
	}{
		{"prepare", false}, {"prepare_failed", false}, {"drain", true}, {"backup", true}, {"backup_failed", true},
		{"plan", true}, {"plan_failed", true}, {"apply", true}, {"apply_failed", true}, {"verify", true}, {"checks_failed", true},
		{"complete", false}, {"canceled", false},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			before, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			next := before
			next.Operation = &Operation{ID: strings.Repeat("e", 64), Phase: tc.phase, Hold: tc.hold, Target: fixtureCandidate()}
			if err = store.Save(ctx, before, next); err != nil {
				t.Fatal(err)
			}
			summary, err := (&AWS{Store: store}).Summary(ctx)
			want := before.Binding.Version
			if tc.hold {
				want += " (last verified)"
			}
			if err != nil || summary.Installed != want {
				t.Fatalf("summary=%+v err=%v want=%q", summary, err, want)
			}
		})
	}
}

func TestPreparationSourceCheckImmediatelyPrecedesMaintenanceHandoff(t *testing.T) {
	f := newPreparationReviewFixture(t)
	ctx := context.Background()
	initial, err := f.store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	f.w.Controller.CheckSource = func(ctx context.Context, b Binding) error {
		checks++
		current, err := f.store.Read(ctx)
		if err != nil {
			return err
		}
		if current.Operation.Phase != "prepare" || current.Operation.Hold || current.AdmissionOpen != initial.AdmissionOpen || current.WritersOpen != initial.WritersOpen || current.AdmissionEpoch != initial.AdmissionEpoch {
			t.Fatal("source check occurred after maintenance handoff")
		}
		return f.a.CheckSource(ctx, b)
	}
	final := f.until("drain", 15)
	if checks != 1 || final.AdmissionOpen || !final.WritersOpen || !final.Operation.Hold || final.AdmissionEpoch != initial.AdmissionEpoch+1 || final.Operation.Target.Worker.Key == "" {
		t.Fatalf("handoff checks=%d state=%+v", checks, final)
	}
	for _, target := range append([]string{"trusted", "codex", "claude", "antigravity", "grok", "muse", "webhook", "review-status", "management"}, "verify") {
		key := "prepare-" + target + "/1/1"
		if final.Operation.Native["build-status/"+key] != "SUCCEEDED" {
			t.Fatalf("handoff lacks %s verification", target)
		}
	}
}
