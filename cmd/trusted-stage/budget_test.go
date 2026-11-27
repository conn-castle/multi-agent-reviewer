package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Use the actual handlers; this local fixture observes work before product effects.
func invokeBudgetHandler(t *testing.T, mode string, ctx context.Context, input preparationInput, check func(context.Context) error, inspect func(context.Context, time.Time)) error {
	t.Helper()
	if mode == "prepare" || mode == "fixture-prepare" {
		_, err := handlePreparation(ctx, input, mode, t.TempDir(), nil, func(ctx context.Context) error {
			if inspect != nil {
				d, _ := ctx.Deadline()
				inspect(ctx, d)
				return failure.New("stop after budget observation")
			}
			return check(ctx)
		}, func(string) cloudstage.Host {
			t.Fatal("failed initial check constructed host")
			return cloudstage.Host{}
		})
		return err
	}
	panic("invalid preparation test mode")
}

func TestTrustedHandlerStageReserveMatrix(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		stageAge, hour, runtime time.Duration
		prepHard                time.Duration
	}{
		{"fresh", 0, time.Hour, 2 * time.Hour, 895 * time.Second},
		{"captured_stage", 250 * time.Second, time.Hour, 2 * time.Hour, 645 * time.Second},
		{"original_hour", 0, 20 * time.Second, 2 * time.Hour, 15 * time.Second},
		{"runtime", 0, time.Hour, 30 * time.Second, 25 * time.Second},
		{"physical_runtime", 0, time.Hour, 295 * time.Second, 290 * time.Second},
		{"forward_stage", -5 * time.Second, time.Hour + 5*time.Second, 2 * time.Hour, 895 * time.Second},
	} {
		for _, mode := range []string{"prepare", "fixture-prepare"} {
			if strings.HasPrefix(mode, "fixture-") && tc.name != "fresh" {
				continue
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				now := time.Now()
				input := inputFor("abcdefghijklmnop")
				input.ExecutionDeadline = now.Add(tc.hour).Format(time.RFC3339Nano)
				input.StageStartedAt = now.Add(-tc.stageAge)
				ctx, cancel := context.WithDeadline(context.Background(), now.Add(tc.runtime))
				defer cancel()
				wantHard, wantWork := tc.prepHard, tc.prepHard
				for attempt := 0; attempt < 2; attempt++ {
					observed := false
					err := invokeBudgetHandler(t, mode, ctx, input, func(context.Context) error { return nil }, func(work context.Context, hard time.Time) {
						observed = true
						d, _ := work.Deadline()
						hour, ok := cloudstage.ExecutionBound(work)
						elapsed := time.Since(now)
						if !ok || !hour.Equal(now.Add(tc.hour)) || hard.Before(now.Add(wantHard)) || hard.After(now.Add(wantHard).Add(elapsed)) || d.Before(now.Add(wantWork)) || d.After(now.Add(wantWork).Add(elapsed)) {
							t.Fatalf("hour=%s hard=%s work=%s", hour, hard, d)
						}
						if tc.name != "fresh" && tc.name != "forward_stage" && !hard.Equal(now.Add(wantHard)) {
							t.Fatal("retry renewed original outer bound")
						}
					})
					if !observed || err == nil {
						t.Fatalf("observed=%t error=%v", observed, err)
					}
				}
			})
		}
	}
}

func TestTrustedExecutionContractWiring(t *testing.T) {
	for _, mode := range []string{"prepare", "fixture-prepare"} {
		for _, tc := range []struct {
			name, deadline string
			stage          time.Time
			noRuntime      bool
			want           string
		}{
			{"missing", "", time.Now(), false, ""},
			{"invalid", "invalid", time.Now(), false, ""},
			{"expired_stage", time.Now().Add(time.Hour).Format(time.RFC3339Nano), time.Now().Add(-901 * time.Second), false, ""},
			{"missing_runtime", time.Now().Add(time.Hour).Format(time.RFC3339Nano), time.Now(), true, ""},
			{"expired_before_stale_stage", time.Now().Add(-time.Second).Format(time.RFC3339Nano), time.Now().Add(-2 * time.Hour), false, cloudstage.ExecutionDeadlineFailure},
			{"expired_without_runtime", time.Now().Add(-time.Second).Format(time.RFC3339Nano), time.Now(), true, cloudstage.ExecutionDeadlineFailure},
			{"future_stage", time.Now().Add(-time.Second).Format(time.RFC3339Nano), time.Now().Add(time.Minute), false, ""},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				input := inputFor("abcdefghijklmnop")
				input.ExecutionDeadline, input.StageStartedAt = tc.deadline, tc.stage
				ctx := runtimeContext(t)
				if tc.noRuntime {
					ctx = context.Background()
				}
				want := tc.want
				if want == "" {
					want = "PreparationFailed"
				}
				err := invokeBudgetHandler(t, mode, ctx, input, func(context.Context) error { t.Fatal("invalid envelope checked workflow"); return nil }, nil)
				var typed messages.InvokeResponse_Error
				if !errors.As(err, &typed) || typed.Type != want {
					t.Fatalf("error=%v want=%s", err, want)
				}
			})
		}
	}
	var decoded preparationInput
	for _, raw := range []string{`{"execution_started_at":"2026-10-12T00:00:00Z"}`, `{"execution_deadline":"2026-10-12T01:00:00Z","execution_started_at":"2026-10-12T00:00:00Z"}`} {
		if json.Unmarshal([]byte(raw), &decoded) == nil {
			t.Fatal("request accepted an unsupported execution start field")
		}
	}
}

