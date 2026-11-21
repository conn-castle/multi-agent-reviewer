package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type admissionStore struct {
	memStore
	conflict error
}

func (s *admissionStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if _, ok := s.objects[key]; ok {
		if s.conflict != nil {
			return s.conflict
		}
		return artifacts.ErrAlreadyExists
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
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
	return PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", NormalizationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}}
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
	assertAdmissionPhase(t, logs.Bytes(), "write_handoff", "failed")
	assertAdmissionPhase(t, logs.Bytes(), "verify_existing_handoff", "success")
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
	original := store.objects[key]
	store.objects[key] = []byte("conflicting-writer")
	logs.Reset()
	if _, err := Admit(ctx, raw, host); err == nil {
		t.Fatal("conditional conflict accepted different handoff bytes")
	}
	assertAdmissionPhase(t, logs.Bytes(), "write_handoff", "failed")
	assertAdmissionPhase(t, logs.Bytes(), "verify_existing_handoff", "failed")
	store.objects[key] = original
	for _, mutate := range []func(*PrepareRequest){func(r *PrepareRequest) { r.PullNumber++ }, func(r *PrepareRequest) { r.Automatic = false }, func(r *PrepareRequest) { r.Repository = "acme/other" }, func(r *PrepareRequest) { r.Admission = nil }} {
		changed := req
		mutate(&changed)
		if _, err := loadAdmission(ctx, store, changed); err == nil {
			t.Fatal("accepted a missing or mismatched handoff")
		}
	}
	store.objects[artifacts.RunPrefix(req.RunID)+"/admission.json"] = []byte("tampered")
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
				if i == 1 {
					assertAdmissionPhase(t, logs.Bytes(), "write_policy_result", "failed")
					assertAdmissionPhase(t, logs.Bytes(), "verify_existing_policy_result", "success")
				}
				req.Admission = &result.Handoff
				if _, err := loadAdmission(context.Background(), s, req); err == nil || !strings.Contains(err.Error(), "admission handoff does not match preparation") {
					t.Fatalf("rejected admission must fail validation: %v", err)
				}
			}
			policy := string(s.objects[artifacts.RunPrefix(req.RunID)+"/preparation.json"])
			if !strings.Contains(policy, "true") {
				t.Fatal("reporter policy artifact missing")
			}
			// Only a capped head is reported, with the checkpoint this decision saw.
			if strings.Contains(policy, `"checkpoint":{"ordinal":3,"head":"`+checkpoint.Head+`","base":"`+checkpoint.Base+`"}`) != (tc.reason == "review_limit_reached") {
				t.Fatalf("policy=%s", policy)
			}
		})
	}
}

func assertAdmissionPhase(t *testing.T, logs []byte, name, outcome string) {
	t.Helper()
	var events []telemetry.Event
	for _, line := range bytes.Split(logs, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record struct {
			Event telemetry.Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Event.Name == name && record.Event.Phase == "completed" {
			events = append(events, record.Event)
		}
	}
	if len(events) != 1 || events[0].Outcome != outcome {
		t.Fatalf("%s completion: got %+v, want one %s event", name, events, outcome)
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
				if !strings.Contains(logs.String(), `"name":"mint_github_token","phase":"started"`) || strings.Contains(logs.String(), `"msg":"admission_decision"`) {
					t.Fatalf("blocked dependency not visible: %s", logs.String())
				}
				if fail {
					return "", context.DeadlineExceeded
				}
				return "SENSITIVE_TOKEN", nil
			}, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: 42, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}, nil
			}}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "invocation-one"})
			var out AdmissionResult
			_, err := logctx.Lambda(func(ctx context.Context, event json.RawMessage) error {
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
			var found, decodeStarted bool
			var decisions int
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var r struct {
					Event      telemetry.Event `json:"event"`
					Message    string          `json:"msg"`
					Invocation string          `json:"lambda_request_id"`
					RunID      string          `json:"run_id"`
					Decision   string          `json:"decision"`
					Level      string          `json:"level"`
					Hash       string          `json:"handoff_sha256"`
				}
				if err := json.Unmarshal(line, &r); err != nil {
					t.Fatal(err)
				}
				if r.Message == "admission_received" {
					t.Fatalf("duplicate admission receipt: %s", line)
				}
				if r.Event.Name == "decode_input" && r.Event.Phase == "started" {
					decodeStarted = true
					if r.Event.RunID != "abcdefghijklmnop" {
						t.Fatalf("startup timing has no run identity: %s", line)
					}
				}
				if r.Event.Name == "mint_github_token" && r.Event.Phase == "completed" {
					found = true
					if r.Event.InvocationID != "invocation-one" || r.Event.RunID != "abcdefghijklmnop" || r.Event.DurationMS == nil || r.Event.DeadlineExceeded != fail {
						t.Fatalf("lost timing/diagnosis: %+v", r.Event)
					}
				}
				if r.Message == "admission_decision" {
					decisions++
					wantDecision, wantLevel := string(out.Decision), "INFO"
					if fail {
						wantDecision, wantLevel = "failed", "ERROR"
					}
					if r.Invocation != "invocation-one" || r.RunID != "abcdefghijklmnop" || r.Decision != wantDecision ||
						r.Level != wantLevel || !fail && r.Hash != out.Handoff.SHA256 {
						t.Fatalf("lost decision correlation or handoff: %s", line)
					}
				}
			}
			if !found || !decodeStarted || decisions != 1 {
				t.Fatal("missing startup, dependency completion, or unique decision")
			}
		})
	}
}

