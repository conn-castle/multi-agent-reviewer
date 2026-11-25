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
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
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
	_, err := Prepare(ctx, storeAdmission(t, store.objects, nil), Host{Store: store, Mint: func(ctx context.Context, _, _ string, _ bool) (string, error) {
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

func TestPrepareKeepsFailedPhaseForClassifiedErrorWithoutOne(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	records := captureStageLogs(t)
	store := &memStore{objects: map[string][]byte{}}
	minted := &reviewer.Error{Classification: reviewer.AuthenticationRequired, Message: "GitHub App credentials were rejected"}
	out, err := Prepare(context.Background(), storeAdmission(t, store.objects, nil), Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) { return "", minted }})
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
	return putAdmission(t, req, handoff, objects, body)
}
func putAdmission(t *testing.T, req PrepareRequest, handoff AdmissionHandoff, objects map[string][]byte, tamper func([]byte) []byte) []byte {
	t.Helper()
	encoded, err := json.Marshal(handoff)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(encoded)
	if tamper != nil {
		encoded = tamper(encoded)
	}
	objects[artifacts.RunPrefix(req.RunID)+"/"+AdmissionPath] = encoded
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
	return writeStubSnapshot(r, []byte("checkout"))
}

func writeStubSnapshot(r prepare.Request, checkout []byte) (prepare.Result, error) {
	var list []prepare.Artifact
	for name, body := range map[string][]byte{"checkout.tar.gz": checkout, "diff.patch": []byte("diff --git a/x b/x\n")} {
		if err := os.WriteFile(filepath.Join(r.WorkDir, name), body, 0o600); err != nil {
			return prepare.Result{}, err
		}
		size, sum := artifacts.HashBytes(body)
		list = append(list, prepare.Artifact{Path: name, SizeBytes: size, SHA256: sum})
	}
	manifest := prepare.Manifest{
		SchemaVersion: prepare.RunManifestSchema, RunID: r.RunID, Artifacts: list, Admission: r.Admission,
		Repository: prepare.RepositoryIdentity{ID: r.RepositoryID, Owner: r.Owner, Name: r.Name}, PullRequest: r.PullNumber,
		SelectedReviewers: r.ReviewerIDs, HeadCommit: r.Admission.Head, BaseCommit: r.Admission.Base,
		ReviewRange:     &prepare.ReviewRange{Scope: "full", BaseCommit: r.Admission.Base, Reason: "first review"},
		MergeBaseCommit: r.Admission.Base, PreparedAt: "2026-11-24T00:00:00Z",
	}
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

type recordedAdmissionStore struct {
	*admissionStore
	writes     []string
	failResult error
}

func (s *recordedAdmissionStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	s.writes = append(s.writes, key)
	if s.failResult != nil && strings.HasSuffix(key, "/"+artifacts.PrepareResultPath) {
		return s.failResult
	}
	return s.admissionStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

func TestPrepareSucceedsThroughSnapshotUpload(t *testing.T) {
	if prepareDeadline != logbudget.PreparationLimit {
		t.Fatalf("preparation work window is %s, budget assumes %s", prepareDeadline, logbudget.PreparationLimit)
	}
	usePrepareWorkRoot(t)
	logs := logbudgettest.Capture(t, "prepare", logctx.TaskARN, logbudget.TaskARN)
	records := func() []map[string]any { return decodeLogRecords(t, logs.Bytes()) }
	store := &recordedAdmissionStore{admissionStore: &admissionStore{}}
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	admitted, err := Admit(t.Context(), raw, admissionHost(store, &admissionProgress{}))
	if err != nil {
		t.Fatal(err)
	}
	req.Admission = &admitted.Handoff
	raw, _ = json.Marshal(req)
	logs.Reset()
	snapshot := func(ctx context.Context, req prepare.Request, deps prepare.Deps) (prepare.Result, error) {
		finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "test_github_request", Operation: "GetPullRequest"})
		finish(telemetry.Event{HTTPStatus: 200, RequestID: "request-123"}, nil)
		return stubSnapshot(ctx, req, deps)
	}
	ctx, progress := stageprogress.With(t.Context(), false)
	checked := false
	out, err := Prepare(ctx, raw, Host{Store: store, Mint: mintedToken, Prepare: snapshot, CheckAlive: func(context.Context) error {
		checked = true
		if part := progress.Part.Load(); part == nil || *part != "commit_snapshot" {
			t.Errorf("pre-upload liveness check heartbeat part = %v", part)
		}
		return nil
	}})
	if !checked || progress.Part.Load() != nil {
		t.Fatal("pre-upload heartbeat did not bracket the upload")
	}
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" || out.Stage != "prepare" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	_, snapshotSHA := artifacts.HashBytes([]byte("checkout"))
	want := []string{"runs/abcdefghijklmnop/admission.json", "runs/abcdefghijklmnop/prepare/result.json.gz", "snapshots/abcdefghijklmnop/" + snapshotSHA + ".tar.gz"}
	if got := slices.Sorted(maps.Keys(store.objects)); !slices.Equal(got, want) {
		t.Fatalf("stored keys=%v, want %v", got, want)
	}
	if !slices.Equal(store.writes, []string{want[0], want[2], want[1]}) {
		t.Fatalf("write order=%v", store.writes)
	}
	result := bytes.Clone(store.objects[want[1]])
	_, measurements, err := stage.DecodePrepareResult(result, req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []func(telemetry.Event) bool{
		func(e telemetry.Event) bool { return e.Name == "prepare_snapshot" && e.Phase == "completed" },
		func(e telemetry.Event) bool { return e.Name == "commit_snapshot" && e.Phase == "completed" },
		func(e telemetry.Event) bool {
			return e.Operation == "GetPullRequest" && e.Phase == "completed" && e.HTTPStatus == 200 && e.RequestID == "request-123"
		},
	} {
		if !slices.ContainsFunc(measurements.Events, check) {
			t.Fatalf("missing phase or request measurement: %+v", measurements.Events)
		}
	}
	last := measurements.Events[len(measurements.Events)-1]
	if last.Name != "commit_result" || last.Phase != "started" ||
		slices.ContainsFunc(measurements.Events, func(e telemetry.Event) bool { return e.Name == "stage" && e.Phase == "completed" }) {
		t.Fatalf("measurements claim a completed result PUT: %+v", measurements.Events)
	}
	for _, line := range records() {
		if line["msg"] == "preparation_completion" || line["msg"] == "stage_timing" {
			t.Fatalf("redundant preparation log: %v", line)
		}
	}
	for _, record := range records() {
		if record["msg"] == "stage_failure" || record["msg"] == "prepare_failed_measurements" || record["level"] == "ERROR" {
			t.Fatalf("successful preparation logged a failure: %v", record)
		}
	}
	logbudgettest.Check(t, logbudget.PrepareTask, logs.Bytes())
	host := Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) {
		t.Fatal("replay minted credentials")
		return "", nil
	}}
	writes := len(store.writes)
	out, err = Prepare(t.Context(), raw, host)
	if err != nil || out.Status != StatusRecorded || len(store.writes) != writes || !bytes.Equal(result, store.objects[want[1]]) {
		t.Fatalf("replay changed result: %+v, %v, writes=%v", out, err, store.writes)
	}
	store.objects[want[2]] = []byte("corrupt")
	if out, err = Prepare(t.Context(), raw, host); err == nil || out.Phase != "verify_preparation_replay" || len(store.writes) != writes {
		t.Fatalf("replay did not verify checkout: %+v %v", out, err)
	}
}

