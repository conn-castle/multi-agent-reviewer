package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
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
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "prepare"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := Local(context.Background(), "prepare", "abcdefghijklmnop")
	Start(ctx, "decode_request")(nil)
	denied := errors.New("secret-bearing backend error")
	store := &observedTimingStore{failAt: 1, err: denied}
	ctx, trace, err := With(ctx, store, "bucket", "run/preparation")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "acquire_github_credentials")(errors.New("PRIVATE_TOKEN"))
	Start(ctx, "load_execution_input")(nil)
	if err := trace.Finish(ctx); !errors.Is(err, denied) || failure.Message(err) != "stage timing evidence could not be retained" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe or absent capture failure: %v", err)
	}
	got := logs.String()
	if strings.Contains(got, "PRIVATE_TOKEN") || strings.Contains(got, "secret-bearing") {
		t.Fatal("unsafe logs")
	}
	completed := map[string]Event{}
	var messages, boundaries []string
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Message  string `json:"msg"`
			Event    Event  `json:"event"`
			Prefix   string `json:"prefix"`
			Sequence *int   `json:"sequence"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Message != "stage_timing" {
			if record.Message == "stage_timing_storage_failed" {
				messages = append(messages, record.Message)
			}
			continue
		}
		messages = append(messages, record.Message)
		boundaries = append(boundaries, record.Event.Name+"/"+record.Event.Phase)
		if record.Event.RunID != "abcdefghijklmnop" || record.Event.Stage != "prepare" {
			t.Fatalf("missing identity: %s", line)
		}
		if record.Event.Name == "decode_request" {
			if record.Sequence != nil {
				t.Fatalf("local timing line carries a durable sequence: %s", line)
			}
		} else if record.Prefix != trace.prefix || record.Sequence == nil || *record.Sequence != len(boundaries)-2 {
			t.Fatalf("wrong fallback prefix or sequence: %s", line)
		}
		if record.Event.Phase == "completed" {
			completed[record.Event.Name] = record.Event
		}
	}
	if got := strings.Join(messages, ","); got != "stage_timing,stage_timing,stage_timing_storage_failed,stage_timing,stage_timing,stage_timing,stage_timing,stage_timing" {
		t.Fatalf("wrong storage Error and timing log order: %s", got)
	}
	if got := strings.Join(boundaries, ","); got != "decode_request/started,decode_request/completed,acquire_github_credentials/started,acquire_github_credentials/completed,load_execution_input/started,load_execution_input/completed,stage/completed" {
		t.Fatalf("wrong local and fallback boundaries: %s", got)
	}
	for name, outcome := range map[string]string{"decode_request": "success", "acquire_github_credentials": "failed", "load_execution_input": "success"} {
		if e, ok := completed[name]; !ok || e.Outcome != outcome || e.DurationMS == nil {
			t.Fatalf("missing %s evidence: %+v", name, completed)
		}
	}
	if e := completed["acquire_github_credentials"]; e.ErrorType != "*errors.errorString" || e.Message != "" {
		t.Fatalf("wrong fallback cause: %+v", e)
	}
	if len(store.puts) != 1 || store.puts[0].key != trace.prefix+"/0001.json" || len(store.reads) != 0 {
		t.Fatalf("unexpected storage calls: %+v, %v", store.puts, store.reads)
	}
}

func TestFailureTimingsRetainSafeCauseAndInvocationIdentity(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "review"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-one"})
	ctx = Local(ctx, "review", "abcdefghijklmnop")
	Reviewer(ctx, "claude", "claude-high", "attempt00000001")
	store := &testStore{}
	ctx, trace, err := With(ctx, store, "bucket", "run/review")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "dependency")(errors.Join(context.DeadlineExceeded, &smithy.GenericAPIError{Code: "AccessDenied", Message: "SECRET_PROVIDER_BODY"}))
	if err := trace.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Fatalf("logged a stored timing event: %s", logs.String())
	}
	if len(store.events) != 3 {
		t.Fatalf("want three stored events: %+v", store.events)
	}
	if stored, err := json.Marshal(store.events); err != nil || bytes.Contains(stored, []byte("SECRET_PROVIDER_BODY")) {
		t.Fatalf("unsafe stored timing (%v): %s", err, stored)
	}
	e := store.events[1]
	if e.Name != "dependency" || e.Phase != "completed" || e.RunID != "abcdefghijklmnop" || e.Provider != "claude" || e.ReviewerID != "claude-high" || e.AttemptID != "attempt00000001" || e.InvocationID != "lambda-one" || !e.DeadlineExceeded || e.ErrorCode != "AccessDenied" || e.Outcome != "failed" || e.Message != "" {
		t.Fatalf("missing or unsafe diagnosis: %+v", e)
	}
}

type testStore struct {
	events []Event
}

func (*testStore) HeadBucket(context.Context, string) error { return nil }
func (s *testStore) PutImmutable(_ context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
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

type timingPut struct {
	bucket, key, sum, contentType string
	size                          int64
	body                          []byte
}

type observedTimingStore struct {
	testStore
	puts    []timingPut
	reads   []string
	objects map[string][]byte
	failAt  int
	err     error
}

func (s *observedTimingStore) PutImmutable(_ context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.puts = append(s.puts, timingPut{bucket: bucket, key: key, sum: sum, contentType: contentType, size: size, body: data})
	if len(s.puts) == s.failAt && s.err != io.ErrUnexpectedEOF {
		return s.err
	}
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	s.objects[key] = data
	if len(s.puts) == s.failAt {
		return s.err
	}
	return nil
}

func (s *observedTimingStore) GetVerified(_ context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	s.reads = append(s.reads, key)
	body, ok := s.objects[key]
	if n, digest := artifacts.HashBytes(body); !ok || bucket != "bucket" || n != size || digest != sum {
		return artifacts.ErrIntegrity
	}
	_, err := dest.Write(body)
	return err
}

func TestDurableTimingLogsOnlyUnstoredBoundaries(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"acknowledged", nil},
		{"reconciled", io.ErrUnexpectedEOF},
		{"completion denied", errors.New("PRIVATE_STORAGE_DETAIL")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "prepare"))
			t.Cleanup(func() { slog.SetDefault(prior) })
			store := &observedTimingStore{err: tc.err}
			if tc.err != nil {
				store.failAt = 2
			}
			ctx := Local(context.Background(), "prepare", "abcdefghijklmnop")
			ctx, trace, err := With(ctx, store, "bucket", "run/preparation/timing")
			if err != nil {
				t.Fatal(err)
			}
			Start(ctx, "dependency")(nil)
			err = trace.Finish(ctx)
			wantPuts, wantObjects := 3, 3
			if tc.name == "completion denied" {
				wantPuts, wantObjects = 2, 1
				if !errors.Is(err, tc.err) || failure.Message(err) != "stage timing evidence could not be retained" {
					t.Fatalf("lost original storage error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(store.puts) != wantPuts || len(store.objects) != wantObjects {
				t.Fatalf("want %d PUTs and %d objects, got %d and %d", wantPuts, wantObjects, len(store.puts), len(store.objects))
			}
			wantRead := ""
			if tc.err == io.ErrUnexpectedEOF {
				wantRead = trace.prefix + "/0002.json"
			}
			if strings.Join(store.reads, ",") != wantRead {
				t.Fatalf("unexpected readbacks: %v", store.reads)
			}
			for i, put := range store.puts {
				size, sum := artifacts.HashBytes(put.body)
				if put.bucket != "bucket" || put.key != fmt.Sprintf("%s/%04d.json", trace.prefix, i+1) || put.contentType != "application/json" || put.size != size || put.sum != sum {
					t.Fatalf("wrong PUT identity or checksum: %+v", put)
				}
				var event Event
				if err := json.Unmarshal(put.body, &event); err != nil {
					t.Fatal(err)
				}
				if event.Version != "stage-timing.v1" || event.Time.IsZero() || event.ElapsedMS < 0 || event.RunID != "abcdefghijklmnop" || event.Stage != "prepare" {
					t.Fatalf("wrong stored schema or identity: %+v", event)
				}
				switch i {
				case 0:
					if event.Name != "dependency" || event.Phase != "started" || event.Outcome != "" || event.DurationMS != nil {
						t.Fatalf("wrong start: %+v", event)
					}
				case 1:
					if event.Name != "dependency" || event.Phase != "completed" || event.Outcome != "success" || event.DurationMS == nil {
						t.Fatalf("wrong completion: %+v", event)
					}
				case 2:
					if event.Name != "stage" || event.Phase != "completed" || event.Outcome != "" || event.DurationMS != nil {
						t.Fatalf("wrong Finish: %+v", event)
					}
				}
			}
			var timing []map[string]any
			if logs.Len() != 0 {
				for _, line := range logctxtest.Lines(t, logs.Bytes()) {
					if line["msg"] == "stage_timing" || line["msg"] == "stage_timing_storage_failed" {
						timing = append(timing, line)
					}
				}
			}
			if tc.name != "completion denied" {
				if len(timing) != 0 {
					t.Fatalf("logged a stored event: %v", timing)
				}
				return
			}
			if len(timing) != 3 || timing[0]["msg"] != "stage_timing_storage_failed" || timing[0]["level"] != "ERROR" || timing[0]["sequence"] != float64(2) || timing[0]["prefix"] != trace.prefix || timing[0]["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("want the completion storage Error first: %v", timing)
			}
			for i, line := range timing[1:] {
				if line["msg"] != "stage_timing" || line["level"] != "INFO" || line["prefix"] != trace.prefix || line["run_id"] != "abcdefghijklmnop" || line["sequence"] != float64(i+2) {
					t.Fatalf("wrong fallback envelope: %v", line)
				}
			}
			// The fallback for the failed upload names the object key it attempted.
			if seq, _ := timing[1]["sequence"].(float64); fmt.Sprintf("%s/%04d.json", timing[1]["prefix"], int(seq)) != store.puts[1].key {
				t.Fatalf("fallback cannot be matched to its attempted object: %v vs %s", timing[1], store.puts[1].key)
			}
			var attempted map[string]any
			if err := json.Unmarshal(store.puts[1].body, &attempted); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(timing[1]["event"], attempted) {
				t.Fatalf("fallback changed the attempted event: %v vs %v", timing[1]["event"], attempted)
			}
			finish, _ := timing[2]["event"].(map[string]any)
			if finish["name"] != "stage" || finish["phase"] != "completed" || strings.Contains(logs.String(), "PRIVATE_STORAGE_DETAIL") {
				t.Fatalf("missing or unsafe fallback: %s", logs.String())
			}
		})
	}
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
	if err := trace.Finish(ctx); err != nil {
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

func TestFailureTimingRetainsAuthoredMessageOnly(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	ctx := Local(context.Background(), "prepare", "abcdefghijklmnop")
	Start(ctx, "prepare_snapshot")(failure.Wrap("git submodules are not supported", errors.New("PRIVATE_GIT_OUTPUT")))
	Start(ctx, "upload_snapshot")(errors.New("PRIVATE_UNAUTHORED_DETAIL"))
	messages := map[string]string{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Event Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Event.Phase == "completed" {
			messages[record.Event.Name] = record.Event.Message
		}
	}
	if messages["prepare_snapshot"] != "git submodules are not supported" || messages["upload_snapshot"] != "" {
		t.Fatalf("messages=%v", messages)
	}
	if strings.Contains(logs.String(), "PRIVATE_") {
		t.Fatalf("retained unauthored text: %s", logs.String())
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

// serviceFailureStore rejects uploads the way the S3 store does: it logs
// service_failure with the context the upload received.
type serviceFailureStore struct{ testStore }

func (*serviceFailureStore) PutImmutable(ctx context.Context, _, key string, _ io.Reader, _ int64, _, _ string) error {
	return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, errors.New("denied"))
}

// A failed timing upload, including the completion event Finish records
// without a caller context, is correlated to the stage's run, branch and
// invocation.
func TestTimingStorageFailuresCarryStageCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "review"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-one"})
	if _, err := logctx.Lambda(func(ctx context.Context) {
		ctx = Local(ctx, "review", "abcdefghijklmnop")
		ctx, trace, err := With(ctx, &serviceFailureStore{}, "bucket", "run/review")
		if err != nil {
			t.Fatal(err)
		}
		// The identity is bound after the durable trace starts, as review does.
		ctx = Reviewer(ctx, "claude", "claude-high", "attempt00000001")
		Start(ctx, "dependency")(nil)
		if err := trace.Finish(ctx); err == nil {
			t.Fatal("failed timing storage reported success")
		}
	}).Invoke(ctx, nil); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		msg, _ := record["msg"].(string)
		if msg != "service_failure" && msg != "stage_timing_storage_failed" {
			continue
		}
		counts[msg]++
		for key, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "component": "review", "lambda_request_id": "lambda-one", "provider": "claude", "reviewer_id": "claude-high", "provider_attempt_id": "attempt00000001"} {
			if record[key] != want {
				t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
			}
		}
	}
	// Only the first failure is uploaded and reported; later events log only.
	if counts["service_failure"] != 1 || counts["stage_timing_storage_failed"] != 1 {
		t.Fatalf("records = %v: %s", counts, logs.String())
	}
}
