package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type admissionStore struct {
	memStore
	conflict error
}

func (s *admissionStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	err := s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
	if errors.Is(err, artifacts.ErrAlreadyExists) && s.conflict != nil {
		return s.conflict
	}
	return err
}

type admissionProgress struct {
	reviewprogress.Store
	request reviewprogress.Request
	saved   reviewprogress.Admission
	err     error
	calls   int
}

func (p *admissionProgress) Admit(_ context.Context, r reviewprogress.Request) (reviewprogress.Admission, error) {
	p.calls++
	p.request = r
	if p.saved.RunID == "" {
		p.saved = reviewprogress.Admission{RunID: r.RunID, Head: r.Head, Base: r.Base, Automatic: r.Automatic, Ordinal: 1}
	}
	return p.saved, p.err
}
func admissionRequest() PrepareRequest {
	return PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", ConsolidationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}}
}

func TestAdmissionHandoffReusesSavedDecision(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := context.Background()
	store := &admissionStore{conflict: artifacts.ErrConditionalConflict}
	progress := &admissionProgress{}
	head := strings.Repeat("a", 40)
	host := Host{Store: store, Progress: progress, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
		return prepare.PullIdentity{RepositoryID: 42, Head: head, Base: strings.Repeat("b", 40)}, nil
	}}
	req := admissionRequest()
	req.Automatic = true
	raw, _ := json.Marshal(req)
	first, err := Admit(ctx, raw, host)
	if err != nil || first.Decision != "accepted" {
		t.Fatal(first, err)
	}
	encoded, err := json.Marshal(first)
	if err != nil || strings.Contains(string(encoded), `"path"`) {
		t.Fatal("fixed-name admission reference repeats a path", err)
	}
	head = strings.Repeat("c", 40)
	logs.Reset()
	retry, err := Admit(ctx, raw, host)
	if err != nil || retry != first {
		t.Fatalf("retry changed original handoff: %+v %v", retry, err)
	}
	req.Admission = &first.Handoff
	handoff, err := loadAdmission(ctx, store, req)
	if err != nil || handoff.Admission.Head != strings.Repeat("a", 40) {
		t.Fatal(handoff, err)
	}
	if progress.request.Limit != 2 || !progress.request.Automatic {
		t.Fatal(progress.request)
	}
	// A conditional conflict is only reusable when the retained bytes match.
	key := artifacts.RunPrefix(req.RunID) + "/admission.json"
	original := store.Objects[key]
	store.Objects[key] = []byte("conflicting-writer")
	logs.Reset()
	if _, err := Admit(ctx, raw, host); err == nil {
		t.Fatal("conditional conflict accepted different handoff bytes")
	}
	store.Objects[key] = original
	for _, mutate := range []func(*PrepareRequest){func(r *PrepareRequest) { r.PullNumber++ }, func(r *PrepareRequest) { r.Automatic = false }, func(r *PrepareRequest) { r.Repository = "acme/other" }, func(r *PrepareRequest) { r.Admission = nil }} {
		changed := req
		mutate(&changed)
		if _, err := loadAdmission(ctx, store, changed); err == nil {
			t.Fatal("accepted a missing or mismatched handoff")
		}
	}
	store.Objects[artifacts.RunPrefix(req.RunID)+"/admission.json"] = []byte("tampered")
	if _, err := loadAdmission(ctx, store, req); err == nil {
		t.Fatal("accepted corrupt handoff")
	}
}

