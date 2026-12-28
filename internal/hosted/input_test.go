package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestEncodeExecutionRetainsCompactSchedule(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	first.RunID = "abcdefghijklmnop"
	settings := reviewsettings.Defaults()
	settings.Normalize = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	settings.Consolidate = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	first.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: 42, Settings: settings}
	raw1, err := EncodeExecution(context.Background(), first, store)
	if err != nil {
		t.Fatal(err)
	}
	// A later caller edit cannot change the settings already retained for this run.
	want, _ := json.Marshal(first)
	first.Settings.Settings.Normalize.Model = "edited-later"
	var got ExecutionInput
	if err := json.Unmarshal(raw1, &got); err != nil || got.StoredInput == nil || got.Settings != nil {
		t.Fatalf("compact payload=%+v err=%v", got, err)
	}
	if got.StageAgents == nil || got.StageAgents.Normalize != "claude" || got.StageAgents.Consolidate != "codex" {
		t.Fatal("compact execution lost independent agent routing")
	}
	var retained bytes.Buffer
	if err := store.GetVerified(context.Background(), first.Bucket, "runs/abcdefghijklmnop/execution-input.json", &retained, got.StoredInput.SizeBytes, got.StoredInput.SHA256); err != nil || retained.String() != string(want) {
		t.Fatalf("retained settings changed: %s err=%v", retained.String(), err)
	}
	if bytes.Contains(raw1, []byte(`"path"`)) {
		t.Fatal("fixed-name input repeats its path")
	}
}

type recordingStore struct {
	objects map[string][]byte
	puts    int
}

func (s *recordingStore) HeadBucket(context.Context, string) error { return nil }
func (s *recordingStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	s.puts++
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	raw, err := io.ReadAll(body)
	if err != nil || int64(len(raw)) != size {
		return errors.New("bad body")
	}
	_, got := artifacts.HashBytes(raw)
	if got != sha {
		return errors.New("bad digest")
	}
	s.objects[key] = append([]byte(nil), raw...)
	return nil
}
func (s *recordingStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sum string) error {
	body, ok := s.objects[key]
	if !ok {
		return errors.New("missing")
	}
	gotSize, gotSum := artifacts.HashBytes(body)
	if gotSize != size || gotSum != sum {
		return errors.New("identity mismatch")
	}
	_, err := dest.Write(body)
	return err
}
func (s *recordingStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = dest.Write(raw)
	size, sha := artifacts.HashBytes(raw)
	return size, sha, nil
}

// The Map merges one typed result per reviewer into the execution state, and
// the join runs only after every reviewer finished. The largest roster the
// settings allow must therefore still fit the Step Functions state limit once
// each branch result, admission handoff and review result has been merged at
// its maximum; one more enabled reviewer is refused before anything is stored.
func TestAdmittedRosterFitsWorkflowStateAfterWorstCaseResults(t *testing.T) {
	settings := func(n int) reviewsettings.Snapshot {
		d := reviewsettings.Empty()
		d.Defaults.Instances = []reviewsettings.Instance{}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("r%063d", i) // the longest valid instance ID
			d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: id, Label: "Antigravity", Provider: "antigravity", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gemini-3.8-flash-low", Reasoning: "low"}}})
		}
		return reviewsettings.Snapshot{RepositoryID: 42, Settings: d.Defaults}
	}
	roster := func(n int) ExecutionInput {
		snapshot := settings(n)
		input, err := NewExecutionInput(StartOptions{Automatic: true, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &snapshot})
		if err != nil {
			t.Fatal(err)
		}
		return input
	}
	// NewExecutionInput refuses an over-limit roster itself; EncodeExecution
	// also refuses an input built another way, for example before the limit.
	over := settings(reviewsettings.MaxEnabledReviewers + 1)
	for _, providers := range [][]string{nil, {"antigravity"}} { // an explicit selection does not bypass the limit
		if _, err := NewExecutionInput(StartOptions{Automatic: true, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &over, Providers: providers}); !errors.Is(err, reviewsettings.ErrTooManyReviewers) {
			t.Fatalf("over-limit roster created: providers=%v err=%v", providers, err)
		}
	}
	stale := roster(reviewsettings.MaxEnabledReviewers)
	stale.Settings = &over
	rejected := &recordingStore{objects: map[string][]byte{}}
	_, err := EncodeExecution(context.Background(), stale, rejected)
	if !errors.Is(err, reviewsettings.ErrTooManyReviewers) || failure.Message(err) != "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings" {
		t.Fatalf("over-limit roster error = %v", err)
	}
	if rejected.puts != 0 || len(rejected.objects) != 0 {
		t.Fatalf("over-limit roster touched storage: puts=%d", rejected.puts)
	}
	low := reviewsettings.MaxEnabledReviewers
	raw, err := EncodeExecution(context.Background(), roster(low), &recordingStore{objects: map[string][]byte{}})
	if err != nil {
		t.Fatal(err)
	}
	var admitted ExecutionInput
	if err := json.Unmarshal(raw, &admitted); err != nil || len(admitted.Providers) != low {
		t.Fatalf("admitted payload providers=%d err=%v", len(admitted.Providers), err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	results := make([]reviewstatus.BranchResult, 0, low)
	for _, p := range admitted.Providers {
		results = append(results, worstBranchResult(t, p))
	}
	handoff := manifests.FixedObjectIdentity{SizeBytes: artifacts.MaxManifestBytes, SHA256: strings.Repeat("f", 64)}
	state["admission_result"] = cloudstage.AdmissionResult{Decision: "review_limit_reached", Handoff: handoff}
	state["admission"] = handoff
	state["provider_results"] = results
	branch := worstBranchResult(t, admitted.Providers[0])
	state["review_result"] = reviewstatus.Result{RunID: admitted.RunID, Status: "completed", Conclusion: "action_required", Branch: &branch}
	merged, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) > 256<<10 {
		t.Fatalf("admitted roster of %d reaches a %d-byte workflow state", low, len(merged))
	}
	t.Logf("largest admitted roster %d reaches %d of %d bytes", low, len(merged), 256<<10)
}

