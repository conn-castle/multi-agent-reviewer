package reviewprogress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// fakeAPI serves items by sort key and fails the configured operations.
type fakeAPI struct {
	items               map[string]string
	raw                 map[string]map[string]types.AttributeValue
	getErr, writeErr    error
	gets, transactCalls int
}

func (f *fakeAPI) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.gets++
	if f.getErr != nil {
		return nil, f.getErr
	}
	sk := in.Key["sk"].(*types.AttributeValueMemberS).Value
	if sk == maintenance.Control {
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
			"admission_open":  &types.AttributeValueMemberBOOL{Value: true},
			"admission_epoch": maintenance.N(0),
		}}, nil
	}
	if item, ok := f.raw[sk]; ok {
		return &dynamodb.GetItemOutput{Item: item}, nil
	}
	data, ok := f.items[sk]
	if !ok {
		return &dynamodb.GetItemOutput{}, nil
	}
	return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: data}}}, nil
}

func (f *fakeAPI) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	f.transactCalls++
	return nil, f.writeErr
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "reviewprogress"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func admissionRequest() Request {
	return Request{RepositoryID: 1, PullNumber: 2, RunID: "abcdefghijklmnop", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Automatic: true, Limit: 2}
}

// DynamoDB failures return MAR-authored text (the Lambda error message and
// Step Functions cause) with allowlisted service metadata, and log one
// correlated service_failure record without the SDK message.
func TestProgressServiceFailuresAreAuthoredAndSafe(t *testing.T) {
	secret := &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "PRIVATE_SDK_TEXT"}
	for _, tc := range []struct {
		name, message, operation string
		api                      *fakeAPI
	}{
		{name: "read", message: "review progress could not be read", operation: "GetItem", api: &fakeAPI{getErr: secret}},
		{name: "admit", message: "review admission could not be saved", operation: "TransactWriteItems", api: &fakeAPI{writeErr: secret}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop")
			_, err := DynamoStore{API: tc.api, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}.Admit(ctx, admissionRequest())
			if err == nil || err.Error() != tc.message || failure.Message(err) != tc.message || !errors.Is(err, ErrStorage) || errors.Is(err, ErrBusy) {
				t.Fatalf("err=%v", err)
			}
			d, ok := artifacts.ServiceDetails(err)
			if !ok || d.Service != "DynamoDB" || d.Operation != tc.operation || d.Code != "ProvisionedThroughputExceededException" {
				t.Fatalf("service details=%+v ok=%v", d, ok)
			}
			var record map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record); err != nil {
				t.Fatalf("want one JSON record: %q", logs.String())
			}
			if record["msg"] != "service_failure" || record["level"] != "ERROR" || record["aws_operation"] != tc.operation || record["key"] != "mar-progress" || record["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("record=%v", record)
			}
			if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("logged raw SDK text: %s", logs.String())
			}
		})
	}
}

func TestProgressCompletionWriteFailureIsAuthored(t *testing.T) {
	captureLogs(t)
	admitted := Admission{RunID: "abcdefghijklmnop", Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}
	raw, _ := json.Marshal(admitted)
	api := &fakeAPI{items: map[string]string{"1/2/run/abcdefghijklmnop": string(raw), "1/2/state": `{"revision":1,"ordinal":1}`}, writeErr: &smithy.GenericAPIError{Code: "InternalServerError", Message: "PRIVATE_SDK_TEXT"}}
	err := DynamoStore{API: api, Table: "mar-progress"}.Complete(context.Background(), 1, 2, admitted)
	if err == nil || err.Error() != "review checkpoint could not be saved" || !errors.Is(err, ErrStorage) || errors.Is(err, ErrNoMatchingAdmission) {
		t.Fatalf("err=%v", err)
	}
	if d, ok := artifacts.ServiceDetails(err); !ok || d.Code != "InternalServerError" {
		t.Fatalf("service details=%+v", d)
	}
}

func TestAdmitGivesUpAfter32Conflicts(t *testing.T) {
	api := &fakeAPI{items: map[string]string{}, writeErr: &types.TransactionConflictException{Message: aws.String("PRIVATE_SDK_TEXT")}}
	_, err := DynamoStore{API: api, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}.Admit(context.Background(), admissionRequest())
	if api.transactCalls != 32 || err == nil || err.Error() != "review admission remained busy; retry preparation" || !errors.Is(err, ErrBusy) || errors.Is(err, ErrStorage) {
		t.Fatalf("calls=%d err=%v", api.transactCalls, err)
	}
}

