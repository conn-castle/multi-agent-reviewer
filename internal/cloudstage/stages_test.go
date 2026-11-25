package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestLocalCeilingLogDoesNotClaimOriginalHour(t *testing.T) {
	records := captureStageLogs(t)
	ctx, cancel := context.WithDeadlineCause(context.Background(), time.Now().Add(-time.Second), ErrLocalExecutionCeiling)
	defer cancel()
	logEndedDeadline(ctx, slog.LevelError)
	record := onlyRecord(t, records(), "stage_deadline_ended_work")
	if record["deadline"] != "local_execution_ceiling" || record["level"] != "ERROR" {
		t.Fatalf("local safety cap mislabeled: %v", record)
	}
}

func TestExecutionDeadlineValidationAllowanceDoesNotExtendWork(t *testing.T) {
	for _, remaining := range []time.Duration{time.Minute, time.Hour + time.Millisecond, time.Hour + 4900*time.Millisecond, time.Hour + 5*time.Second} {
		before := time.Now()
		original := before.Add(remaining)
		ctx, cancel, err := ExecutionContext(context.Background(), original.Format(time.RFC3339Nano))
		if err != nil {
			t.Fatalf("remaining=%s rejected: %v", remaining, err)
		}
		end, _ := ctx.Deadline()
		captured, ok := ExecutionBound(ctx)
		cancel()
		if !ok || !captured.Equal(original) || end.After(original) || end.After(time.Now().Add(time.Hour)) {
			t.Fatalf("remaining=%s original=%s captured=%s effective=%s", remaining, original, captured, end)
		}
	}
}

func TestExecutionDeadlineRejectsInvalidMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        reviewer.Classification
	}{
		{"beyond skew", time.Now().Add(time.Hour + 6*time.Second).Format(time.RFC3339Nano), reviewer.InvalidRequest},
		{"minute beyond hour", time.Now().Add(time.Hour + time.Minute).Format(time.RFC3339Nano), reviewer.InvalidRequest},
		{"two hours", time.Now().Add(2 * time.Hour).Format(time.RFC3339Nano), reviewer.InvalidRequest},
		{"year 3000", "3000-01-01T00:00:00Z", reviewer.InvalidRequest},
		{"malformed", "not-a-timestamp", reviewer.InvalidRequest},
		{"expired", time.Now().Add(-time.Second).Format(time.RFC3339Nano), reviewer.TimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel, err := ExecutionContext(context.Background(), tc.value)
			cancel()
			if reviewer.Classify(err) != tc.want {
				t.Fatalf("classification=%s error=%v", reviewer.Classify(err), err)
			}
			if _, ok := ExecutionBound(ctx); ok {
				t.Fatal("rejected metadata returned an active execution bound")
			}
			if tc.name == "beyond skew" || tc.name == "year 3000" {
				if message := reviewer.FailureMessage(err); !strings.Contains(message, "five-second clock skew allowance") || !strings.Contains(message, "verify") {
					t.Fatalf("validation failure is not actionable: %s", message)
				}
			}
		})
	}
}

func TestExecutionContextRetainsParentBoundAndCause(t *testing.T) {
	for _, cause := range []error{ErrExecutionDeadline, context.DeadlineExceeded, ErrLocalExecutionCeiling} {
		t.Run(cause.Error(), func(t *testing.T) {
			parentEnd := time.Now().Add(20 * time.Millisecond)
			parent, cancel := context.WithDeadlineCause(context.Background(), parentEnd, cause)
			defer cancel()
			if cause == ErrExecutionDeadline {
				var stop context.CancelFunc
				parent, stop = WithExecutionDeadline(parent, parentEnd)
				defer stop()
			}
			original := time.Now().Add(time.Hour)
			ctx, stop, err := ExecutionContext(parent, original.Format(time.RFC3339Nano))
			defer stop()
			captured, ok := ExecutionBound(ctx)
			want := original
			if cause == ErrExecutionDeadline {
				want = parentEnd
			}
			end, _ := ctx.Deadline()
			if err != nil || !ok || !captured.Equal(want) || !end.Equal(parentEnd) {
				t.Fatalf("original=%s captured=%s end=%s err=%v", original, captured, end, err)
			}
			<-ctx.Done()
			if !errors.Is(context.Cause(ctx), cause) {
				t.Fatalf("cause=%v want=%v", context.Cause(ctx), cause)
			}
		})
	}
}

