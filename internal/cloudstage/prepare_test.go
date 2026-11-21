package cloudstage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

const storedPrepareRequest = `{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","stored_input":{"size_bytes":100,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`

func TestPrepareFailureNamesPhaseAndAuthoredReason(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	out, err := Prepare(context.Background(), []byte(storedPrepareRequest), Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) { return "token", nil }})
	if err == nil || out.Status != "prepare_failed" || out.Phase != "load_execution_input" || out.Message != "stored execution input could not be verified" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	record := onlyRecord(t, records(), "stage_failure")
	if record["level"] != "ERROR" || record["run_id"] != "abcdefghijklmnop" || record["phase"] != "load_execution_input" || record["message"] != "stored execution input could not be verified" {
		t.Fatalf("stage_failure=%v", record)
	}
	for _, r := range records() {
		if r["msg"] == "stage_deadline_ended_work" {
			t.Fatalf("a failure within the deadline was attributed to a deadline: %v", r)
		}
	}
}

func TestPrepareNamesTheBoundThatEndedWork(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	records := captureStageLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	store := &memStore{objects: map[string][]byte{}}
	// The task runtime stops the container (SIGTERM) while GitHub
	// credentials are being minted.
	_, err := Prepare(ctx, []byte(storedPrepareRequest), Host{Store: store, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
		cancel()
		return "", ctx.Err()
	}})
	if err == nil {
		t.Fatal("canceled preparation succeeded")
	}
	record := onlyRecord(t, records(), "stage_deadline_ended_work")
	if record["level"] != "ERROR" || record["stage"] != nil || record["deadline"] != "task_canceled" || record["run_id"] != "abcdefghijklmnop" || record["phase"] != "acquire_github_credentials" {
		t.Fatalf("deadline record=%v", record)
	}
}

// cancellingTimingStore ends the stage while a started-event timing write is
// in flight, so that secondary timing failure carries the stage's cause.
type cancellingTimingStore struct {
	*memStore
	cancel func()
}

func (s *cancellingTimingStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if strings.Contains(key, "/preparation/timing/") && bytes.Contains(data, []byte(`"name":"acquire_github_credentials","phase":"started"`)) {
		s.cancel()
		return io.ErrUnexpectedEOF
	}
	return s.memStore.PutImmutable(ctx, bucket, key, bytes.NewReader(data), size, sum, contentType)
}

func TestPrepareTimingSecondaryDoesNotClaimDeadlineEndedWork(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	records := captureStageLogs(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stageEnded := errors.New("stage ended")
	store := &cancellingTimingStore{memStore: &memStore{objects: map[string][]byte{}}, cancel: func() { cancel(stageEnded) }}
	refused := failure.New("installation token was refused")
	_, err := Prepare(ctx, []byte(storedPrepareRequest), Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) {
		return "", refused
	}})
	if !errors.Is(err, refused) || !errors.Is(err, stageEnded) {
		t.Fatalf("primary or timing secondary missing: %v", err)
	}
	for _, r := range records() {
		if r["msg"] == "stage_deadline_ended_work" {
			t.Fatalf("a timing secondary attributed a non-deadline failure to the deadline: %v", r)
		}
	}
}

func TestPrepareKeepsFailedPhaseForClassifiedErrorWithoutOne(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	minted := &reviewer.Error{Classification: reviewer.AuthenticationRequired, Message: "GitHub App credentials were rejected"}
	out, err := Prepare(context.Background(), []byte(storedPrepareRequest), Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) { return "", minted }})
	if err == nil || out.Phase != "acquire_github_credentials" || out.Message != minted.Message {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if record := onlyRecord(t, records(), "stage_failure"); record["phase"] != "acquire_github_credentials" || record["message"] != minted.Message {
		t.Fatalf("stage_failure=%v", record)
	}
}