// The state-quota guard still rejects a schedule whose worst-case state cannot
// fit, before anything is frozen, should a caller pass one without settings.
func TestEncodeExecutionRejectsScheduleOverStateQuotaBeforeStoring(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(input.Providers); i < 1500; i++ {
		input.Providers = append(input.Providers, cloudstage.ProviderWork{ReviewerID: fmt.Sprintf("r%063d", i), Provider: "antigravity", ProviderAttemptID: "abcdefghijklmnop"})
	}
	store := &recordingStore{objects: map[string][]byte{}}
	if _, err := EncodeExecution(context.Background(), input, store); failure.Message(err) != "reviewer schedule exceeds the Step Functions input payload quota; no reviewers were started" {
		t.Fatalf("oversized schedule error = %v", err)
	}
	if store.puts != 0 || len(store.objects) != 0 {
		t.Fatalf("oversized schedule was frozen before rejection: puts=%d", store.puts)
	}
}

// worstBranchResult fills every field of the reporting type at its maximum, so
// a field added to BranchResult is covered or fails here.
func worstBranchResult(t *testing.T, p cloudstage.ProviderWork) reviewstatus.BranchResult {
	t.Helper()
	var result reviewstatus.BranchResult
	value := reflect.ValueOf(&result).Elem()
	for i := 0; i < value.NumField(); i++ {
		field := value.Type().Field(i)
		if field.Type.Kind() != reflect.String {
			t.Fatalf("BranchResult.%s is not a string; extend the payload bound", field.Name)
		}
		switch strings.Split(field.Tag.Get("json"), ",")[0] {
		case "reviewer_id":
			value.Field(i).SetString(p.ReviewerKey())
		case "provider":
			value.Field(i).SetString(p.Provider)
		case "provider_attempt_id":
			value.Field(i).SetString(p.ProviderAttemptID)
		case "reconciliation":
			value.Field(i).SetString("unreconciled")
		case "extraction":
			value.Field(i).SetString(string(manifests.NormalizationSkippedNativeFailure))
		default: // Step Functions error names, bounded by the join's safe-name check.
			value.Field(i).SetString(strings.Repeat("x", 128))
		}
	}
	return result
}

// Descriptor writes preserve the safe storage diagnosis.
func TestStoredInputStorageFailuresNameTheStepAndKeepServiceDetails(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	putDenied := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/x", &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw-service-text"})
	_, err = EncodeExecution(context.Background(), input, &failingStore{recordingStore: recordingStore{objects: map[string][]byte{}}, putErr: putDenied})
	if details, ok := artifacts.ServiceDetails(err); failure.Message(err) != "execution input could not be stored" || !ok || details.Operation != "PutObject" {
		t.Fatalf("store failure = %v", err)
	}
}

type failingStore struct {
	recordingStore
	putErr error
}

func (s *failingStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha, contentType string) error {
	if s.putErr != nil {
		return s.putErr
	}
	return s.recordingStore.PutImmutable(ctx, bucket, key, body, size, sha, contentType)
}

func TestEncodeExecutionReportsImmutableWriteConflicts(t *testing.T) {
	for _, conflict := range []error{artifacts.ErrAlreadyExists, artifacts.ErrConditionalConflict} {
		t.Run(conflict.Error(), func(t *testing.T) {
			input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
			if err != nil {
				t.Fatal(err)
			}
			body, err := EncodeExecution(t.Context(), input, &failingStore{putErr: conflict})
			if body != nil || !errors.Is(err, conflict) || failure.Message(err) != "execution input could not be stored" {
				t.Fatalf("body=%q, error=%v", body, err)
			}
		})
	}
}