func TestPrepareBoundsWorkAndReturnsMintFailure(t *testing.T) {
	want := errors.New("installation is unavailable")
	raw := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	called := false
	store := &memStore{objects: map[string][]byte{}}
	out, err := Prepare(context.Background(), raw, Host{Store: store, Mint: func(ctx context.Context, owner, repo string, publication bool) (string, error) {
		called = true
		deadline, ok := ctx.Deadline()
		// The stage deadline must fire before the 900 s Step Functions task
		// timeout, so the stage, not orchestration, names the cause. The task
		// clock also covers Fargate provisioning and image pull, so the
		// deadline must leave at least 2 minutes of the task timeout for
		// startup and the post-deadline evidence writes.
		if !ok || time.Until(deadline) > 900*time.Second-2*time.Minute || owner != "acme" || repo != "widget" || publication {
			t.Fatal("preparation did not bound a read-only repository token request")
		}
		return "", want
	}})
	if !called || !errors.Is(err, want) || out.Status != "prepare_failed" || out.Stage != "prepare" || out.Phase != "acquire_github_credentials" || out.Message != "stage failed" {
		t.Fatalf("outcome=%+v err=%v called=%v", out, err, called)
	}
	found := false
	for key, body := range store.objects {
		if strings.Contains(key, "/preparation/timing/") && bytes.Contains(body, []byte(`"name":"acquire_github_credentials"`)) && bytes.Contains(body, []byte(`"outcome":"failed"`)) {
			found = true
		}
		if bytes.Contains(body, []byte(want.Error())) {
			t.Fatal("retained opaque credential failure text")
		}
	}
	if !found {
		t.Fatal("credential failure has no durable phase evidence")
	}
}

func TestPrepareStartupFailuresHavePhaseEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, phase                                           string
		corruptInput, badMetadata, failedStorage, storedInput bool
	}{
		{name: "invalid request", phase: "decode_request", corruptInput: true},
		{name: "metadata unavailable", phase: "initialize_durable_timing", badMetadata: true},
		{name: "missing admission", phase: "verify_admission"},
		{name: "missing execution input", phase: "load_execution_input", storedInput: true},
		{name: "evidence store unavailable", phase: "verify_admission", failedStorage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			t.Setenv("GH_TOKEN", "")
			t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
			if tc.badMetadata {
				t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "invalid")
			}
			raw := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
			if tc.corruptInput {
				raw = []byte(`{"run_id":"abcdefghijklmnop"}`)
			}
			if tc.storedInput {
				raw = []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","stored_input":{"size_bytes":100,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`)
			}
			mem := &memStore{objects: map[string][]byte{}}
			var store artifacts.Store = mem
			if tc.failedStorage {
				store = &failStore{err: errors.New("PRIVATE_STORAGE_ERROR")}
			}
			out, err := Prepare(context.Background(), raw, Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) { return "PRIVATE_TOKEN", nil }})
			if err == nil || out.Classification == "success" {
				t.Fatalf("false success: %+v %v", out, err)
			}
			if (tc.failedStorage || tc.badMetadata) && !out.DiagnosticsIncomplete {
				t.Fatalf("lost diagnostics failure: %+v", out)
			}
			if tc.badMetadata && out.Message != "task timing metadata endpoint is invalid" {
				t.Fatalf("timing initialization failure is not specific: %+v", out)
			}
			lines := decodeLogRecords(t, logs.Bytes())
			record := onlyRecord(t, lines, "stage_failure")
			if record["level"] != "ERROR" || record["run_id"] != "abcdefghijklmnop" || record["phase"] != tc.phase || record["message"] == "" {
				t.Fatalf("uncorrelated stage failure: %v", record)
			}
			found := tc.corruptInput || tc.badMetadata || tc.failedStorage
			for key, body := range mem.objects {
				if !strings.Contains(key, "/preparation/timing/") {
					continue
				}
				var event telemetry.Event
				if json.Unmarshal(body, &event) == nil && event.Name == tc.phase && event.Phase == "completed" && event.Outcome == "failed" && event.RunID == "abcdefghijklmnop" {
					found = true
				}
				if bytes.Contains(body, []byte("PRIVATE_")) {
					t.Fatalf("unsafe stored phase evidence at %s", key)
				}
			}
			if !found || strings.Contains(logs.String(), "PRIVATE_") {
				t.Fatalf("missing/unsafe phase evidence: %s", logs.String())
			}
			if tc.badMetadata {
				// The operator record names the timing failure, not only the outcome.
				var failure map[string]any
				for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
					var record map[string]any
					if json.Unmarshal(line, &record) == nil && record["msg"] == "stage_failure" {
						failure = record
					}
				}
				for key, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "status": "prepare_failed", "phase": "initialize_durable_timing", "message": "task timing metadata endpoint is invalid", "diagnostics_incomplete": true} {
					if failure[key] != want {
						t.Fatalf("stage_failure %s=%v want %v in %v", key, failure[key], want, failure)
					}
				}
			}
		})
	}
}

