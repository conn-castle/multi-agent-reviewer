package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestWorkflowHandlerMetadataMatrix(t *testing.T) {
	for _, mode := range []string{"", "extraction", "admission", "reconcile-launch"} {
		for _, tc := range []struct{ name, field, value, want string }{
			{"expired_stage", "stage_started_at", fmt.Sprintf("%q", time.Now().Add(-2*time.Minute).Format(time.RFC3339Nano)), "StageBudget.timed_out"},
			{"invalid_stage", "stage_started_at", `"invalid"`, "StageBudget.invalid_request"},
			{"expired_hour", "execution_deadline", fmt.Sprintf("%q", time.Now().Add(-time.Minute).Format(time.RFC3339Nano)), cloudstage.ExecutionDeadlineFailure},
			{"excess_hour", "execution_deadline", fmt.Sprintf("%q", time.Now().Add(time.Hour+6*time.Second).Format(time.RFC3339Nano)), "ReportFailed.invalid_request"},
			{"absurd_hour", "execution_deadline", `"3000-01-01T00:00:00Z"`, "ReportFailed.invalid_request"},
			{"invalid_hour", "execution_deadline", `"invalid"`, "ReportFailed.invalid_request"},
			{"numeric_hour", "execution_deadline", `17`, "ReportFailed.invalid_request"},
		} {
			if tc.name == "numeric_hour" && (mode == "" || mode == "extraction") {
				continue
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				captureLogs(t)
				h, err := testOperationHandler(mode, env(githubEnv), awsClients{}) // nil dependencies prove rejection before effects
				if err != nil {
					t.Fatal(err)
				}
				fields := map[string]json.RawMessage{"stage_started_at": json.RawMessage(fmt.Sprintf("%q", time.Now().Add(-time.Second).Format(time.RFC3339Nano)))}
				fields[tc.field] = json.RawMessage(tc.value)
				raw, _ := json.Marshal(fields)
				want := tc.want
				switch handler := h.(type) {
				case func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error):
					if want == "ReportFailed.invalid_request" {
						want = "AdmissionFailed.invalid_request"
					}
					_, err = handler(context.Background(), raw)
				case func(context.Context, json.RawMessage) (launchreconcile.Result, error):
					if want == "ReportFailed.invalid_request" {
						want = "ReconciliationFailed.invalid_request"
					}
					_, err = handler(context.Background(), raw)
				case func(context.Context, reviewstatus.Event) (reviewstatus.Result, error):
					var event reviewstatus.Event
					if err := json.Unmarshal(raw, &event); err != nil {
						t.Fatal(err)
					}
					if mode == "extraction" {
						event.Normalization = &reviewstatus.NormalizationReport{}
					}
					_, err = handler(context.Background(), event)
				}
				if got := invokeError(t, err).Type; got != want {
					t.Fatalf("error=%s want=%s", got, want)
				}
			})
		}
	}
}