func TestAdmissionSkipsAreDurableAndCannotPrepare(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, tc := range []struct {
		reason string
		err    error
	}{{"duplicate_head", reviewprogress.ErrDuplicate}, {"review_limit_reached", reviewprogress.ErrLimit}, {"no_changes", reviewprogress.ErrNoChanges}} {
		t.Run(tc.reason, func(t *testing.T) {
			req := admissionRequest()
			req.Automatic = true
			raw, _ := json.Marshal(req)
			checkpoint := &reviewprogress.Checkpoint{Ordinal: 3, Head: strings.Repeat("c", 40), Base: strings.Repeat("b", 40)}
			p := &admissionProgress{err: tc.err, saved: reviewprogress.Admission{Rejection: tc.reason, RunID: req.RunID, Automatic: true, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Checkpoint: checkpoint}}
			s := &admissionStore{conflict: artifacts.ErrConditionalConflict}
			h := Host{Store: s, Progress: p, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: 42, Head: p.saved.Head, Base: p.saved.Base}, nil
			}}
			for i := 0; i < 2; i++ {
				logs.Reset()
				result, err := Admit(context.Background(), raw, h)
				if err != nil || result.Decision != tc.reason {
					t.Fatal(result, err)
				}
				req.Admission = &result.Handoff
				if _, err := loadAdmission(context.Background(), s, req); err == nil || !strings.Contains(err.Error(), "admission handoff does not match preparation") {
					t.Fatalf("rejected admission must fail validation: %v", err)
				}
			}
			key := artifacts.RunPrefix(req.RunID) + "/" + AdmissionPath
			if len(s.Objects) != 1 {
				t.Fatalf("skipped admission wrote keys %v", slices.Sorted(maps.Keys(s.Objects)))
			}
			record, err := DecodeAdmissionRecord(s.Objects[key], req.RunID)
			if err != nil || record.Schema != AdmissionSchema || record.Admission.Rejection != tc.reason ||
				record.Admission.Head != p.saved.Head || !reflect.DeepEqual(record.Admission.Checkpoint, checkpoint) {
				t.Fatalf("invalid policy in admission: %+v, %v", record, err)
			}
		})
	}
}

func TestAdmissionFailureLogsSafeDiagnosis(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	want := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "SENSITIVE_RAW_SDK_MESSAGE"}
	_, err := Admit(context.Background(), raw, Host{Store: &admissionStore{}, Mint: func(context.Context, string, string, bool) (string, error) { return "", want }})
	if !errors.Is(err, want) {
		t.Fatal(err)
	}
	var admission *AdmissionFailure
	if !errors.As(err, &admission) || admission.Reason != "mint_github_token_failed" || strings.Contains(err.Error(), want.Message) {
		t.Fatalf("unsafe admission error: %v", err)
	}
	if strings.Contains(logs.String(), want.Message) || !strings.Contains(logs.String(), `"error_code":"AccessDeniedException"`) || !strings.Contains(logs.String(), `"operation":"mint_github_token"`) || !strings.Contains(logs.String(), `"decision":"failed"`) {
		t.Fatalf("unsafe or unactionable admission log: %s", logs.String())
	}
}

func TestInvalidAdmissionInputCannotBecomeLogCorrelation(t *testing.T) {
	records := captureStageLogs(t)
	req := admissionRequest()
	req.RunID = "PRIVATE_INVALID_RUN_ID"
	req.Repository = "PRIVATE_INVALID_REPOSITORY"
	raw, _ := json.Marshal(req)
	if _, err := Admit(context.Background(), raw, Host{}); err == nil {
		t.Fatal("invalid request accepted")
	}
	for _, record := range records() {
		if strings.Contains(fmt.Sprint(record), "PRIVATE_INVALID_") {
			t.Fatalf("unvalidated request copied into logs: %v", record)
		}
	}
	decision := onlyRecord(t, records(), "admission_decision")
	if decision["reason"] != "decode_input_failed" || decision["run_id"] != nil || decision["repository"] != "" {
		t.Fatalf("invalid identity not rejected: %v", decision)
	}
}