type failStore struct {
	memStore
	err error
}

type stageServiceError struct {
	code   string
	status int
}

func (e stageServiceError) Error() string                 { return "redacted" }
func (e stageServiceError) ErrorCode() string             { return e.code }
func (e stageServiceError) ErrorMessage() string          { return "redacted" }
func (e stageServiceError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e stageServiceError) HTTPStatusCode() int           { return e.status }
func (e stageServiceError) ServiceRequestID() string      { return "request-456" }

type exactFailureStore struct {
	*memStore
	err error
}

func (s *exactFailureStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", s.err
}
func (s *exactFailureStore) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if strings.Contains(key, "/providers/") {
		if artifacts.IsNotFound(s.err) {
			return false, nil
		}
		return false, s.err
	}
	return s.memStore.ExactObjectExists(ctx, bucket, key)
}

type existingObjectStore struct{ memStore }

func (s *existingObjectStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return artifacts.ErrAlreadyExists
}

func (s *failStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return s.err
}

func TestWriteReportingHeadLogsSafeServiceDiagnosis(t *testing.T) {
	records := captureStageLogs(t)
	want := stageServiceError{code: "AccessDenied", status: 403}
	err := writeReportingHead(context.Background(), &failStore{err: want}, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40))
	if !errors.Is(err, want) {
		t.Fatalf("err=%v", err)
	}
	record := onlyRecord(t, records(), "review_status_head_write_failed")
	for key, value := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "key": "runs/abcdefghijklmnop/head.json", "error_code": "AccessDenied", "service_http_status": float64(403), "service_request_id": "request-456", "transport": "service"} {
		if record[key] != value {
			t.Fatalf("%s=%v want %v in %v", key, record[key], value, record)
		}
	}
	if strings.Contains(fmt.Sprint(records()), "redacted") {
		t.Fatalf("logged raw SDK text: %v", records())
	}
}

func TestWriteReportingHeadSuccessIsSilent(t *testing.T) {
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	if err := writeReportingHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if got := records(); len(got) != 0 {
		t.Fatalf("logs=%v", got)
	}
	body, ok := store.objects["runs/abcdefghijklmnop/head.json"]
	if !ok || !bytes.Contains(body, []byte(`"head_commit"`)) {
		t.Fatalf("head.json=%q ok=%v", body, ok)
	}
}

func TestWriteReportingHeadTreatsIdenticalObjectAsSuccess(t *testing.T) {
	records := captureStageLogs(t)
	head := strings.Repeat("a", 40)
	body := []byte(fmt.Sprintf(`{"head_commit":%q}`, head))
	store := &existingObjectStore{memStore: memStore{objects: map[string][]byte{"runs/abcdefghijklmnop/head.json": body}}}
	if err := writeReportingHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", head); err != nil {
		t.Fatal(err)
	}
	if got := records(); len(got) != 0 {
		t.Fatalf("logs=%v", got)
	}
}

func TestCreatePrepareWorkDirIsOwnerOnlyAndPreservesCause(t *testing.T) {
	root := t.TempDir()
	dir, err := createPrepareWorkDir(root)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("perm=%o", info.Mode().Perm())
	}
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = createPrepareWorkDir(blocked)
	if err == nil || !strings.Contains(err.Error(), "run directory could not be created") {
		t.Fatalf("err=%v", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("cause was not preserved: %v", err)
	}
}