func TestPrepareRebuildsAfterInterruptedResultPut(t *testing.T) {
	for _, retry := range []string{"checkout", "rebuilt checkout with different bytes"} {
		t.Run(retry, func(t *testing.T) {
			usePrepareWorkRoot(t)
			store := &recordedAdmissionStore{admissionStore: &admissionStore{}}
			req := admissionRequest()
			raw, _ := json.Marshal(req)
			admitted, err := Admit(t.Context(), raw, admissionHost(store, &admissionProgress{}))
			if err != nil {
				t.Fatal(err)
			}
			req.Admission = &admitted.Handoff
			raw, _ = json.Marshal(req)
			logs := captureStageLogs(t)
			commitKey, _ := artifacts.RunKey(req.RunID, artifacts.PrepareResultPath)
			_, firstSHA := artifacts.HashBytes([]byte("checkout"))
			firstKey, _ := artifacts.SnapshotKey(req.RunID, firstSHA)
			interrupted := errors.New("interrupted before result PUT")
			store.failResult = interrupted
			out, err := Prepare(t.Context(), raw, Host{Store: store, Mint: mintedToken, Prepare: stubSnapshot})
			if !errors.Is(err, interrupted) || out.Phase != "commit_result" || store.objects[commitKey] != nil ||
				string(store.objects[firstKey]) != "checkout" || len(store.objects) != 2 {
				t.Fatalf("first attempt: outcome=%+v err=%v keys=%v", out, err, slices.Sorted(maps.Keys(store.objects)))
			}
			if log := onlyRecord(t, logs(), "stage_failure"); log["phase"] != "commit_result" {
				t.Fatalf("stage failure log: %v", log)
			}
			line := onlyRecord(t, logs(), "prepare_failed_measurements")
			durations, _ := line["phase_durations_ms"].(map[string]any)
			if line["level"] != "WARN" || line["phase"] != "commit_result" ||
				durations["commit_snapshot"] == nil || durations["commit_result"] == nil {
				t.Fatalf("failed Prepare measurements: %v", line)
			}
			store.failResult = nil
			host := Host{Store: store, PrepareRoot: t.TempDir(), Mint: mintedToken, Prepare: func(_ context.Context, r prepare.Request, _ prepare.Deps) (prepare.Result, error) {
				return writeStubSnapshot(r, []byte(retry))
			}}
			out, err = Prepare(t.Context(), raw, host)
			if err != nil || out.Classification != "success" {
				t.Fatalf("retry: outcome=%+v err=%v", out, err)
			}
			run, err := stage.LoadPreparedRun(t.Context(), store, req.Bucket, req.RunID)
			if err != nil {
				t.Fatal(err)
			}
			_, retrySHA := artifacts.HashBytes([]byte(retry))
			pin, ok := artifactByName(run.Manifest.Artifacts, "checkout.tar.gz")
			if !ok || pin.SHA256 != retrySHA || string(store.objects[firstKey]) != "checkout" {
				t.Fatalf("retry committed the wrong archive: %+v", pin)
			}
			if err := run.VerifyArtifacts(t.Context(), store, req.Bucket); err != nil {
				t.Fatal(err)
			}
			wantObjects := 3
			if retrySHA != firstSHA {
				wantObjects++
			}
			if len(store.objects) != wantObjects {
				t.Fatalf("keys=%v, expected %d objects", slices.Sorted(maps.Keys(store.objects)), wantObjects)
			}
		})
	}
}