func TestAdmissionLogsInFlightDependencyAndCorrelatedResult(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "timeout"}[fail], func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "admission"))
			t.Cleanup(func() { slog.SetDefault(previous) })
			raw, _ := json.Marshal(admissionRequest())
			host := Host{Store: &admissionStore{}, Progress: &admissionProgress{}, Mint: func(context.Context, string, string, bool) (string, error) {
				if !strings.Contains(logs.String(), `"operation":"mint_github_token"`) || strings.Contains(logs.String(), `"msg":"admission_decision"`) {
					t.Fatalf("blocked dependency not visible: %s", logs.String())
				}
				if fail {
					return "", context.DeadlineExceeded
				}
				return "SENSITIVE_TOKEN", nil
			}, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				// A lookup that never returns must still leave its phase.
				if !strings.Contains(logs.String(), `"operation":"resolve_pull_request"`) {
					t.Fatalf("pull request lookup not visible: %s", logs.String())
				}
				return prepare.PullIdentity{RepositoryID: 42, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}, nil
			}}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "invocation-one"})
			var out AdmissionResult
			_, err := logctx.LambdaWithStart(func(ctx context.Context, event json.RawMessage) error {
				var err error
				out, err = Admit(ctx, event, host)
				return err
			}).Invoke(ctx, raw)
			if (err != nil) != fail {
				t.Fatal(out, err)
			}
			if strings.Contains(logs.String(), "SENSITIVE_TOKEN") {
				t.Fatal("leaked token")
			}
			var starts, decisions int
			for _, line := range decodeLogRecords(t, logs.Bytes()) {
				switch line["msg"] {
				case "stage_timing", "admission_received":
					t.Fatalf("redundant admission record: %v", line)
				case "work_phase":
					if line["operation"] == "invocation_start" {
						starts++
					}
				case "admission_decision":
					decisions++
					if line["lambda_request_id"] != "invocation-one" || line["run_id"] != "abcdefghijklmnop" ||
						line["decision"] != "failed" || line["level"] != "ERROR" || line["deadline_exceeded"] != true {
						t.Fatalf("lost failure correlation: %v", line)
					}
				}
			}
			if starts != 1 || fail && decisions != 1 || !fail && decisions != 0 {
				t.Fatalf("starts=%d decisions=%d: %s", starts, decisions, &logs)
			}
		})
	}
}

// A GitHub failure carries an authored detail of its own; the decision still
// writes each key once (decodeLogRecords rejects a repeated key).
func TestAdmissionGitHubFailureWritesEachKeyOnce(t *testing.T) {
	// The standard JSON handler writes every key it is given; the production
	// handler would hide a repeated key by keeping the first value.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	records := func() []map[string]any { return decodeLogRecords(t, logs.Bytes()) }
	raw, _ := json.Marshal(admissionRequest())
	host := admissionHost(&admissionStore{}, &admissionProgress{})
	host.ResolveIdentity = func(context.Context, string, string, int) (prepare.PullIdentity, error) {
		return prepare.PullIdentity{}, githubcli.HTTPFailure("GET", "repos/acme/widget/pulls/7", 502, nil, []byte(`{"message":"Server Error"}`), nil)
	}
	if _, err := Admit(context.Background(), raw, host); err == nil {
		t.Fatal("GitHub failure admitted the review")
	}
	record := onlyRecord(t, records(), "admission_decision")
	if record["operation"] != "resolve_pull_request" || record["detail"] == nil || record["detail"] == "" || record["github_failure"] == nil {
		t.Fatalf("admission failure record = %v", record)
	}
}

func TestAdmissionFailureDoesNotInventHandoff(t *testing.T) {
	want := errors.New("GitHub unavailable")
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	s := &admissionStore{}
	_, err := Admit(context.Background(), raw, Host{Store: s, Mint: func(context.Context, string, string, bool) (string, error) { return "", want }})
	if !errors.Is(err, want) || len(s.Objects) != 0 {
		t.Fatal(err, s.Objects)
	}
}

// integrityStore reads like the production S3 store: a retained object with
// different bytes is a MAR-authored ErrIntegrity failure, and an absent object
// is a not-found service failure, never an integrity failure.
type integrityStore struct {
	admissionStore
}

func (s *integrityStore) GetVerified(ctx context.Context, _, key string, dest io.Writer, size int64, sum string) error {
	data, ok := s.Lookup(key)
	if !ok {
		return artifacts.ServiceFailure(ctx, "S3", "GetObject", key, testevidence.APIError{Code: "NoSuchKey", Status: 404, RequestID: "request-456"})
	}
	if _, err := dest.Write(data); err != nil {
		return err
	}
	if gotSize, gotSum := artifacts.HashBytes(data); gotSize != size || gotSum != sum {
		return failure.Wrap("S3 object "+key+" failed checksum or size verification", artifacts.ErrIntegrity)
	}
	return nil
}