func TestCreatePrepareWorkDirRejectsExistingDirectory(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "prepare")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	_, err = createPrepareWorkDir(root)
	if err == nil || !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "run directory could not be created") {
		t.Fatalf("err=%v", err)
	}
	after, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("existing directory was modified: before=%s after=%s", before.Mode(), after.Mode())
	}
}

func TestConsolidateAllFailedSkipsNativeWork(t *testing.T) {
	useTaskWorkRoot(t)
	store := &memStore{objects: map[string][]byte{}}
	manifest := stage.NewProviderManifest("abcdefghijklmnop", "codex", "codexattempt0001", "gpt-5.6-luna", "low", stringsRepeat("a", 64), 1, time.Now().UTC())
	manifest.Outcome = "failed"
	manifest.Classification = string(reviewer.AuthenticationRequired)
	manifest.CompletedAt = manifest.StartedAt
	manifest.CheckoutIntegrity = "unknown"
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", body)
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	records := captureStageLogs(t)
	out, err := Consolidate(context.Background(), raw, Host{Store: store, Schemas: repoSchemas})
	if err != nil || out.Status != StatusNoop {
		t.Fatalf("outcome=%+v err=%v objects=%d", out, err, len(store.objects))
	}
	// Each reviewer's own failure is a Warning because its siblings can still
	// group. When none succeeded the review failed as a whole: this is the one
	// Error that says so. The skip decision itself is the Info work_skipped.
	if record := onlyRecord(t, records(), "normalization_completion"); record["level"] != "ERROR" || record["outcome"] != "skipped" || record["committed"] != false || record["run_id"] != "abcdefghijklmnop" {
		t.Fatalf("normalization_completion=%v", record)
	}
	for key := range store.objects {
		if !strings.Contains(key, "/timing/") && !strings.Contains(key, "/providers/") {
			t.Fatalf("skipped normalization wrote a result: %s", key)
		}
	}
}

func TestConsolidateMissingCompletionFailsWithoutWriting(t *testing.T) {
	useTaskWorkRoot(t)
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	store := &memStore{objects: map[string][]byte{}}
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Consolidate(context.Background(), raw, Host{Store: store, Schemas: repoSchemas})
	if err == nil || out.Status != "normalize_failed" || out.Stage != "normalize" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if !strings.Contains(logs.String(), `"operation":"hydrate_grouping_input"`) || strings.Contains(logs.String(), `"msg":"stage_timing"`) {
		t.Fatalf("wrong Consolidate phases: %s", &logs)
	}
	record := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "normalization_completion")
	if record["level"] != "ERROR" || record["committed"] != false || record["normalization_attempt_id"] != "aggregatenorm000" || record["classification"] == "" {
		t.Fatalf("uncommitted normalization_completion=%v", record)
	}
	found := false
	for key, body := range store.objects {
		if !strings.Contains(key, "/timing/") {
			t.Fatalf("missing input produced a result: %s", key)
		}
		var event telemetry.Event
		if json.Unmarshal(body, &event) == nil && event.Name == "download_provider_results" && event.Phase == "completed" && event.RunID == "abcdefghijklmnop" && event.Outcome == "failed" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing durable download failure correlation")
	}
}

func TestConsolidatePreservesMissingDeniedAndCorruptProviderDiagnostics(t *testing.T) {
	useTaskWorkRoot(t)
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	for _, tc := range []struct {
		name  string
		store artifacts.Store
		want  string
	}{
		{name: "missing", store: &exactFailureStore{memStore: &memStore{objects: map[string][]byte{}}, err: artifacts.ServiceFailure(context.Background(), "S3", "GetObject", "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", stageServiceError{code: "NoSuchKey", status: 404})}, want: "provider completion manifest is missing"},
		{name: "denied", store: &exactFailureStore{memStore: &memStore{objects: map[string][]byte{}}, err: artifacts.ServiceFailure(context.Background(), "S3", "GetObject", "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", stageServiceError{code: "AccessDenied", status: 403})}, want: "code=AccessDenied http_status=403 request_id=request-456"},
		{name: "corrupt", store: func() artifacts.Store {
			s := &memStore{objects: map[string][]byte{}}
			put(s, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", []byte("not-json"))
			return s
		}(), want: "provider completion manifest is corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Consolidate(context.Background(), raw, Host{Store: tc.store, Schemas: repoSchemas})
			if err == nil || out.Status != "normalize_failed" || !strings.Contains(out.Message, tc.want) {
				t.Fatalf("outcome=%+v err=%v want=%q", out, err, tc.want)
			}
		})
	}
}