// storeAdmission retains a valid accepted admission handoff for req and
// returns the Prepare request that references it.
func storeAdmission(t *testing.T, objects map[string][]byte, body func([]byte) []byte) []byte {
	t.Helper()
	req := admissionRequest()
	handoff := AdmissionHandoff{Schema: "admission.v1", InputSHA256: admissionInputHash(req), RepositoryID: 42, Admission: reviewprogress.Admission{RunID: req.RunID, Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
	encoded, err := json.Marshal(handoff)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(encoded)
	if body != nil {
		encoded = body(encoded)
	}
	objects[artifacts.RunPrefix(req.RunID)+"/"+admissionPath] = encoded
	req.Admission = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// stubSnapshot stands in for the git snapshot: it writes the prepared inputs
// into the work directory and returns their manifest.
func stubSnapshot(_ context.Context, r prepare.Request, _ prepare.Deps) (prepare.Result, error) {
	var list []prepare.Artifact
	for name, body := range map[string][]byte{"checkout.tar.gz": []byte("checkout"), "diff.patch": []byte("diff --git a/x b/x\n")} {
		if err := os.WriteFile(filepath.Join(r.WorkDir, name), body, 0o600); err != nil {
			return prepare.Result{}, err
		}
		size, sum := artifacts.HashBytes(body)
		list = append(list, prepare.Artifact{Path: name, SizeBytes: size, SHA256: sum})
	}
	manifest := prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: r.RunID, Artifacts: list}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return prepare.Result{}, err
	}
	size, sum := artifacts.HashBytes(raw)
	return prepare.Result{Manifest: manifest, ManifestBytes: raw, ManifestSize: size, ManifestSHA256: sum}, nil
}

func usePrepareWorkRoot(t *testing.T) {
	t.Helper()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	previous := prepareWorkRoot
	prepareWorkRoot = t.TempDir()
	t.Cleanup(func() { prepareWorkRoot = previous })
}

func mintedToken(context.Context, string, string, bool) (string, error) { return "synthetic", nil }

func TestPrepareSucceedsThroughSnapshotUpload(t *testing.T) {
	if prepareDeadline != logbudget.PreparationLimit {
		t.Fatalf("preparation work window is %s, budget assumes %s", prepareDeadline, logbudget.PreparationLimit)
	}
	usePrepareWorkRoot(t)
	logs := logbudgettest.Capture(t, "prepare", logctx.TaskARN, logbudget.TaskARN)
	records := func() []map[string]any { return decodeLogRecords(t, logs.Bytes()) }
	store := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, store.objects, nil)
	out, err := Prepare(context.Background(), raw, Host{Store: store, Mint: mintedToken, Prepare: stubSnapshot})
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" || out.Stage != "prepare" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	for _, name := range []string{"checkout.tar.gz", "diff.patch", "run-manifest.json"} {
		if _, ok := store.objects["runs/abcdefghijklmnop/"+name]; !ok {
			t.Fatalf("snapshot object %s was not uploaded", name)
		}
	}
	completion := onlyRecord(t, records(), "preparation_completion")
	if completion["level"] != "INFO" || completion["run_id"] != "abcdefghijklmnop" || completion["status"] != "recorded" {
		t.Fatalf("preparation completion = %v", completion)
	}
	if _, ok := completion["review_range"]; ok {
		t.Fatalf("absent scope was logged: %v", completion)
	}
	if got := string(store.objects["runs/abcdefghijklmnop/preparation.json"]); got != `{"duplicate_head":false,"review_limit_reached":false}` {
		t.Fatalf("preparation result=%q", got)
	}
	for _, record := range records() {
		if record["msg"] == "stage_failure" || record["level"] == "ERROR" {
			t.Fatalf("successful preparation logged a failure: %v", record)
		}
	}
	logbudgettest.Check(t, logbudget.PrepareTask, logs.Bytes())
}