func admissionHost(store artifacts.Store, progress reviewprogress.Store) Host {
	return Host{Store: store, Progress: progress, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
		return prepare.PullIdentity{RepositoryID: 42, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}, nil
	}}
}

// assertAdmissionFailure checks the one admission_decision record names the
// failed operation and the MAR-authored detail at ERROR.
func assertAdmissionFailure(t *testing.T, records []map[string]any, operation, detail string) map[string]any {
	t.Helper()
	record := onlyRecord(t, records, "admission_decision")
	for key, want := range map[string]any{"level": "ERROR", "decision": "failed", "operation": operation, "detail": detail, "run_id": "abcdefghijklmnop"} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	if types, _ := record["error_types"].([]any); len(types) == 0 {
		t.Fatalf("missing error_types: %v", record)
	}
	return record
}

func TestAdmissionRejectsSettingsForAnotherRepository(t *testing.T) {
	records := captureStageLogs(t)
	settings, err := reviewsettings.Empty().Resolve(7)
	if err != nil {
		t.Fatal(err)
	}
	req := admissionRequest()
	req.Settings = &settings
	raw, _ := json.Marshal(req)
	progress := &admissionProgress{}
	if _, err := Admit(context.Background(), raw, admissionHost(&admissionStore{}, progress)); err == nil || err.Error() != "admission repository differs from settings" {
		t.Fatalf("err=%v", err)
	}
	if progress.calls != 0 {
		t.Fatal("settings for another repository were admitted")
	}
	assertAdmissionFailure(t, records(), "validate_settings", "admission repository differs from settings")
}

func TestAdmissionRejectsInconsistentStoredDecision(t *testing.T) {
	records := captureStageLogs(t)
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	// An accepted decision must carry an ordinal; a stored one without it is
	// inconsistent and must not become a handoff.
	progress := &admissionProgress{saved: reviewprogress.Admission{RunID: req.RunID, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
	store := &admissionStore{}
	if _, err := Admit(context.Background(), raw, admissionHost(store, progress)); err == nil {
		t.Fatal("inconsistent stored decision was accepted")
	}
	assertAdmissionFailure(t, records(), "validate_handoff", "stored admission decision is inconsistent")
	if _, ok := store.Objects[artifacts.RunPrefix(req.RunID)+"/"+AdmissionPath]; ok {
		t.Fatal("inconsistent decision wrote a handoff")
	}
}

func TestAdmissionExistingHandoffDistinguishesConflictingAndUnreadableRecords(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		objects      map[string][]byte
	}{
		{name: "conflicting decision", detail: "existing admission handoff differs from this decision",
			objects: map[string][]byte{"runs/abcdefghijklmnop/admission.json": []byte("conflicting-writer")}},
		{name: "unreadable decision", detail: "existing admission handoff could not be verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			raw, err := json.Marshal(admissionRequest())
			if err != nil {
				t.Fatal(err)
			}
			store := &failStore{memStore: memStore{Store: artifactstest.Store{Objects: tc.objects}}, err: artifacts.ErrConditionalConflict}
			if _, err := Admit(t.Context(), raw, admissionHost(store, &admissionProgress{})); err == nil {
				t.Fatal("unverified handoff accepted")
			}
			assertAdmissionFailure(t, records(), "verify_existing_handoff", tc.detail)
			for _, record := range records() {
				if record["msg"] == "service_failure" {
					t.Fatalf("unexpected duplicate diagnostic: %v", record)
				}
			}
		})
	}
}