func TestTrustedHandlerDeadlineCauseMatrix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer server.Close()
	for _, mode := range []string{"prepare"} {
		for _, tc := range []struct {
			name                          string
			hour, runtime, stageRemaining time.Duration
			dependency                    string
			want                          string
		}{
			{"hour", 5050 * time.Millisecond, time.Minute, 0, "", cloudstage.ExecutionDeadlineFailure},
			{"stage", time.Hour, time.Minute, 50 * time.Millisecond, "", ""},
			{"runtime", time.Hour, 5050 * time.Millisecond, 0, "", ""},
			{"nested_before_cleanup", 5100 * time.Millisecond, time.Minute, 0, "nested", ""},
			{"http_before_cleanup", 5100 * time.Millisecond, time.Minute, 0, "http", ""},
			{"sdk_at_hour", 5050 * time.Millisecond, time.Minute, 0, "sdk_shared", cloudstage.ExecutionDeadlineFailure},
			{"sdk_before_cleanup", 5100 * time.Millisecond, time.Minute, 0, "sdk", ""},
			{"primary_before_cleanup", 5100 * time.Millisecond, time.Minute, 0, "primary", ""},
			{"local_ceiling", time.Hour, time.Minute, 0, "local", ""},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				input := inputFor("abcdefghijklmnop")
				input.ExecutionDeadline = time.Now().Add(tc.hour).Format(time.RFC3339Nano)
				if tc.stageRemaining > 0 {
					stage := 895 * time.Second
					input.StageStartedAt = time.Now().Add(-stage + tc.stageRemaining)
				}
				ctx, cancel := context.WithTimeout(context.Background(), tc.runtime)
				defer cancel()
				err := invokeBudgetHandler(t, mode, ctx, input, func(work context.Context) error {
					if work.Err() != nil {
						t.Fatal("work expired before check")
					}
					var dependency error
					switch tc.dependency {
					case "nested":
						short, cancel := context.WithTimeout(work, time.Millisecond)
						defer cancel()
						<-short.Done()
						dependency = fmt.Errorf("nested dependency: %w", short.Err())
					case "http":
						req, _ := http.NewRequestWithContext(work, http.MethodGet, server.URL, nil)
						_, dependency = (&http.Client{Timeout: time.Millisecond}).Do(req)
					case "sdk", "sdk_shared":
						transportTimeout := time.Minute
						if tc.dependency == "sdk" {
							transportTimeout = time.Millisecond
						}
						client := sfn.New(sfn.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL), HTTPClient: &http.Client{Timeout: transportTimeout}, Retryer: aws.NopRetryer{}})
						_, sdkErr := client.DescribeExecution(work, &sfn.DescribeExecutionInput{ExecutionArn: aws.String("execution")})
						dependency = artifacts.ServiceFailure(work, "SFN", "DescribeExecution", "execution", sdkErr)
					case "primary":
						dependency = failure.New("independent permission failure")
					case "local":
						local, cancel := context.WithTimeoutCause(work, time.Millisecond, cloudstage.ErrLocalExecutionCeiling)
						defer cancel()
						<-local.Done()
						return context.Cause(local)
					}
					<-work.Done()
					if dependency != nil {
						return dependency
					}
					return work.Err()
				}, nil)
				want := tc.want
				if want == "" {
					want = "PreparationFailed"
				}
				var typed messages.InvokeResponse_Error
				if !errors.As(err, &typed) || typed.Type != want {
					t.Fatalf("error=%v want=%s", err, want)
				}
				if tc.dependency == "primary" && typed.Message != "independent permission failure" {
					t.Fatal("cleanup replaced primary failure")
				}
			})
		}
	}
}
