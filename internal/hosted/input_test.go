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
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestEncodeExecutionReusesExistingInput(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	first.RunID = "abcdefghijklmnop"
	settings := reviewsettings.Defaults()
	settings.Normalization = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	settings.Combination = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	first.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: 42, Settings: settings}
	raw1, err := EncodeExecution(context.Background(), first, store)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.NormalizationAttemptID = "otherattempt0001"
	raw2, err := EncodeExecution(context.Background(), second, store)
	if err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 || len(store.objects) != 1 || !bytes.Equal(raw1, raw2) {
		t.Fatalf("existing input was not reused puts=%d objects=%d", store.puts, len(store.objects))
	}
	var got ExecutionInput
	if err := json.Unmarshal(raw2, &got); err != nil || got.StoredInput == nil || got.Settings != nil {
		t.Fatalf("compact payload=%+v err=%v", got, err)
	}
	if got.StageAgents == nil || got.StageAgents.Normalization != "claude" || got.StageAgents.Combination != "codex" {
		t.Fatal("compact execution lost independent agent routing")
	}
	if bytes.Contains(raw2, []byte(`"path"`)) {
		t.Fatal("fixed-name input repeats its path")
	}
}

func TestEncodeExecutionRejectsExistingDescriptorFromAnotherOrigin(t *testing.T) {
	for _, field := range []string{"repository", "pull", "bucket", "automatic", "nested"} {
		t.Run(field, func(t *testing.T) {
			store := &recordingStore{objects: map[string][]byte{}}
			input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
			if err != nil {
				t.Fatal(err)
			}
			stored := input
			switch field {
			case "repository":
				stored.Repository = "another/repo"
			case "pull":
				stored.PullNumber++
			case "bucket":
				stored.Bucket = "another-bucket"
			case "automatic":
				stored.Automatic = !stored.Automatic
			case "nested":
				stored.StoredInput = &manifests.FixedObjectIdentity{}
			}
			body, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			key, err := artifacts.RunKey(input.RunID, cloudstage.StoredInputPath)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[key] = body
			want := "existing execution input does not match this delivery"
			if field == "nested" {
				want = "existing execution input nests a stored input reference"
			}
			if _, err := EncodeExecution(context.Background(), input, store); failure.Message(err) != want {
				t.Fatalf("conflicting descriptor error = %v, want %q", err, want)
			}
			if _, _, err := ReuseStoredExecution(context.Background(), store, input); failure.Message(err) != want {
				t.Fatalf("reuse of conflicting descriptor error = %v, want %q", err, want)
			}
		})
	}
}

func TestEncodeExecutionReusesInputAfterConditionalConflict(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}, conflict: true, missingGets: 2}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	first.RunID = "abcdefghijklmnop"
	raw1, err := EncodeExecution(context.Background(), first, store)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.NormalizationAttemptID = "otherattempt0001"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	raw2, err := EncodeExecution(ctx, second, store)
	if err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 || store.gets < 3 || len(store.objects) != 1 || !bytes.Equal(raw1, raw2) {
		t.Fatalf("conflict did not reuse winner puts=%d gets=%d objects=%d", store.puts, store.gets, len(store.objects))
	}
}

func TestEncodeExecutionWaitsForConflictingWriterWithoutTreatingDenialAsAbsence(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}, conflict: true}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	raw1, err := EncodeExecution(context.Background(), first, store)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.NormalizationAttemptID = "otherattempt0001"
	store.hidden = 2
	raw2, err := EncodeExecution(context.Background(), second, store)
	if err != nil || !bytes.Equal(raw1, raw2) || store.hidden != 0 {
		t.Fatalf("conflict under scoped listing did not reuse winner: err=%v hidden=%d", err, store.hidden)
	}
}

type recordingStore struct {
	objects     map[string][]byte
	puts        int
	gets        int
	conflict    bool
	missingGets int
	// hidden models a concurrent writer's object that is not yet visible under
	// prefix-scoped ListBucket: the probe reports it absent and GetObject is 403.
	hidden int
}

