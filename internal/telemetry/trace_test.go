package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func TestRequestTimingWithoutArtifactStore(t *testing.T) {
	ctx := Local(t.Context(), "review", "abcdefghijklmnop")
	RecordMeasurements(ctx)
	finish := StartRequest(ctx, Event{Name: "download", Operation: "GetObject", Resource: "fixture"})
	finish(Event{RequestID: "request-one", HTTPStatus: 200, ResponseBytes: 42}, nil)
	m := FinishMeasurements(ctx)
	if len(m.Events) != 3 {
		t.Fatalf("measured events: %+v", m.Events)
	}
	start, end := m.Events[0], m.Events[1]
	if start.Name != "download" || start.Phase != "started" || end.Name != start.Name ||
		end.Operation != start.Operation || end.Resource != start.Resource || end.Phase != "completed" ||
		end.DurationMS == nil || end.RequestID != "request-one" || end.HTTPStatus != 200 || end.ResponseBytes != 42 {
		t.Fatalf("request span: start=%+v end=%+v", start, end)
	}
}

func TestFailureTimingRetainsAuthoredMessageOnly(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	ctx, trace := Collect(t.Context(), "prepare", "abcdefghijklmnop")
	Start(ctx, "prepare_snapshot")(failure.Wrap("git submodules are not supported", errors.New("PRIVATE_GIT_OUTPUT")))
	Start(ctx, "upload_snapshot")(errors.New("PRIVATE_UNAUTHORED_DETAIL"))
	messages := map[string]string{}
	for _, event := range trace.Measurements(ctx).Events {
		if event.Phase == "completed" && event.Name != "stage" {
			messages[event.Name] = event.Message
		}
		body, err := json.Marshal(event)
		if err != nil || bytes.Contains(body, []byte("PRIVATE_")) {
			t.Fatalf("invalid or unscreened timing: %s %v", body, err)
		}
	}
	if len(messages) != 2 || messages["prepare_snapshot"] != "git submodules are not supported" || messages["upload_snapshot"] != "" {
		t.Fatalf("messages=%v", messages)
	}
}

func TestTraceIdentityCorrelatesRecordsLoggedWithItsContext(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "report"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-req-1"})
	if _, err := logctx.Lambda(func(ctx context.Context) {
		ctx = Local(ctx, "report", "")
		ctx = BindRun(ctx, "abcdefghijklmnop")
		ctx = Reviewer(ctx, "codex", "codex", "codexattempt0001")

		// A record from shared code that knows nothing about the trace.
		slog.WarnContext(ctx, "operation_failed", "operation", "s3_download")
	}).Invoke(ctx, nil); err != nil {
		t.Fatal(err)
	}

	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record); err != nil {
		t.Fatalf("want one JSON record: %v %q", err, logs.String())
	}
	for key, want := range map[string]string{"level": "WARN", "msg": "operation_failed", "run_id": "abcdefghijklmnop", "component": "report", "lambda_request_id": "lambda-req-1", "provider": "codex", "reviewer_id": "codex", "provider_attempt_id": "codexattempt0001"} {
		if record[key] != want {
			t.Fatalf("%s=%v want %s in %v", key, record[key], want, record)
		}
	}
}

func TestRecordedFailureKeepsBranchAndSafeErrorFields(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	synctest.Test(t, func(t *testing.T) {
		lambda := lambdacontext.NewContext(t.Context(), &lambdacontext.LambdaContext{AwsRequestID: "timing-lambda-request"})
		ctx, trace := Collect(lambda, "review", "abcdefghijklmnop")
		ctx = Reviewer(ctx, "claude", "claude-high", "attempt00000001")
		finish := Start(ctx, "dependency")
		time.Sleep(7 * time.Millisecond)
		finish(errors.Join(context.DeadlineExceeded, &smithy.GenericAPIError{Code: "AccessDenied", Message: "PRIVATE SDK message"}))
		var recorded []Event
		for _, event := range trace.Measurements(ctx).Events {
			if event.Name == "dependency" {
				recorded = append(recorded, event)
			}
		}
		if len(recorded) != 2 || recorded[0].Phase != "started" || recorded[1].Phase != "completed" {
			t.Fatalf("recorded dependency events=%+v", recorded)
		}
		for _, event := range recorded {
			if event.Provider != "claude" || event.ReviewerID != "claude-high" || event.AttemptID != "attempt00000001" || event.InvocationID != "timing-lambda-request" {
				t.Fatalf("branch identity missing from event: %+v", event)
			}
		}
		event := recorded[1]
		if event.ErrorCode != "AccessDenied" || !event.DeadlineExceeded || event.Message != "" ||
			event.Outcome != "failed" || event.DurationMS == nil || *event.DurationMS != 7 {
			t.Fatalf("unexpected failure fields: %+v", event)
		}
	})
}
