package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestPrepareBoundsWorkAndReturnsMintFailure(t *testing.T) {
	want := errors.New("installation is unavailable")
	raw := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	called := false
	store := &memStore{objects: map[string][]byte{}}
	out, err := Prepare(context.Background(), raw, Host{Store: store, Mint: func(ctx context.Context, owner, repo string, publication bool) (string, error) {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 30*time.Minute || owner != "acme" || repo != "widget" || publication {
			t.Fatal("preparation did not bound a read-only repository token request")
		}
		return "", want
	}})
	if !called || !errors.Is(err, want) || out.Status != "prepare_failed" || out.Stage != "prepare" {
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
			var store artifacts.Store = &memStore{objects: map[string][]byte{}}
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
			found := false
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var record struct {
					Event telemetry.Event `json:"event"`
				}
				if json.Unmarshal(line, &record) == nil && record.Event.Name == tc.phase && record.Event.Phase == "completed" && record.Event.Outcome == "failed" && record.Event.RunID == "abcdefghijklmnop" {
					found = true
				}
			}
			if !found || strings.Contains(logs.String(), "PRIVATE_") {
				t.Fatalf("missing/unsafe phase evidence: %s", logs.String())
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

type existingObjectStore struct{ memStore }

func (s *existingObjectStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return artifacts.ErrAlreadyExists
}

func (s *failStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return s.err
}

func TestWriteReportingHeadLogsSafeServiceDiagnosis(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	want := &smithy.GenericAPIError{Code: "AccessDenied", Message: "SENSITIVE_RAW_SDK_MESSAGE"}
	err := writeReportingHead(context.Background(), &failStore{err: want}, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40))
	got := logs.String()
	if !errors.Is(err, want) {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(got, "ERROR review_status_head_write_failed") || !strings.Contains(got, "abcdefghijklmnop") || !strings.Contains(got, "AccessDenied") || strings.Contains(got, want.Message) {
		t.Fatalf("log=%q", got)
	}
}

func TestWriteReportingHeadSuccessIsSilent(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	store := &memStore{objects: map[string][]byte{}}
	if err := writeReportingHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "ERROR") {
		t.Fatalf("log=%q", logs.String())
	}
	body, ok := store.objects["runs/abcdefghijklmnop/head.json"]
	if !ok || !bytes.Contains(body, []byte(`"head_commit"`)) {
		t.Fatalf("head.json=%q ok=%v", body, ok)
	}
}

func TestWriteReportingHeadTreatsIdenticalObjectAsSuccess(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	head := strings.Repeat("a", 40)
	body := []byte(fmt.Sprintf(`{"head_commit":%q}`, head))
	store := &existingObjectStore{memStore: memStore{objects: map[string][]byte{"runs/abcdefghijklmnop/head.json": body}}}
	if err := writeReportingHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", head); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "ERROR") {
		t.Fatalf("log=%q", logs.String())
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

func TestNormalizeAllFailedSkipsNativeWork(t *testing.T) {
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
	out, err := Normalize(context.Background(), raw, Host{Store: store})
	if err != nil || out.Status != StatusNoop {
		t.Fatalf("outcome=%+v err=%v objects=%d", out, err, len(store.objects))
	}
	for key := range store.objects {
		if !strings.Contains(key, "/timing/") && !strings.Contains(key, "/providers/") {
			t.Fatalf("skipped normalization wrote a result: %s", key)
		}
	}
}

func TestNormalizeMissingCompletionFailsWithoutWriting(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	store := &memStore{objects: map[string][]byte{}}
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Normalize(context.Background(), raw, Host{Store: store})
	if err == nil || out.Status != "normalize_failed" || out.Stage != "normalize" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	for _, phase := range []string{"open_store", "hydrate_input", "download_provider_results"} {
		if !strings.Contains(logs.String(), `"name":"`+phase+`"`) {
			t.Fatalf("missing diagnostic phase %s", phase)
		}
	}
	if !strings.Contains(logs.String(), `"run_id":"abcdefghijklmnop"`) || !strings.Contains(logs.String(), `"outcome":"failed"`) {
		t.Fatal("missing failure correlation")
	}
	for key := range store.objects {
		if !strings.Contains(key, "/timing/") {
			t.Fatalf("missing input produced a result: %s", key)
		}
	}
}

func TestNormalizePreservesMissingDeniedAndCorruptProviderDiagnostics(t *testing.T) {
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	for _, tc := range []struct {
		name  string
		store artifacts.Store
		want  string
	}{
		{name: "missing", store: &exactFailureStore{memStore: &memStore{objects: map[string][]byte{}}, err: artifacts.ServiceFailure("S3", "GetObject", "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", stageServiceError{code: "NoSuchKey", status: 404})}, want: "code=NoSuchKey http_status=404 request_id=request-456"},
		{name: "denied", store: &exactFailureStore{memStore: &memStore{objects: map[string][]byte{}}, err: artifacts.ServiceFailure("S3", "GetObject", "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", stageServiceError{code: "AccessDenied", status: 403})}, want: "code=AccessDenied http_status=403 request_id=request-456"},
		{name: "corrupt", store: func() artifacts.Store {
			s := &memStore{objects: map[string][]byte{}}
			put(s, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", []byte("not-json"))
			return s
		}(), want: "provider completion manifest is corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Normalize(context.Background(), raw, Host{Store: tc.store})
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