func TestReportBudgetMatrix(t *testing.T) {
	for _, kind := range []string{"stage", "hour", "runtime", "boundary_skew", "future_stage_ms", "future_stage_hour", "future_stage_day", "terminal"} {
		t.Run(kind, func(t *testing.T) {
			captureLogs(t)
			before := time.Now()
			event := reviewstatus.Event{}
			want := before.Add(90*time.Second - reportReserve)
			ctx := context.Background()
			switch kind {
			case "stage", "hour":
				entered := before.Add(-20 * time.Second)
				event.StageStartedAt = entered.Format(time.RFC3339Nano)
				want = entered.Add(90*time.Second - reportReserve)
				if kind == "hour" {
					event.ExecutionDeadline = before.Add(30 * time.Second).Format(time.RFC3339Nano)
					want = before.Add(30*time.Second - reportReserve)
				} else {
					event.ExecutionDeadline = before.Add(80 * time.Second).Format(time.RFC3339Nano)
				}
			case "runtime":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, before.Add(60*time.Second))
				defer cancel()
				want = before.Add(60*time.Second - reportReserve)
			case "boundary_skew":
				event.ExecutionDeadline = before.Add(time.Hour + 5*time.Second).Format(time.RFC3339Nano)
			case "future_stage_ms", "future_stage_hour", "future_stage_day":
				event.StageStartedAt = before.Add(map[string]time.Duration{"future_stage_ms": time.Millisecond, "future_stage_hour": time.Hour, "future_stage_day": 24 * time.Hour}[kind]).Format(time.RFC3339Nano)
			}
			for retry := 0; retry < 3; retry++ {
				calls := 0
				h := reportHandler{report: func(work context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
					calls++
					deadline, _ := work.Deadline()
					if kind == "stage" || kind == "hour" || kind == "runtime" {
						if !deadline.Equal(want) {
							t.Fatalf("retry=%d deadline=%s want=%s", retry, deadline, want)
						}
					} else if deadline.Before(want) || deadline.After(time.Now().Add(90*time.Second-reportReserve)) {
						t.Fatal("skew extended local work")
					}
					if kind == "boundary_skew" {
						hour, ok := cloudstage.ExecutionBound(work)
						if !ok || !hour.Equal(before.Add(time.Hour+5*time.Second)) {
							t.Fatal("canonical hour clamped")
						}
					}
					return reviewstatus.Result{}, nil
				}}
				invocation, cancelInvocation := ctx, func() {}
				if kind == "stage" || kind == "hour" {
					// A later actual Lambda runtime cannot renew captured metadata.
					invocation, cancelInvocation = context.WithDeadline(ctx, before.Add(time.Duration(80+10*retry)*time.Second))
				}
				_, err := h.handle(invocation, event)
				cancelInvocation()
				if err != nil || calls != 1 {
					t.Fatalf("calls=%d error=%v", calls, err)
				}
			}
		})
	}
}

func TestReportDeadlineCauseMatrix(t *testing.T) {
	for _, kind := range []string{"stage_expired", "hour_expired", "reserve_expired", "stage_active", "hour_active", "runtime_active", "cancelled_parent", "cancelled_dependency", "timeout_dependency"} {
		t.Run(kind, func(t *testing.T) {
			logs := captureLogs(t)
			now := time.Now()
			event := reviewstatus.Event{StageStartedAt: now.Add(-time.Second).Format(time.RFC3339Nano), ExecutionDeadline: now.Add(time.Minute).Format(time.RFC3339Nano)}
			ctx := context.Background()
			want, phase, classification := "ReportFailed.timed_out", "report", "timed_out"
			noWork := false
			switch kind {
			case "stage_expired":
				event.StageStartedAt = now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
				want, phase, noWork = "StageBudget.timed_out", "stage_budget", true
			case "hour_expired", "reserve_expired":
				remaining := -time.Second
				if kind == "reserve_expired" {
					remaining = time.Second
				}
				event.ExecutionDeadline = now.Add(remaining).Format(time.RFC3339Nano)
				want, phase, noWork = cloudstage.ExecutionDeadlineFailure, "execution_deadline", true
			case "stage_active":
				event.StageStartedAt = now.Add(-90*time.Second + reportReserve + 50*time.Millisecond).Format(time.RFC3339Nano)
			case "hour_active":
				event.ExecutionDeadline = now.Add(reportReserve + 50*time.Millisecond).Format(time.RFC3339Nano)
				want, phase = cloudstage.ExecutionDeadlineFailure, "execution_deadline"
			case "runtime_active":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, reportReserve+50*time.Millisecond)
				defer cancel()
			case "cancelled_parent":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				want, phase, classification, noWork = "StageBudget.cancelled", "stage_budget", "cancelled", true
			case "cancelled_dependency":
				want, classification = "ReportFailed.cancelled", "cancelled"
			}
			calls := 0
			h := reportHandler{report: func(work context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
				calls++
				if noWork {
					t.Fatal("exhausted work reached dependency")
				}
				if kind == "cancelled_dependency" {
					return reviewstatus.Result{}, context.Canceled
				}
				if kind == "timeout_dependency" {
					return reviewstatus.Result{}, context.DeadlineExceeded
				}
				<-work.Done()
				return reviewstatus.Result{}, context.Cause(work)
			}}
			_, err := h.handle(ctx, event)
			got := logctxtest.OnlyRecord(t, logs.Bytes(), "review_status_update_failed")
			if invokeError(t, err).Type != want || got["level"] != "ERROR" || got["classification"] != classification || got["phase"] != phase || (noWork && calls != 0) {
				t.Fatalf("calls=%d error=%v logs=%v", calls, err, got)
			}
		})
	}
}