func TestAdmissionComparisonFailureDoesNotClaimReview(t *testing.T) {
	base, previous := strings.Repeat("b", 40), strings.Repeat("c", 40)
	api := &fakeAPI{items: map[string]string{"1/2/state": `{"revision":2,"ordinal":1,"initial":true,"checkpoint":{"ordinal":1,"head":"` + previous + `","base":"` + base + `"}}`}}
	req := admissionRequest()
	req.NoChanges = func(context.Context, string, string) (bool, error) {
		return false, errors.New("comparison unavailable")
	}
	_, err := (DynamoStore{API: api, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}).Admit(context.Background(), req)
	if err == nil || failure.Message(err) != "review changes could not be compared" || api.transactCalls != 0 {
		t.Fatalf("err=%v writes=%d", err, api.transactCalls)
	}
	req.Base = strings.Repeat("d", 40)
	if _, err := (DynamoStore{API: api, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}).Admit(context.Background(), req); err != nil || api.transactCalls != 1 {
		t.Fatalf("base change should get a full review: err=%v writes=%d", err, api.transactCalls)
	}
}

func TestCompleteGivesUpAfter32ConflictsAsBusy(t *testing.T) {
	admitted := Admission{RunID: "abcdefghijklmnop", Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}
	raw, _ := json.Marshal(admitted)
	api := &fakeAPI{items: map[string]string{"1/2/run/abcdefghijklmnop": string(raw), "1/2/state": `{"revision":1,"ordinal":1}`}, writeErr: &types.TransactionConflictException{Message: aws.String("PRIVATE_SDK_TEXT")}}
	err := DynamoStore{API: api, Table: "mar-progress"}.Complete(context.Background(), 1, 2, admitted)
	if api.transactCalls != 32 || err == nil || err.Error() != "review checkpoint remained busy; retry Publish" || !errors.Is(err, ErrBusy) {
		t.Fatalf("calls=%d err=%v", api.transactCalls, err)
	}
}

// A completion is refused as ErrNoMatchingAdmission, distinct from a storage
// failure, when its run was never admitted, was rejected, or admitted
// different commits.
func TestCompleteWithoutMatchingAdmission(t *testing.T) {
	admitted := Admission{RunID: "abcdefghijklmnop", Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}
	rejected := admitted
	rejected.Rejection = "duplicate_head"
	other := admitted
	other.Head = strings.Repeat("c", 40)
	for name, stored := range map[string]*Admission{"missing": nil, "rejected": &rejected, "different head": &other} {
		t.Run(name, func(t *testing.T) {
			items := map[string]string{}
			if stored != nil {
				raw, _ := json.Marshal(stored)
				items["1/2/run/abcdefghijklmnop"] = string(raw)
			}
			api := &fakeAPI{items: items}
			err := DynamoStore{API: api, Table: "mar-progress"}.Complete(context.Background(), 1, 2, admitted)
			if !errors.Is(err, ErrNoMatchingAdmission) || errors.Is(err, ErrStorage) || failure.Message(err) != "review completion has no matching admission" || api.transactCalls != 0 {
				t.Fatalf("err=%v writes=%d", err, api.transactCalls)
			}
		})
	}
}