// Each Prepare failure reaches the outcome and stage_failure as its phase and
// MAR-authored reason, never as the opaque "stage failed".
func TestPrepareReportsSpecificFailures(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	wrongScope := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"PRIVATE_TOKEN","expires_at":"2026-08-23T20:30:00Z","repository_selection":"all","repositories":[{"full_name":"acme/widget"}],"permissions":{"contents":"read","pull_requests":"read"}}`))
	}))
	defer wrongScope.Close()
	mintWrongScope := func(ctx context.Context, owner, repo string, _ bool) (string, error) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return "", err
		}
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
		client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: 1, InstallationID: 2}, APIURL: wrongScope.URL, Now: func() time.Time { return now }}
		return client.Mint(ctx, repo, string(pemKey))
	}
	for _, tc := range []struct {
		name, phase, message string
		store                func(map[string][]byte) artifacts.Store
		tamper               func([]byte) []byte
		mint                 func(context.Context, string, string, bool) (string, error)
		errIs                error
	}{
		{name: "rejected GitHub token scope", phase: "acquire_github_credentials", message: "GitHub installation token response scope is invalid", mint: mintWrongScope, errIs: githubapp.ErrMintResponse},
		{name: "tampered admission", phase: "verify_admission", message: "admission handoff failed integrity verification", errIs: artifacts.ErrIntegrity,
			tamper: func(b []byte) []byte { return bytes.Replace(b, []byte(`"ordinal":1`), []byte(`"ordinal":9`), 1) }},
		{name: "admission is not JSON", phase: "verify_admission", message: "admission handoff is invalid",
			tamper: func(b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) }},
		{name: "conflicting preparation result", phase: "write_preparation_result", message: "artifact runs/abcdefghijklmnop/preparation.json upload could not be reconciled", errIs: artifacts.ErrIntegrity,
			store: func(objects map[string][]byte) artifacts.Store {
				objects["runs/abcdefghijklmnop/preparation.json"] = []byte(`{"duplicate_head":true,"review_limit_reached":false}`)
				return &integrityStore{admissionStore{memStore: memStore{objects: objects}}}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usePrepareWorkRoot(t)
			records := captureStageLogs(t)
			objects := map[string][]byte{}
			raw := storeAdmission(t, objects, tc.tamper)
			var store artifacts.Store = &integrityStore{admissionStore{memStore: memStore{objects: objects}}}
			if tc.store != nil {
				store = tc.store(objects)
			}
			if tc.name == "admission is not JSON" {
				// Same bytes as retained, so only decoding can fail.
				body := objects[artifacts.RunPrefix("abcdefghijklmnop")+"/"+admissionPath]
				size, sum := artifacts.HashBytes(body)
				var req PrepareRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					t.Fatal(err)
				}
				req.Admission = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
				raw, _ = json.Marshal(req)
			}
			mint := tc.mint
			if mint == nil {
				mint = mintedToken
			}
			out, err := Prepare(context.Background(), raw, Host{Store: store, Mint: mint, Prepare: stubSnapshot})
			if err == nil || out.Status != "prepare_failed" || out.Phase != tc.phase || out.Message != tc.message {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if tc.errIs != nil && !errors.Is(err, tc.errIs) {
				t.Fatalf("cause lost: %v", err)
			}
			record := onlyRecord(t, records(), "stage_failure")
			if record["phase"] != tc.phase || record["message"] != tc.message || record["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("stage_failure=%v", record)
			}
			for _, line := range records() {
				if line["msg"] == "preparation_completion" {
					t.Fatalf("failed preparation logged completion: %v", line)
				}
			}
			if strings.Contains(fmt.Sprint(records()), "PRIVATE_TOKEN") {
				t.Fatal("GitHub response text escaped")
			}
		})
	}
}

func TestPrepareStageDeadlineIsNamed(t *testing.T) {
	usePrepareWorkRoot(t)
	previous := prepareDeadline
	prepareDeadline = 100 * time.Millisecond
	t.Cleanup(func() { prepareDeadline = previous })
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	raw := storeAdmission(t, store.objects, nil)
	out, err := Prepare(context.Background(), raw, Host{Store: store, Prepare: stubSnapshot, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}})
	if !errors.Is(err, context.DeadlineExceeded) || out.Phase != "acquire_github_credentials" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	record := onlyRecord(t, records(), "stage_deadline_ended_work")
	if record["level"] != "ERROR" || record["deadline"] != "stage_deadline" || record["phase"] != "acquire_github_credentials" || record["run_id"] != "abcdefghijklmnop" {
		t.Fatalf("deadline record=%v", record)
	}
}

type preparationMarkerStore struct {
	*admissionStore
	beforeMarker func()
}

func (s preparationMarkerStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if key == "runs/abcdefghijklmnop/preparation.json" {
		s.beforeMarker()
	}
	return s.admissionStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

func TestPreparationCompletionAfterMarkerWithKnownScope(t *testing.T) {
	for _, scope := range []string{"full", "incremental", "private unknown scope"} {
		t.Run(scope, func(t *testing.T) {
			usePrepareWorkRoot(t)
			records := captureStageLogs(t)
			objects := map[string][]byte{}
			raw := storeAdmission(t, objects, nil)
			store := preparationMarkerStore{&admissionStore{memStore: memStore{objects: objects}}, func() {
				for _, line := range records() {
					if line["msg"] == "preparation_completion" {
						t.Fatalf("completion preceded marker write: %v", line)
					}
				}
			}}
			var manifestBytes []byte
			snapshot := func(ctx context.Context, req prepare.Request, deps prepare.Deps) (prepare.Result, error) {
				p, err := stubSnapshot(ctx, req, deps)
				if err != nil {
					return p, err
				}
				p.Manifest.Repository = prepare.RepositoryIdentity{ID: req.RepositoryID, Owner: req.Owner, Name: req.Name}
				p.Manifest.PullRequest = req.PullNumber
				p.Manifest.SelectedReviewers = req.ReviewerIDs
				p.Manifest.Admission = req.Admission
				p.Manifest.HeadCommit, p.Manifest.BaseCommit = req.Admission.Head, req.Admission.Base
				p.Manifest.MergeBaseCommit = req.Admission.Base
				p.Manifest.PreparedAt = time.Now().UTC().Format(time.RFC3339)
				p.Manifest.ReviewRange = &prepare.ReviewRange{Scope: scope, BaseCommit: req.Admission.Base, Reason: "PRIVATE_SCOPE_REASON"}
				p.ManifestBytes, err = json.Marshal(p.Manifest)
				p.ManifestSize, p.ManifestSHA256 = artifacts.HashBytes(p.ManifestBytes)
				manifestBytes = p.ManifestBytes
				return p, err
			}
			ctx := logctx.With(t.Context(), logctx.LambdaRequestID, "preparation-test-invocation")
			out, err := Prepare(ctx, raw, Host{Store: store, Mint: mintedToken, Prepare: snapshot})
			const markerKey = "runs/abcdefghijklmnop/preparation.json"
			const expectedMarker = `{"duplicate_head":false,"review_limit_reached":false}`
			if err != nil || out.Status != "recorded" || string(objects[markerKey]) != expectedMarker ||
				!bytes.Equal(objects["runs/abcdefghijklmnop/run-manifest.json"], manifestBytes) {
				t.Fatalf("outcome=%+v error=%v marker=%q", out, err, objects[markerKey])
			}
			line := onlyRecord(t, records(), "preparation_completion")
			if line["lambda_request_id"] != "preparation-test-invocation" || line["level"] != "INFO" || line["status"] != "recorded" || line["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("preparation completion = %v", line)
			}
			if value, exists := line["review_range"]; scope == "private unknown scope" && exists || scope != "private unknown scope" && value != scope {
				t.Fatalf("review_range = %v for scope %q: %v", value, scope, line)
			}
			if strings.Contains(fmt.Sprint(line), "PRIVATE_SCOPE_REASON") {
				t.Fatalf("manifest reason appeared in completion: %v", line)
			}

			if scope == "full" {
				for _, hasMarker := range []bool{false, true} {
					replayObjects := make(map[string][]byte, len(objects))
					for key, data := range objects {
						if key != markerKey || hasMarker {
							replayObjects[key] = data
						}
					}
					replay := &admissionStore{memStore: memStore{objects: replayObjects}}
					if ok, err := ReplayPreparation(ctx, raw, Host{Store: replay}); err != nil || !ok || string(replayObjects[markerKey]) != expectedMarker {
						t.Fatalf("replay (existing marker %v): matched=%t error=%v marker=%q", hasMarker, ok, err, replayObjects[markerKey])
					}
					onlyRecord(t, records(), "preparation_completion")
				}
			}
		})
	}
}