func TestPrepareMetadataFailureMarksDiagnosticsIncomplete(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "invalid")
	for name, prepareStage := range map[string]func(context.Context, []byte, Host) (Outcome, error){
		"Prepare": Prepare, "FixturePrepare": FixturePrepare,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := prepareStage(t.Context(), []byte(storedPrepareRequest), Host{})
			if err == nil || out.Phase != "initialize_timing" || !out.DiagnosticsIncomplete {
				t.Fatalf("metadata failure: outcome=%+v err=%v", out, err)
			}
		})
	}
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
		{name: "admission is not JSON", phase: "verify_admission", message: "admission record is invalid",
			tamper: func(b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) }},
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
				body := objects[artifacts.RunPrefix("abcdefghijklmnop")+"/"+AdmissionPath]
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
			if objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath] != nil {
				t.Fatal("failed preparation wrote a result")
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
	if key == "runs/abcdefghijklmnop/"+artifacts.PrepareResultPath {
		s.beforeMarker()
	}
	return s.admissionStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

func TestPreparationRetainsReviewRangeWithoutSummary(t *testing.T) {
	for _, scope := range []string{"full", "incremental", "private unknown scope"} {
		t.Run(scope, func(t *testing.T) {
			usePrepareWorkRoot(t)
			records := captureStageLogs(t)
			objects := map[string][]byte{}
			req := admissionRequest()
			admitted := reviewprogress.Admission{RunID: req.RunID, Ordinal: 2, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40),
				Checkpoint: &reviewprogress.Checkpoint{Ordinal: 1, Head: strings.Repeat("c", 40), Base: strings.Repeat("b", 40)}}
			raw := putAdmission(t, req, AdmissionHandoff{Schema: AdmissionSchema, InputSHA256: admissionInputHash(req), RepositoryID: 42, Admission: admitted}, objects, nil)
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
				if scope == "incremental" {
					p.Manifest.ReviewRange.BaseCommit = req.Admission.Checkpoint.Head
				}
				p.ManifestBytes, err = json.Marshal(p.Manifest)
				p.ManifestSize, p.ManifestSHA256 = artifacts.HashBytes(p.ManifestBytes)
				manifestBytes = p.ManifestBytes
				return p, err
			}
			ctx := logctx.With(t.Context(), logctx.LambdaRequestID, "preparation-test-invocation")
			out, err := Prepare(ctx, raw, Host{Store: store, Mint: mintedToken, Prepare: snapshot})
			const markerKey = "runs/abcdefghijklmnop/" + artifacts.PrepareResultPath
			if scope == "private unknown scope" {
				if err == nil || objects[markerKey] != nil {
					t.Fatalf("invalid review range committed: %+v %v", out, err)
				}
				return
			}
			loaded, _, decodeErr := stage.DecodePrepareResult(objects[markerKey], "abcdefghijklmnop")
			if err != nil || out.Status != "recorded" || decodeErr != nil || !bytes.Equal(loaded.Raw, manifestBytes) {
				t.Fatalf("outcome=%+v error=%v decode=%v", out, err, decodeErr)
			}
			for _, line := range records() {
				if line["msg"] == "preparation_completion" || strings.Contains(fmt.Sprint(line), "PRIVATE_SCOPE_REASON") {
					t.Fatalf("stored preparation facts leaked: %v", line)
				}
			}
		})
	}
}

