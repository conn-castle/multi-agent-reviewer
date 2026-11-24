package logbudget

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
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
		Normalize: findings.DefaultTimeout, NormalizeFailed: findings.DefaultTimeout,
		Consolidate: findings.DefaultTimeout, ConsolidateFailed: findings.DefaultTimeout, PublishStage: publish.DefaultTimeout,
	}
	for unit, a := range allocations {
		if a.Target <= 0 || a.Observed > a.Target {
			t.Errorf("invalid allocation for %s: %+v", unit, a)
		}
	}
	for _, workload := range Workloads(reviewers) {
		t.Run(workload.Name, func(t *testing.T) {
			// CDK bounds are 15m preparation, 45m review/extraction/grouping,
			// 5m publication and 60m for the whole execution. The Go work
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
			var observed, target, calls int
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
				observed += n * a.Observed
				if a.Lambda {
					calls += n
				}
				contributors = append(contributors, contributor{fmt.Sprintf("%s (%d)", unit, n), n * a.Target})
			}
			platform := calls * PlatformBytes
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
			t.Logf("%s wall, %s task time: %d observed application bytes, %d allocated, %d with the unconfirmed platform reserve (%d invocations). Largest allocations: %s",
				workload.Elapsed, taskTime, observed, target, observed+platform, calls, strings.Join(largest, ", "))
			if workload.Name == "normal" && target > ApplicationTarget {
				t.Fatalf("healthy-review application allocations exceed the target by %d bytes", target-ApplicationTarget)
			}
		})
	}
}

func TestHealthyReviewApplicationBudget(t *testing.T) {
	for _, reviewers := range []int{1, 4} {
		t.Run(fmt.Sprint(reviewers), func(t *testing.T) {
			var observed, target, invocations int
			for unit, count := range Workloads(reviewers)[0].Counts() {
				allocation := Allowance(unit)
				observed += count * allocation.Observed
				target += count * allocation.Target
				if allocation.Lambda {
					invocations += count
				}
			}
			t.Logf("%d observed application bytes including stage stdout and event reserve, %d allocated, %d Lambda invocations", observed, target, invocations)
			if target > ApplicationTarget || observed > target {
				t.Fatalf("healthy review exceeds application budget %d", ApplicationTarget)
			}
		})
	}
}
