package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// A committed result stays successful when only its timing evidence is lost:
// the outcome is flagged diagnostics_incomplete and no stage_failure is logged.
func TestPostCommitTelemetryFailureKeepsCommittedResult(t *testing.T) {
	records := captureStageLogs(t)
	ctx, trace, err := telemetry.With(context.Background(), &failStore{err: errors.New("storage unavailable")}, "bucket", "runs/abcdefghijklmnop/review/timing")
	if err != nil {
		t.Fatal(err)
	}
	code := 2
	var primary error
	out := Outcome{Status: StatusRecorded, Classification: "native_failed", Phase: "review", Message: "native failed", ExitCode: &code, Signal: "SIGTERM"}
	finishStageTrace(ctx, &out, &primary, trace)
	describeStage(context.Background(), "review", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &primary)
	if primary != nil || out.Status != StatusRecorded || !out.DiagnosticsIncomplete || out.CommittedStatus != "" {
		t.Fatalf("committed result was failed by lost timing: %+v %v", out, primary)
	}
	if out.Message != "native failed" || out.Phase != "review" || out.ExitCode == nil || *out.ExitCode != 2 || out.Signal != "SIGTERM" {
		t.Fatalf("replaced committed diagnosis: %+v", out)
	}
	for _, record := range records() {
		if record["msg"] == "stage_failure" {
			t.Fatalf("committed stage logged stage_failure: %v", record)
		}
	}
	if record := onlyRecord(t, records(), "stage_timing_storage_failed"); record["level"] != "ERROR" {
		t.Fatalf("timing loss was not an ERROR: %v", record)
	}
}

func TestPostCommitTimingFailurePreservesCommittedFactAndPrimaryCause(t *testing.T) {
	ctx, trace, err := telemetry.With(context.Background(), &failStore{err: errors.New("storage unavailable")}, "bucket", "runs/abcdefghijklmnop/review/timing")
	if err != nil {
		t.Fatal(err)
	}
	primary := context.DeadlineExceeded
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	finishStageTrace(ctx, &out, &primary, trace)
	describeStage(context.Background(), "review", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &primary)
	if out.CommittedStatus != StatusRecorded || !out.DiagnosticsIncomplete || out.Status != "review_failed" || out.RunID != "abcdefghijklmnop" || !errors.Is(primary, context.DeadlineExceeded) || reviewer.Classify(primary) != reviewer.TimedOut {
		t.Fatalf("lost outcome/cause: %+v %v", out, primary)
	}
}

