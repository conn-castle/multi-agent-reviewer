package logbudget

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestReviewLogBudget(t *testing.T) {
	reviewers := reviewsettings.Defaults().EnabledReviewers()
	if reviewers != 4 {
		t.Fatalf("qualification specifies four default reviewers, got %d", reviewers)
	}

	workLimit := map[Unit]time.Duration{
		PrepareTask: PreparationLimit, Review: reviewer.DefaultTimeout,
		Extract: normalize.DefaultTimeout, ExtractFailed: normalize.DefaultTimeout,
		Group: normalize.DefaultTimeout, GroupFailed: normalize.DefaultTimeout, FinalizeStage: finalize.DefaultTimeout,
	}
	for unit, a := range allocations {
		if unit == Recorder {
			if a != (Allocation{}) {
				t.Errorf("successful recorder deliveries must budget zero log bytes: %+v", a)
			}
			continue
		}
		if a.Target <= 0 || (a.Reason != "") != (a.Observed > a.Target) || a.Observed > 0 && a.Observed <= a.Target {
			t.Errorf("invalid allocation for %s: %+v", unit, a)
		}
	}
	for _, workload := range Workloads(reviewers) {
		t.Run(workload.Name, func(t *testing.T) {
			// CDK bounds are 15m preparation, 45m review/extraction/grouping,
			// 5m finalization and 60m for the whole execution. The Go work
			// limits below are tighter; allow remaining wall time for orchestration.
			var taskTime, lastTaskEnd time.Duration
			for _, task := range workload.Tasks {
				if task.Duration <= 0 || task.Duration > workLimit[task.Stage] ||
					task.Start < 0 || task.End() > workload.Elapsed || task.Count <= 0 {
					t.Fatalf("invalid %s group on %s clock: %+v", task.Stage, workload.Elapsed, task)
				}
				if task.Stage != PrepareTask && task.Start < workload.PreparationEnd {
					t.Fatalf("%s starts before preparation finishes", task.Stage)
				}
				taskTime += time.Duration(task.Count) * task.Duration
				lastTaskEnd = max(lastTaskEnd, task.End())
			}
			if workload.Elapsed > time.Hour || workload.PreparationEnd > PreparationLimit+time.Minute {
				t.Fatalf("invalid execution/preparation window %s/%s", workload.Elapsed, workload.PreparationEnd)
			}
			if workload.Elapsed == time.Hour && lastTaskEnd != time.Hour {
				t.Fatalf("full-hour workload finished at %s", lastTaskEnd)
			}
			// These cases assume one retry per affected dependency operation,
			// below the real retry.Do limit. They cover scenarios, not retry maxima.
			if retry.Attempts < 2 || manifests.MaxLaunchAttempt < 1 {
				t.Fatal("configured retries cannot run the retry case")
			}

			counts := workload.Counts()
			var total, target, calls int
			type contributor struct {
				name  string
				bytes int
			}
			var contributors []contributor
			for unit, n := range counts {
				a := Allowance(unit)
				if n < 0 {
					t.Fatalf("%s has negative count %d", unit, n)
				}
				target += n * a.Target
				total += n * a.Cap()
				if a.Lambda {
					calls += n
				}
				contributors = append(contributors, contributor{fmt.Sprintf("%s (%d)", unit, n), n * a.Cap()})
			}
			platform := calls * PlatformBytes
			total += platform
			target += platform
			contributors = append(contributors, contributor{fmt.Sprintf("unconfirmed Lambda reserve (%d)", calls), platform})
			slices.SortFunc(contributors, func(a, b contributor) int {
				if a.bytes == b.bytes {
					return strings.Compare(a.name, b.name)
				}
				return b.bytes - a.bytes
			})
			var largest []string
			for _, c := range contributors[:min(5, len(contributors))] {
				largest = append(largest, fmt.Sprintf("%s: %d", c.name, c.bytes))
			}
			t.Logf("%s wall, %s task time, %d heartbeats: %d bytes at current caps (%+d vs limit %d), %d at target allocations. Largest contributors: %s",
				workload.Elapsed, taskTime, counts[Heartbeat], total, total-Limit, Limit, target, strings.Join(largest, ", "))
			recorder := counts[RecorderError] * (PlatformBytes + Allowance(RecorderError).Target)
			t.Logf("existing allocations: %d bytes. Recorder adds %d bytes (%d successful deliveries, %d failures)", target-recorder, recorder, counts[Recorder], counts[RecorderError])
			if target > Limit {
				t.Fatalf("target allocations exceed the limit by %d bytes", target-Limit)
			}
			if total > Limit {
				t.Logf("interim overage: %d bytes above the limit with retained diagnostics. The installation cost gate is unproven", total-Limit)
			}
		})
	}
}