func TestAdmitRejectsInvalidStoredProgress(t *testing.T) {
	for _, tc := range []struct{ name, data, message string }{
		{name: "unknown outcome", data: `{"rejection":"bogus","run_id":"abcdefghijklmnop"}`, message: "stored review admission outcome is invalid"},
		{name: "not JSON", data: `PRIVATE_NOT_JSON`, message: "review progress data is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPI{items: map[string]string{"1/2/run/abcdefghijklmnop": tc.data}}
			_, err := DynamoStore{API: api, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}.Admit(context.Background(), admissionRequest())
			if err == nil || err.Error() != tc.message || errors.Is(err, ErrDuplicate) || errors.Is(err, ErrLimit) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestAllowanceUpdateErrors(t *testing.T) {
	const run = "abcdefghijklmnop"
	runData := `{"run_id":"abcdefghijklmnop","ordinal":1,"automatic":true}`
	secret := &smithy.GenericAPIError{Code: "InternalServerError", Message: "PRIVATE_SDK_TEXT"}
	conflictErr := &types.TransactionConflictException{}
	runItem := func(marker types.AttributeValue) map[string]types.AttributeValue {
		item := map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: runData}}
		if marker != nil {
			item["allowance_released"] = marker
		}
		return item
	}

	for _, tc := range []struct {
		name      string
		call      func(DynamoStore) error
		api       *fakeAPI
		wantErr   error
		wantMsg   string
		wantCalls int
	}{
		{
			name:    "missing admission",
			call:    func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:     &fakeAPI{items: map[string]string{"1/2/state": `{"revision":1,"ordinal":1,"initial":true}`}},
			wantErr: ErrNoMatchingAdmission,
			wantMsg: "review allowance update has no matching admission",
		},
		{
			name:      "release storage failure",
			call:      func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:       &fakeAPI{items: map[string]string{"1/2/run/" + run: runData, "1/2/state": `{"revision":1,"ordinal":1,"initial":true}`}, writeErr: secret},
			wantErr:   ErrStorage,
			wantMsg:   "review allowance could not be released",
			wantCalls: 1,
		},
		{
			name:      "lock storage failure",
			call:      func(s DynamoStore) error { return s.LockAllowance(context.Background(), 1, 2, run) },
			api:       &fakeAPI{items: map[string]string{"1/2/run/" + run: runData}, writeErr: secret},
			wantErr:   ErrStorage,
			wantMsg:   "review allowance could not be locked",
			wantCalls: 1,
		},
		{
			name: "reclaim storage failure",
			call: func(s DynamoStore) error { return s.ReclaimAllowance(context.Background(), 1, 2, run) },
			api: &fakeAPI{
				items:    map[string]string{"1/2/state": `{"revision":2,"ordinal":1}`},
				raw:      map[string]map[string]types.AttributeValue{"1/2/run/" + run: runItem(&types.AttributeValueMemberBOOL{Value: true})},
				writeErr: secret,
			},
			wantErr:   ErrStorage,
			wantMsg:   "review allowance could not be reclaimed",
			wantCalls: 1,
		},
		{
			name:      "busy after 32 conflicts",
			call:      func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:       &fakeAPI{items: map[string]string{"1/2/run/" + run: runData, "1/2/state": `{"revision":1,"ordinal":1,"initial":true}`}, writeErr: conflictErr},
			wantErr:   ErrBusy,
			wantMsg:   "review allowance remained busy; retry pre-agent licensing",
			wantCalls: 32,
		},
		{
			name:    "invalid non-bool allowance_released",
			call:    func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:     &fakeAPI{raw: map[string]map[string]types.AttributeValue{"1/2/run/" + run: runItem(&types.AttributeValueMemberS{Value: "yes"})}},
			wantMsg: "review progress allowance state is invalid",
		},
		{
			name:    "release refuses empty slot state",
			call:    func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:     &fakeAPI{items: map[string]string{"1/2/run/" + run: runData, "1/2/state": `{"revision":2,"ordinal":1}`}},
			wantMsg: "review progress state has no automatic allowance to release",
		},
		{
			name:    "release refused after lock",
			call:    func(s DynamoStore) error { return s.ReleaseAllowance(context.Background(), 1, 2, run) },
			api:     &fakeAPI{raw: map[string]map[string]types.AttributeValue{"1/2/run/" + run: runItem(&types.AttributeValueMemberBOOL{Value: false})}},
			wantErr: ErrAllowanceLocked,
			wantMsg: ErrAllowanceLocked.Error(),
		},
		{
			name:    "lock refused after release",
			call:    func(s DynamoStore) error { return s.LockAllowance(context.Background(), 1, 2, run) },
			api:     &fakeAPI{raw: map[string]map[string]types.AttributeValue{"1/2/run/" + run: runItem(&types.AttributeValueMemberBOOL{Value: true})}},
			wantErr: ErrAllowanceReleased,
			wantMsg: ErrAllowanceReleased.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			err := tc.call(DynamoStore{API: tc.api, Table: "mar-progress"})
			if err == nil || failure.Message(err) != tc.wantMsg || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("err=%v, want %q", err, tc.wantMsg)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v does not match %v", err, tc.wantErr)
			}
			if tc.api.transactCalls != tc.wantCalls {
				t.Fatalf("transactCalls=%d, want %d", tc.api.transactCalls, tc.wantCalls)
			}
		})
	}
}