func TestFixtureFinalizationNeverReportsRealPublication(t *testing.T) {
	t.Setenv("MAR_FIXTURE_MODE", "1")
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"fixture":true,"skip_github":true}`)
	out, err := Finalize(context.Background(), raw, Host{Store: &failStore{err: errors.New("fixture storage failure")}})
	if err == nil || out.Publication != "skipped_fixture" || out.Stage != "finalize" {
		t.Fatalf("false fixture publication: %+v %v", out, err)
	}
}

// captureStageLogs installs the production JSON slog handler into a buffer
// and returns a reader of the decoded records.
func captureStageLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "cloudstage"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any { return decodeLogRecords(t, buf.Bytes()) }
}

// decodeLogRecords decodes JSON-lines slog output.
func decodeLogRecords(t *testing.T, logs []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if key := duplicateKey(line); key != "" {
			t.Fatalf("log line repeats key %q: %s", key, line)
		}
		out = append(out, record)
	}
	return out
}

// duplicateKey returns a top-level key that a JSON object line writes twice;
// json.Unmarshal would silently keep only the last value.
func duplicateKey(line []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(line))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return ""
		}
		if seen[key] {
			return key
		}
		seen[key] = true
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return ""
		}
	}
	return ""
}

// onlyRecord returns the single record with msg, failing on zero or several.
func onlyRecord(t *testing.T, records []map[string]any, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, record := range records {
		if record["msg"] == msg {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one %s record, got %d in %v", msg, len(found), records)
	}
	return found[0]
}

func TestStageFailureIsOneStructuredErrorRecord(t *testing.T) {
	records := captureStageLogs(t)
	code := 3
	runErr := error(&reviewer.Error{Provider: reviewer.Claude, Classification: reviewer.NativeFailed, Phase: "review", Message: "native process failed", ExitCode: &code, Signal: "SIGKILL"})
	out := Outcome{Status: StatusFinalizerFailed, Provider: reviewer.Claude, Classification: string(reviewer.NativeFailed)}
	describeStage(context.Background(), "review", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
	record := onlyRecord(t, records(), "stage_failure")
	for key, want := range map[string]any{
		"level": "ERROR", "run_id": "abcdefghijklmnop", "status": "review_failed", "classification": "native_failed",
		"reason": "native_failed", "deadline_exceeded": false, "cancelled": false,
		"provider": "claude", "phase": "review", "message": "native process failed", "exit_code": float64(3), "signal": "SIGKILL",
		"diagnostics_incomplete": false, "committed_status": "", "publication": "", "history": "",
	} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	if types, _ := record["error_types"].([]any); len(types) != 1 || types[0] != "*reviewer.Error" {
		t.Fatalf("error_types=%v", record["error_types"])
	}
	if _, nested := record["outcome"]; nested {
		t.Fatal("stage failure fields are nested instead of queryable")
	}
}

func TestStageFailureNamesDeadlineWithoutRawErrorText(t *testing.T) {
	records := captureStageLogs(t)
	runErr := fmt.Errorf("PRIVATE_DEPENDENCY_TEXT: %w", context.DeadlineExceeded)
	out := Outcome{Status: StatusFinalizerFailed}
	describeStage(context.Background(), "finalize", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
	record := onlyRecord(t, records(), "stage_failure")
	if record["reason"] != "stage_deadline" || record["deadline_exceeded"] != true || record["cancelled"] != false || strings.Contains(fmt.Sprint(record), "PRIVATE_DEPENDENCY_TEXT") {
		t.Fatalf("stage failure = %v", record)
	}
}

func TestPostStageLogIdentityScreensMalformedRequest(t *testing.T) {
	attrs := StageLogAttrs([]byte(`{"run_id":"abcdefghijklmnop","provider":"claude","reviewer_id":"claude","provider_attempt_id":"qrstuvwxyzabcdef","normalization_attempt_id":"fedcba9876543210"}`))
	got := map[string]any{}
	for i := 0; i < len(attrs); i += 2 {
		got[attrs[i].(string)] = attrs[i+1]
	}
	for key, want := range map[string]string{"run_id": "abcdefghijklmnop", "provider": "claude", "reviewer_id": "claude", "provider_attempt_id": "qrstuvwxyzabcdef", "normalization_attempt_id": "fedcba9876543210"} {
		if got[key] != want {
			t.Fatalf("%s=%v, want %s", key, got[key], want)
		}
	}
	unsafe := StageLogAttrs([]byte(`{"run_id":"PRIVATE TEXT","provider":"malicious provider","reviewer_id":"PRIVATE TEXT","provider_attempt_id":"PRIVATE TEXT"}`))
	if strings.Contains(fmt.Sprint(unsafe), "PRIVATE TEXT") {
		t.Fatalf("invalid request text entered log identity: %v", unsafe)
	}
}

func TestStageFailureKeepsAuthoredMessageAndNamesUnauthoredTypes(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		err           error
		types         []any
	}{
		{"authored", "stored execution input could not be verified", failure.Wrap("stored execution input could not be verified", errors.New("PRIVATE_SDK_TEXT")), []any{"*failure.Error", "*errors.errorString"}},
		{"unauthored", "task cancelled", fmt.Errorf("wrapped: %w", errors.Join(errors.New("PRIVATE_ONE"), context.Canceled)), []any{"*fmt.wrapError", "*errors.joinError", "*errors.errorString", "*errors.errorString"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			runErr := tc.err
			out := Outcome{Status: StatusFinalizerFailed, Phase: "load_execution_input"}
			describeStage(context.Background(), "prepare", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
			record := onlyRecord(t, records(), "stage_failure")
			if record["message"] != tc.message || out.Message != tc.message || record["phase"] != "load_execution_input" || record["status"] != "prepare_failed" {
				t.Fatalf("record=%v outcome=%+v", record, out)
			}
			types, _ := record["error_types"].([]any)
			if fmt.Sprint(types) != fmt.Sprint(tc.types) {
				t.Fatalf("error_types=%v want %v", types, tc.types)
			}
			if strings.Contains(fmt.Sprint(record), "PRIVATE_") || strings.Contains(string(EncodeOutcome(out)), "PRIVATE_") {
				t.Fatalf("raw error text escaped: %v", record)
			}
		})
	}
}

// stage_failure names the branch it belongs to, so parallel reviewer,
// extraction and normalization failures of one run can be told apart even
// when the stage failed before it bound its telemetry identity.
func TestStageFailureCarriesBranchIdentity(t *testing.T) {
	for _, tc := range []struct {
		stage  string
		raw    string
		want   map[string]any
		absent []string
	}{
		{stage: "review", raw: `{"run_id":"abcdefghijklmnop","provider":"codex","reviewer_id":"reviewer-one","provider_attempt_id":"providerattempt1"}`,
			want: map[string]any{"reviewer_id": "reviewer-one", "provider_attempt_id": "providerattempt1"}, absent: []string{"normalization_attempt_id"}},
		{stage: "extract", raw: `{"run_id":"abcdefghijklmnop","provider":"grok","provider_attempt_id":"providerattempt1","normalization_attempt_id":"aggregatenorm000"}`,
			want: map[string]any{"reviewer_id": "grok", "provider_attempt_id": "providerattempt1", "normalization_attempt_id": "aggregatenorm000"}},
		{stage: "normalize", raw: `{"run_id":"abcdefghijklmnop","normalization_attempt_id":"aggregatenorm000"}`,
			want: map[string]any{"normalization_attempt_id": "aggregatenorm000"}, absent: []string{"reviewer_id", "provider_attempt_id"}},
		{stage: "review", raw: `{"run_id":"abcdefghijklmnop","provider":"PRIVATE provider","reviewer_id":"PRIVATE id","provider_attempt_id":"PRIVATE attempt"}`,
			absent: []string{"reviewer_id", "provider_attempt_id", "normalization_attempt_id"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			records := captureStageLogs(t)
			runErr := failure.New("S3 store could not be opened")
			out := Outcome{Status: StatusFinalizerFailed}
			describeStage(context.Background(), tc.stage, []byte(tc.raw), &out, &runErr)
			record := onlyRecord(t, records(), "stage_failure")
			if record["run_id"] != "abcdefghijklmnop" || record["message"] != "S3 store could not be opened" {
				t.Fatalf("record=%v", record)
			}
			for key, want := range tc.want {
				if record[key] != want {
					t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
				}
			}
			for _, key := range tc.absent {
				if _, ok := record[key]; ok {
					t.Fatalf("unexpected %s in %v", key, record)
				}
			}
			if strings.Contains(fmt.Sprint(record), "PRIVATE") {
				t.Fatalf("invalid request identity was logged: %v", record)
			}
		})
	}
}

func TestTimingLossKeepsAuthoredPrimaryMessageAndStagePhase(t *testing.T) {
	records := captureStageLogs(t)
	ctx, trace, err := telemetry.With(context.Background(), &failStore{err: errors.New("timing unavailable")}, "bucket", "runs/abcdefghijklmnop/preparation/timing")
	if err != nil {
		t.Fatal(err)
	}
	primary := failure.New("independent token permission failure")
	out := Outcome{Status: StatusFinalizerFailed, Phase: "acquire_github_credentials"}
	finishStageTrace(ctx, &out, &primary, trace)
	describeStage(context.Background(), "prepare", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &primary)
	if !out.DiagnosticsIncomplete || out.Phase != "acquire_github_credentials" || out.Message != "independent token permission failure" || !strings.Contains(reviewer.FailureSummary(primary), out.Message) || reviewer.Classify(primary) != reviewer.NativeFailed {
		t.Fatalf("primary diagnosis lost: %+v %v", out, primary)
	}
	record := onlyRecord(t, records(), "stage_failure")
	if record["phase"] != out.Phase || record["message"] != out.Message {
		t.Fatalf("primary diagnosis not logged: %v", record)
	}
}

// deniedRequest is a permanent S3 denial with a distinguishing request ID.
type deniedRequest string

func (e deniedRequest) Error() string                 { return "redacted" }
func (e deniedRequest) ErrorCode() string             { return "AccessDenied" }
func (e deniedRequest) ErrorMessage() string          { return "redacted" }
func (e deniedRequest) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e deniedRequest) HTTPStatusCode() int           { return 403 }
func (e deniedRequest) ServiceRequestID() string      { return string(e) }

// timingStoreError is a permanent timing write failure that matches target.
type timingStoreError struct{ target error }

func (e timingStoreError) Error() string        { return "timing write ended" }
func (e timingStoreError) Is(target error) bool { return target == e.target }

func TestSecondaryTimingFailureDoesNotRelabelPrimary(t *testing.T) {
	storage := func(operation, request string) error {
		return artifacts.ServiceFailure(context.Background(), "S3", operation, "runs/abcdefghijklmnop/key", deniedRequest(request))
	}
	for _, tc := range []struct {
		name     string
		primary  func() error
		timing   error
		reason   string
		deadline bool
		request  string
	}{
		{name: "typed primary with timing deadline", primary: func() error {
			return &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "output", Message: "private output directory could not be created"}
		}, timing: timingStoreError{context.DeadlineExceeded}, reason: "output_failed"},
		{name: "typed primary with timing cancellation", primary: func() error {
			return &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "output", Message: "private output directory could not be created"}
		}, timing: timingStoreError{context.Canceled}, reason: "output_failed"},
		{name: "joined primary keeps its storage cause", primary: func() error {
			// normalize joins a cause-free classification with the raw failure.
			return errors.Join(&reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "launch", Message: "provider completion manifest is missing"}, storage("GetObject", "primary-request"))
		}, timing: storage("PutObject", "timing-request"), reason: "launch_failed", request: "primary-request"},
		{name: "untyped deadline around classified cause", primary: func() error {
			return fmt.Errorf("stage ended: %w", errors.Join(context.DeadlineExceeded, &reviewer.Error{Classification: reviewer.TimedOut, Phase: "execution", Message: "native work timed out"}))
		}, timing: storage("PutObject", "timing-request"), reason: "stage_deadline", deadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, trace, err := telemetry.With(context.Background(), &failStore{err: tc.timing}, "bucket", "runs/abcdefghijklmnop/extract/timing")
			if err != nil {
				t.Fatal(err)
			}
			records := captureStageLogs(t)
			runErr := tc.primary()
			out := Outcome{Status: StatusFinalizerFailed}
			finishStageTrace(ctx, &out, &runErr, trace)
			describeStage(context.Background(), "extract", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
			if !errors.Is(runErr, tc.timing) || !out.DiagnosticsIncomplete {
				t.Fatalf("timing failure was not retained as secondary: %+v %v", out, runErr)
			}
			record := onlyRecord(t, records(), "stage_failure")
			if record["reason"] != tc.reason || record["deadline_exceeded"] != tc.deadline || record["cancelled"] != false {
				t.Fatalf("timing failure relabeled primary: %v", record)
			}
			if request, _ := record["service_request_id"].(string); request != tc.request {
				t.Fatalf("service metadata = %q, want primary %q: %v", request, tc.request, record)
			}
		})
	}
}

// Any secondary that WithSecondary declares, not only timing, is excluded from
// the primary's labels, however the join is wrapped or combined later.
func TestDeclaredSecondaryDoesNotRelabelPrimary(t *testing.T) {
	typed := func() error {
		return &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "output", Message: "private output directory could not be created"}
	}
	evidence := func() error {
		return artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/evidence", deniedRequest("evidence-request"))
	}
	for name, runErr := range map[string]error{
		"deadline secondary":       reviewer.WithSecondary(typed(), context.DeadlineExceeded),
		"cancellation secondary":   reviewer.WithSecondary(typed(), context.Canceled),
		"wrapped evidence failure": fmt.Errorf("commit: %w", reviewer.WithSecondary(typed(), evidence())),
		"inside an ordinary join":  errors.Join(typed(), reviewer.WithSecondary(errors.New("unauthored"), context.DeadlineExceeded), errors.New("other")),
	} {
		t.Run(name, func(t *testing.T) {
			records := captureStageLogs(t)
			out := Outcome{Status: StatusFinalizerFailed}
			describeStage(context.Background(), "extract", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
			record := onlyRecord(t, records(), "stage_failure")
			if record["reason"] != "output_failed" || record["deadline_exceeded"] != false || record["cancelled"] != false || record["service_request_id"] != nil {
				t.Fatalf("declared secondary relabeled primary: %v", record)
			}
		})
	}
}

// The documented exhausted-budget contract through the stage boundary: no
// upload, diagnostics_incomplete, and no deadline label on the stage.
func TestExhaustedTimingBudgetLeavesStageLabelsIntact(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed stage", true: "committed stage"}[committed], func(t *testing.T) {
			store := &memStore{objects: map[string][]byte{}}
			ctx := telemetry.WithDiagnosticDeadline(context.Background(), time.Now().Add(-time.Second))
			_, trace, err := telemetry.With(ctx, store, "bucket", "runs/abcdefghijklmnop/extract/timing")
			if err != nil {
				t.Fatal(err)
			}
			records := captureStageLogs(t)
			var runErr error
			out := Outcome{Status: StatusRecorded, Classification: "success"}
			if !committed {
				runErr = &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "output", Message: "private output directory could not be created"}
				out = Outcome{Status: StatusFinalizerFailed}
			}
			finishStageTrace(ctx, &out, &runErr, trace)
			describeStage(context.Background(), "extract", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
			if !out.DiagnosticsIncomplete || len(store.objects) != 0 || (runErr == nil) != committed {
				t.Fatalf("outcome=%+v err=%v uploads=%d", out, runErr, len(store.objects))
			}
			if committed {
				return
			}
			record := onlyRecord(t, records(), "stage_failure")
			if record["reason"] != "output_failed" || record["deadline_exceeded"] != false || record["diagnostics_incomplete"] != true {
				t.Fatalf("exhausted timing budget relabeled the stage: %v", record)
			}
		})
	}
}

func TestAuthResourceCorrelationUsesValidatedAttempt(t *testing.T) {
	attrs := StageLogAttrs([]byte(`{"provider":"codex","attempt_id":"codexattempt0001"}`))
	var attempt any
	for i := 0; i < len(attrs); i += 2 {
		if attrs[i] == "attempt_id" {
			attempt = attrs[i+1]
		}
	}
	if attempt != "codexattempt0001" {
		t.Fatalf("auth attempt missing: %v", attrs)
	}
}