func TestHandoffFailureIsLaunchFailure(t *testing.T) {
	err := HandOffReadableTree(t.TempDir() + "/missing")
	if reviewer.Classify(err) != reviewer.LaunchFailed {
		t.Fatalf("handoff failure misclassified: %v", err)
	}
}

func TestWriteReportingHeadDistinguishesConflictFromUnreadableHead(t *testing.T) {
	head := strings.Repeat("a", 40)
	key := "runs/abcdefghijklmnop/head.json"
	for _, tc := range []struct {
		name, reason, detail string
		objects              map[string][]byte
	}{
		{name: "different head", reason: "head_conflict", detail: "reporting head already records a different commit", objects: map[string][]byte{key: []byte(fmt.Sprintf(`{"head_commit":%q}`, strings.Repeat("c", 40)))}},
		{name: "unreadable head", reason: "existing_head_unreadable", detail: "existing reporting head could not be read", objects: map[string][]byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			store := &existingObjectStore{memStore: memStore{objects: tc.objects}}
			err := writeReportingHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", head)
			if err == nil || reviewer.FailureMessage(err) != tc.detail {
				t.Fatalf("err=%v", err)
			}
			record := onlyRecord(t, records(), "review_status_head_write_failed")
			if record["level"] != "ERROR" || record["reason"] != tc.reason || record["detail"] != tc.detail || record["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("record=%v", record)
			}
			for _, r := range records() {
				if r["msg"] == "service_failure" {
					t.Fatalf("a non-service failure was logged as service_failure: %v", r)
				}
			}
		})
	}
}

// A store failure already logged as service_failure is not logged again.
func TestWriteReportingHeadLogsStoreFailureOnce(t *testing.T) {
	records := captureStageLogs(t)
	stored := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/head.json", stageServiceError{code: "SlowDown", status: 503})
	err := writeReportingHead(context.Background(), &failStore{err: stored}, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40))
	if d, ok := artifacts.ServiceDetails(err); !ok || d.Operation != "PutObject" || d.Code != "SlowDown" {
		t.Fatalf("err=%v details=%+v", err, d)
	}
	onlyRecord(t, records(), "service_failure")
	if record := onlyRecord(t, records(), "review_status_head_write_failed"); record["reason"] != "write_failed" || record["error_code"] != "SlowDown" || record["service_http_status"] != float64(503) {
		t.Fatalf("record=%v", record)
	}
}

// PR #180 review: a head write failure without a service answer leaves the
// stored "unavailable" placeholders out of the line, as every other line does.
func TestWriteReportingHeadOmitsUnavailableServiceFields(t *testing.T) {
	records := captureStageLogs(t)
	if err := writeReportingHead(context.Background(), &failStore{err: errors.New("PRIVATE transport text")}, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40)); err == nil {
		t.Fatal("failed head write succeeded")
	}
	record := onlyRecord(t, records(), "review_status_head_write_failed")
	if record["aws_service"] != "S3" || record["aws_operation"] != "RetainReportingHead" || record["transport"] != "service" {
		t.Fatalf("head write failure lost its service: %v", record)
	}
	for _, key := range []string{"error_code", "service_request_id", "service_http_status"} {
		if value, present := record[key]; present {
			t.Fatalf("%s=%v written without a service value: %v", key, value, record)
		}
	}
	if strings.Contains(fmt.Sprint(records()), "PRIVATE") || strings.Contains(fmt.Sprint(records()), "unavailable") {
		t.Fatalf("head write failure leaked text or a placeholder: %v", records())
	}
}

func TestExecutionContextAttributesLocalCeilingWhenItExpiresFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		original := started.Add(time.Hour + time.Second)
		ctx, stop, err := ExecutionContext(context.Background(), original.Format(time.RFC3339Nano))
		defer stop()
		if err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		if time.Since(started) != time.Hour || context.Cause(ctx) != ErrLocalExecutionCeiling ||
			logctx.StopReason(ctx) != "local_execution_ceiling" {
			t.Fatalf("local ceiling changed: elapsed=%v cause=%v reason=%q", time.Since(started), context.Cause(ctx), logctx.StopReason(ctx))
		}
	})
}