func (s *recordingStore) HeadBucket(context.Context, string) error { return nil }
func (s *recordingStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if s.hidden > 0 {
		s.hidden--
		return false, nil
	}
	_, ok := s.objects[key]
	return ok, nil
}
func (s *recordingStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	s.puts++
	if _, ok := s.objects[key]; ok {
		if s.conflict {
			return artifacts.ErrConditionalConflict
		}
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
	s.gets++
	if s.hidden > 0 {
		return 0, "", &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	}
	if s.missingGets > 0 {
		s.missingGets--
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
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
		snapshot, err := d.Resolve(42)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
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
	if _, err := NewExecutionInput(StartOptions{Automatic: true, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &over}); !errors.Is(err, reviewsettings.ErrTooManyReviewers) {
		t.Fatalf("over-limit roster created: %v", err)
	}
	stale := roster(reviewsettings.MaxEnabledReviewers)
	stale.Settings = &over
	rejected := &recordingStore{objects: map[string][]byte{}}
	_, err := EncodeExecution(context.Background(), stale, rejected)
	if !errors.Is(err, reviewsettings.ErrTooManyReviewers) || failure.Message(err) != "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings" {
		t.Fatalf("over-limit roster error = %v", err)
	}
	if rejected.puts != 0 || rejected.gets != 0 || len(rejected.objects) != 0 {
		t.Fatalf("over-limit roster touched storage: puts=%d gets=%d", rejected.puts, rejected.gets)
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

// A delivery input stored before the roster limit existed is refused on
// redelivery like a new one, instead of starting an over-limit workflow.
func TestReuseStoredExecutionRefusesInputStoredOverTheRosterLimit(t *testing.T) {
	d := reviewsettings.Empty()
	d.Defaults.Instances = []reviewsettings.Instance{}
	for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: fmt.Sprintf("codex-%02d", i), Label: "Codex", Provider: "codex", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}})
	}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	stored := ExecutionInput{Automatic: true, RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &snapshot}
	body, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	key, err := artifacts.RunKey(stored.RunID, cloudstage.StoredInputPath)
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingStore{objects: map[string][]byte{key: body}}
	probe := ExecutionInput{Automatic: true, RunID: stored.RunID, Repository: stored.Repository, PullNumber: stored.PullNumber, Bucket: stored.Bucket}
	raw, exists, err := ReuseStoredExecution(context.Background(), store, probe)
	if !exists || raw != nil || !errors.Is(err, reviewsettings.ErrTooManyReviewers) || failure.Message(err) != "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings" {
		t.Fatalf("raw=%s exists=%v err=%v", raw, exists, err)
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
			value.Field(i).SetString(string(manifests.ExtractionSkippedNativeFailure))
		default: // Step Functions error names, bounded by the join's safe-name check.
			value.Field(i).SetString(strings.Repeat("x", 128))
		}
	}
	return result
}

// Storage failures keep the allowlisted service diagnosis reachable, so the
// webhook can tell a redeliverable outage from a rejected input.
func TestStoredInputStorageFailuresNameTheStepAndKeepServiceDetails(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	denied := artifacts.ServiceFailure(context.Background(), "S3", "ListObjectsV2", "runs/x", &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw-service-text"})
	_, _, err = ReuseStoredExecution(context.Background(), &failingStore{recordingStore: recordingStore{objects: map[string][]byte{}}, existsErr: denied}, input)
	if details, ok := artifacts.ServiceDetails(err); failure.Message(err) != "existing execution input could not be checked" || !ok || details.Code != "AccessDenied" || strings.Contains(err.Error(), "raw-service-text") {
		t.Fatalf("existence failure = %v", err)
	}
	putDenied := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/x", &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw-service-text"})
	_, err = EncodeExecution(context.Background(), input, &failingStore{recordingStore: recordingStore{objects: map[string][]byte{}}, putErr: putDenied})
	if details, ok := artifacts.ServiceDetails(err); failure.Message(err) != "execution input could not be stored" || !ok || details.Operation != "PutObject" {
		t.Fatalf("store failure = %v", err)
	}
}

type failingStore struct {
	recordingStore
	existsErr, putErr error
}

func (s *failingStore) ExactObjectExists(context.Context, string, string) (bool, error) {
	return false, s.existsErr
}

func (s *failingStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha, contentType string) error {
	if s.putErr != nil {
		return s.putErr
	}
	return s.recordingStore.PutImmutable(ctx, bucket, key, body, size, sha, contentType)
}