func TestAdmissionFailureDoesNotInventHandoff(t *testing.T) {
	want := errors.New("GitHub unavailable")
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	s := &admissionStore{}
	_, err := Admit(context.Background(), raw, Host{Store: s, Mint: func(context.Context, string, string, bool) (string, error) { return "", want }})
	if !errors.Is(err, want) || len(s.objects) != 0 {
		t.Fatal(err, s.objects)
	}
}

// integrityStore reads like the production S3 store: a retained object with
// different bytes is a MAR-authored ErrIntegrity failure, and an absent object
// is a not-found service failure, never an integrity failure.
type integrityStore struct {
	admissionStore
}

func (s *integrityStore) GetVerified(ctx context.Context, _, key string, dest io.Writer, size int64, sum string) error {
	s.mu.Lock()
	data, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return artifacts.ServiceFailure(ctx, "S3", "GetObject", key, stageServiceError{code: "NoSuchKey", status: 404})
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
	if _, ok := store.objects[artifacts.RunPrefix(req.RunID)+"/"+admissionPath]; ok {
		t.Fatal("inconsistent decision wrote a handoff")
	}
}

func TestAdmissionPolicyResultConflictFails(t *testing.T) {
	records := captureStageLogs(t)
	req := admissionRequest()
	req.Automatic = true
	raw, _ := json.Marshal(req)
	progress := &admissionProgress{err: reviewprogress.ErrDuplicate, saved: reviewprogress.Admission{Rejection: "duplicate_head", RunID: req.RunID, Automatic: true, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
	store := &integrityStore{admissionStore{conflict: artifacts.ErrConditionalConflict}}
	store.objects = map[string][]byte{artifacts.RunPrefix(req.RunID) + "/preparation.json": []byte(`{"duplicate_head":false,"review_limit_reached":true}`)}
	if _, err := Admit(context.Background(), raw, admissionHost(store, progress)); err == nil || !errors.Is(err, artifacts.ErrIntegrity) {
		t.Fatalf("conflicting policy result accepted: %v", err)
	}
	assertAdmissionFailure(t, records(), "verify_existing_policy_result", "existing policy result differs from this decision")
}

func TestAdmissionExistingHandoffConflictNamesTheDifference(t *testing.T) {
	records := captureStageLogs(t)
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	store := &integrityStore{admissionStore{conflict: artifacts.ErrConditionalConflict}}
	store.objects = map[string][]byte{artifacts.RunPrefix(req.RunID) + "/" + admissionPath: []byte("conflicting-writer")}
	if _, err := Admit(context.Background(), raw, admissionHost(store, &admissionProgress{})); err == nil {
		t.Fatal("conflicting handoff accepted")
	}
	assertAdmissionFailure(t, records(), "verify_existing_handoff", "existing admission handoff differs from this decision")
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
	response, err := logctxtest.Invoke(t, ctx, logctx.Lambda(func(ctx context.Context, raw json.RawMessage) (AdmissionResult, error) {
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