func TestAdmissionWriteLogsSafeDiagnosis(t *testing.T) {
	const key = "runs/abcdefghijklmnop/admission.json"
	for _, tc := range []struct {
		name, code string
		status     int
		serviceLog bool
	}{
		{name: "access denied", code: "AccessDenied", status: 403},
		{name: "already logged", code: "SlowDown", status: 503, serviceLog: true},
		{name: "unavailable service fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := captureStageLogs(t)
			raw, err := json.Marshal(admissionRequest())
			if err != nil {
				t.Fatal(err)
			}
			var cause error = errors.New("PRIVATE_ADMISSION_ERROR")
			if tc.code != "" {
				cause = testevidence.APIError{Code: tc.code, Status: tc.status, RequestID: "request-456"}
			}
			writeErr := cause
			if tc.serviceLog {
				writeErr = artifacts.ServiceFailure(t.Context(), "S3", "PutObject", key, cause)
			}
			if _, err := Admit(t.Context(), raw, admissionHost(&failStore{err: writeErr}, &admissionProgress{})); !errors.Is(err, cause) {
				t.Fatalf("lost write error: %v", err)
			}
			rows := records()
			record := onlyRecord(t, rows, "admission_decision")
			if record["level"] != "ERROR" || record["run_id"] != "abcdefghijklmnop" || record["operation"] != "write_handoff" {
				t.Fatalf("admission decision: %v", record)
			}
			if tc.code == "" {
				if record["error_code"] != nil || record["service_request_id"] != nil || record["service_http_status"] != nil {
					t.Fatalf("unexpected service fields: %v", record)
				}
			} else if record["error_code"] != tc.code || record["service_request_id"] != "request-456" || record["service_http_status"] != float64(tc.status) {
				t.Fatalf("missing service diagnosis: %v", record)
			}
			if tc.serviceLog {
				onlyRecord(t, rows, "service_failure")
			}
			if strings.Contains(fmt.Sprint(rows), "PRIVATE_ADMISSION_ERROR") || strings.Contains(fmt.Sprint(rows), "PRIVATE_SDK_TEXT") {
				t.Fatalf("raw error leaked: %v", rows)
			}
		})
	}
}

// A stalled dependency ends at admission's own deadline, before the Lambda
// deadline, so the decision record still names the operation.
func TestAdmissionStallEndsBeforeLambdaDeadline(t *testing.T) {
	records := captureStageLogs(t)
	raw, _ := json.Marshal(admissionRequest())
	parent, cancel := context.WithTimeout(context.Background(), admissionDeadlineReserve+500*time.Millisecond)
	defer cancel()
	host := admissionHost(&admissionStore{}, &admissionProgress{})
	host.ResolveIdentity = func(ctx context.Context, _, _ string, _ int) (prepare.PullIdentity, error) {
		<-ctx.Done()
		return prepare.PullIdentity{}, ctx.Err()
	}
	_, err := Admit(parent, raw, host)
	if !errors.Is(err, context.DeadlineExceeded) || parent.Err() != nil {
		t.Fatalf("admission did not end before the Lambda deadline: err=%v parent=%v", err, parent.Err())
	}
	if err.Error() != "admission did not finish before its deadline" {
		t.Fatalf("deadline failure is not named: %v", err)
	}
	record := assertAdmissionFailure(t, records(), "resolve_pull_request", "admission did not finish before its deadline")
	if record["deadline_exceeded"] != true || record["deadline"] != "stage_deadline" {
		t.Fatalf("deadline not named: %v", record)
	}
}

func TestAdmissionLogBudget(t *testing.T) {
	logs := logbudgettest.Capture(t, "admission")
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	store := &admissionStore{}
	progress := &admissionProgress{}
	req := admissionRequest()
	req.Automatic = true
	host := Host{
		Store: store, Progress: progress, Mint: mintedToken,
		ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
			return prepare.PullIdentity{RepositoryID: 42, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}, nil
		},
	}
	response, err := logctxtest.Invoke(t, ctx, logctx.LambdaWithStart(func(ctx context.Context, raw json.RawMessage) (AdmissionResult, error) {
		return Admit(ctx, raw, host)
	}), req)
	var result AdmissionResult
	if err != nil || json.Unmarshal(response, &result) != nil || result.Decision != "accepted" || progress.calls != 1 {
		t.Fatalf("admission = %s, %v, calls = %d", response, err, progress.calls)
	}
	req.Admission = &result.Handoff
	if saved, err := loadAdmission(ctx, store, req); err != nil || saved.Admission.RunID != req.RunID {
		t.Fatalf("preparation could not load admission: %+v, %v", saved, err)
	}
	logbudgettest.Check(t, logbudget.Admission, logs.Bytes())
}