func TestPrepareRedrivesLegacyCommitAndRejectsLegacyPartial(t *testing.T) {
	for _, name := range []string{"committed", "corrupt diff", "checkout only"} {
		t.Run(name, func(t *testing.T) {
			usePrepareWorkRoot(t)
			req := admissionRequest()
			prefix := artifacts.RunPrefix(req.RunID) + "/"
			objects := map[string][]byte{}
			raw := storeAdmission(t, objects, nil)
			record, err := DecodeAdmissionRecord(objects[prefix+"admission.json"], req.RunID)
			if err != nil {
				t.Fatal(err)
			}
			result, err := stubSnapshot(t.Context(), prepare.Request{RunID: req.RunID,
				Owner: "acme", Name: "widget", PullNumber: req.PullNumber, RepositoryID: record.RepositoryID,
				ReviewerIDs: []string{"codex"}, Admission: &record.Admission, WorkDir: prepareWorkRoot}, prepare.Deps{})
			if err != nil {
				t.Fatal(err)
			}
			checkout, err := os.ReadFile(filepath.Join(prepareWorkRoot, "checkout.tar.gz"))
			if err != nil {
				t.Fatal(err)
			}
			objects[prefix+"checkout.tar.gz"] = checkout
			if name != "checkout only" {
				diff, err := os.ReadFile(filepath.Join(prepareWorkRoot, "diff.patch"))
				if err != nil {
					t.Fatal(err)
				}
				if name == "corrupt diff" {
					diff = []byte(strings.Repeat("x", len(diff)))
				}
				objects[prefix+"diff.patch"] = diff
				objects[prefix+"run-manifest.json"] = result.ManifestBytes
			}
			store := &recordedAdmissionStore{admissionStore: &admissionStore{memStore: memStore{objects: objects}}}
			host := Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) {
				t.Fatal("legacy replay minted credentials or proceeded to new work")
				return "", nil
			}}
			out, err := Prepare(t.Context(), raw, host)
			switch name {
			case "committed":
				if err != nil || out.Classification != "success" {
					t.Fatalf("committed legacy replay=%+v, err=%v", out, err)
				}
			case "corrupt diff":
				if err == nil || !strings.Contains(err.Error(), "failed checksum") {
					t.Fatalf("corrupt legacy diff replay=%+v, err=%v", out, err)
				}
			case "checkout only":
				if err == nil || !strings.Contains(err.Error(), "partial preparation upload") ||
					!strings.Contains(err.Error(), prefix+"checkout.tar.gz") {
					t.Fatalf("legacy partial replay=%+v, err=%v", out, err)
				}
			}
			if len(store.writes) != 0 {
				t.Fatalf("legacy replay attempted writes: %v", store.writes)
			}
		})
	}
}
