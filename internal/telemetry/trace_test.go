package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"
)

type sqlFailure struct{}

func (sqlFailure) Error() string    { return "PRIVATE_DATABASE_DETAIL" }
func (sqlFailure) SQLState() string { return "23505" }
func TestDatabaseTimingRetainsCodeNotServerDetail(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	Start(Local(context.Background(), "finalize", "run"), "database_history_write")(sqlFailure{})
	if !strings.Contains(logs.String(), `"error_code":"23505"`) || strings.Contains(logs.String(), "PRIVATE_DATABASE_DETAIL") {
		t.Fatal("missing SQLSTATE or unsafe detail")
	}
}

func TestStartupAndStorageFailureRemainObservable(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := Local(context.Background(), "prepare", "abcdefghijklmnop")
	Start(ctx, "decode_request")(nil)
	ctx, trace, err := With(ctx, &testStore{fail: true}, "bucket", "run/preparation")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "acquire_github_credentials")(errors.New("PRIVATE_TOKEN"))
	Start(ctx, "load_execution_input")(nil)
	if err := trace.Finish(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe or absent capture failure: %v", err)
	}
	got := logs.String()
	if strings.Contains(got, "PRIVATE_TOKEN") || strings.Contains(got, "secret-bearing") {
		t.Fatal("unsafe logs")
	}
	completed := map[string]Event{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Message string `json:"msg"`
			Event   Event  `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Message != "stage_timing" {
			continue
		}
		if record.Event.RunID != "abcdefghijklmnop" || record.Event.Stage != "prepare" {
			t.Fatalf("missing identity: %s", line)
		}
		if record.Event.Phase == "completed" {
			completed[record.Event.Name] = record.Event
		}
	}
	for name, outcome := range map[string]string{"decode_request": "success", "acquire_github_credentials": "failed", "load_execution_input": "success"} {
		if e, ok := completed[name]; !ok || e.Outcome != outcome || e.DurationMS == nil {
			t.Fatalf("missing %s evidence: %+v", name, completed)
		}
	}
}

func TestFailureTimingsRetainSafeCauseAndInvocationIdentity(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-one"})
	ctx = Local(ctx, "review", "abcdefghijklmnop")
	Reviewer(ctx, "claude", "claude-high", "attempt00000001")
	ctx, trace, err := With(ctx, &testStore{}, "bucket", "run/review")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "dependency")(errors.Join(context.DeadlineExceeded, &smithy.GenericAPIError{Code: "AccessDenied", Message: "SECRET_PROVIDER_BODY"}))
	if err := trace.Finish(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "SECRET_PROVIDER_BODY") {
		t.Fatal("secret leaked")
	}
	var found bool
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Event Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		e := record.Event
		if e.Name != "dependency" || e.Phase != "completed" {
			continue
		}
		found = true
		if e.RunID != "abcdefghijklmnop" || e.Provider != "claude" || e.ReviewerID != "claude-high" || e.AttemptID != "attempt00000001" || e.InvocationID != "lambda-one" || !e.DeadlineExceeded || e.ErrorCode != "AccessDenied" || e.Outcome != "failed" {
			t.Fatalf("missing diagnosis: %+v", e)
		}
	}
	if !found {
		t.Fatal("missing completed dependency")
	}
}

type testStore struct {
	events []Event
	fail   bool
}

func (*testStore) HeadBucket(context.Context, string) error { return nil }
func (s *testStore) PutImmutable(_ context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
	if s.fail {
		return errors.New("secret-bearing backend error")
	}
	var e Event
	if err := json.NewDecoder(body).Decode(&e); err != nil {
		return err
	}
	s.events = append(s.events, e)
	return nil
}
func (*testStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return nil
}
func (*testStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", nil
}
func TestTraceMeasuresOperationAndDoesNotStoreErrorPayload(t *testing.T) {
	s := &testStore{}
	ctx, trace, err := With(context.Background(), s, "bucket", "run/stage")
	if err != nil {
		t.Fatal(err)
	}
	end := Start(ctx, "controlled_operation")
	time.Sleep(20 * time.Millisecond)
	end(errors.New("secret native payload"))
	if err := trace.Finish(); err != nil {
		t.Fatal(err)
	}
	if len(s.events) != 3 || s.events[1].DurationMS == nil || *s.events[1].DurationMS < 20 || s.events[1].Outcome != "failed" {
		t.Fatalf("missing measured failure: %+v", s.events)
	}
	raw, _ := json.Marshal(s.events)
	if strings.Contains(string(raw), "secret") {
		t.Fatal("stored opaque error contents")
	}
}