func TestDecodeAdmissionV2RejectsInvalidCheckpointAndDecision(t *testing.T) {
	const run = "abcdefghijklmnop"
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	record := func(checkpoint any, ordinal int, rejection string) []byte {
		t.Helper()
		admission := map[string]any{"run_id": run, "automatic": true, "ordinal": ordinal, "followups": 0,
			"head": head, "base": base, "checkpoint": checkpoint}
		if rejection != "" {
			admission["rejection"] = rejection
		}
		raw, err := json.Marshal(map[string]any{"schema_version": AdmissionSchema, "repository_id": 42,
			"input_sha256": strings.Repeat("c", 64), "admission": admission})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	valid := map[string]any{"ordinal": 1, "head": head, "base": base}
	if _, err := DecodeAdmissionRecord(record(valid, 2, ""), run); err != nil {
		t.Fatalf("valid checkpoint rejected: %v", err)
	}
	for _, tc := range []struct {
		name, rejection, want string
		ordinal               int
		checkpoint            any
	}{
		{"zero checkpoint ordinal", "", "admission record checkpoint is invalid", 2, map[string]any{"ordinal": 0, "head": head, "base": base}},
		{"non-hex checkpoint head", "", "admission record checkpoint is invalid", 2, map[string]any{"ordinal": 1, "head": strings.Repeat("x", 40), "base": base}},
		{"uppercase checkpoint head", "", "admission record checkpoint is invalid", 2, map[string]any{"ordinal": 1, "head": strings.Repeat("A", 40), "base": base}},
		{"missing checkpoint base", "", "admission record checkpoint is invalid", 2, map[string]any{"ordinal": 1, "head": head}},
		{"unknown checkpoint member", "", "admission record is invalid", 2, map[string]any{"ordinal": 1, "head": head, "base": base, "extra": true}},
		{"scalar checkpoint", "", "admission record is invalid", 2, 1},
		{"unknown rejection", "unexpected", "admission record decision is invalid", 0, valid},
		{"accepted without ordinal", "", "accepted admission record has no ordinal", 0, valid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeAdmissionRecord(record(tc.checkpoint, tc.ordinal, tc.rejection), run)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("admission refusal=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestAdmissionHandoffPersistsAndValidatesPullAuthor(t *testing.T) {
	ctx := context.Background()
	store := &admissionStore{}
	progress := &admissionProgress{}
	wantAuthor := prepare.PullAuthor{ID: 49699333, Login: "dependabot[bot]", Type: "Bot"}
	host := Host{
		Store:    store,
		Progress: progress,
		Mint:     func(context.Context, string, string, bool) (string, error) { return "synthetic", nil },
		ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
			return prepare.PullIdentity{
				RepositoryID: 42,
				Head:         strings.Repeat("a", 40),
				Base:         strings.Repeat("b", 40),
				Author:       &wantAuthor,
			}, nil
		},
	}
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	res, err := Admit(ctx, raw, host)
	if err != nil || res.Decision != "accepted" {
		t.Fatalf("Admit = %+v, %v", res, err)
	}
	req.Admission = &res.Handoff
	handoff, err := loadAdmission(ctx, store, req)
	if err != nil || handoff.Author == nil || *handoff.Author != wantAuthor {
		t.Fatalf("loaded handoff author = %+v, err=%v, want %+v", handoff.Author, err, wantAuthor)
	}

	// Reject invalid author IDs during DecodeAdmissionRecord.
	for _, badID := range []int64{0, -5, 9007199254740992} {
		bad := handoff
		bad.Author = &prepare.PullAuthor{ID: badID, Login: "alice", Type: "User"}
		badRaw, _ := json.Marshal(bad)
		if _, err := DecodeAdmissionRecord(badRaw, req.RunID); err == nil || err.Error() != "admission record author is invalid" {
			t.Fatalf("accepted invalid author id %d: %v", badID, err)
		}
	}
}
