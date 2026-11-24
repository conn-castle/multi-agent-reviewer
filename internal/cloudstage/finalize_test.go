package cloudstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *memStore) HeadBucket(context.Context, string) error { return nil }

func (m *memStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha256hex, _ string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = data
	return nil
}

func (m *memStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha256hex string) error {
	m.mu.Lock()
	data := m.objects[key]
	m.mu.Unlock()
	if _, err := dest.Write(data); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != size || hex.EncodeToString(sum[:]) != sha256hex {
		return fmt.Errorf("S3 object %s failed checksum or size verification", key)
	}
	return nil
}

func (m *memStore) GetExact(_ context.Context, _, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return 0, "", fmt.Errorf("S3 object %s is missing or unreadable", key)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return 0, "", fmt.Errorf("S3 object %s exceeded the download limit", key)
	}
	if _, err := dest.Write(data); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), nil
}

func TestRequestFromExactKeysDerivesIdentities(t *testing.T) {
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	runBody := []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}` + "\n")
	provider := manifests.ProviderAttempt{
		SchemaVersion:     manifests.ProviderAttemptSchema,
		RunID:             runID,
		ProviderAttemptID: attempt,
		Provider:          reviewer.Codex,
		Input: manifests.InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    mustSum(runBody),
			RunManifestSizeBytes: int64(len(runBody)),
		},
		Model:             "gpt-5.6-luna",
		Reasoning:         "low",
		Outcome:           "failed",
		Classification:    string(reviewer.NativeFailed),
		StartedAt:         "2026-09-04T00:00:00Z",
		CompletedAt:       "2026-09-04T00:00:01Z",
		ElapsedMS:         1000,
		CheckoutIntegrity: "unknown",
	}
	providerRaw, err := stage.EncodeAttempt(provider)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/"+runID+"/run-manifest.json", runBody)
	put(store, "runs/"+runID+"/providers/codex/review/"+attempt+"/manifest.json", providerRaw)
	req, err := RequestFromExactKeys(context.Background(), store, FinalizeRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.RunManifest.SHA256 != mustSum(runBody) || len(req.ProviderAttempts) != 1 || req.ProviderAttempts[0].Attempt.SHA256 != mustSum(providerRaw) {
		t.Fatalf("derived identities=%+v", req)
	}
	if req.NormalizationAttempt != nil {
		t.Fatal("failed provider included a normalization identity")
	}
}

func TestRequestFromExactKeysMissingManifestIsInfrastructureFailure(t *testing.T) {
	_, err := RequestFromExactKeys(context.Background(), &memStore{objects: map[string][]byte{}}, FinalizeRequest{
		RunID:                  "abcdefghijklmnop",
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}},
	})
	if err == nil {
		t.Fatal("missing manifest succeeded")
	}
}

func TestRequestFromExactKeysRequiresCommittedNormalizationWhenAProviderSucceeded(t *testing.T) {
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	runBody := []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}` + "\n")
	provider := manifests.ProviderAttempt{
		SchemaVersion:     manifests.ProviderAttemptSchema,
		RunID:             runID,
		ProviderAttemptID: attempt,
		Provider:          reviewer.Codex,
		Input: manifests.InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    mustSum(runBody),
			RunManifestSizeBytes: int64(len(runBody)),
		},
		Model:             "gpt-5.6-luna",
		Reasoning:         "low",
		Outcome:           "success",
		Classification:    string(reviewer.Success),
		StartedAt:         "2026-09-04T00:00:00Z",
		CompletedAt:       "2026-09-04T00:00:01Z",
		ElapsedMS:         1000,
		CheckoutIntegrity: "clean",
		NativeOutput:      &manifests.RetainedObject{Path: "native-output", SizeBytes: 1, SHA256: stringsRepeat("d", 64)},
	}
	providerRaw, err := stage.EncodeAttempt(provider)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/"+runID+"/run-manifest.json", runBody)
	put(store, "runs/"+runID+"/providers/codex/review/"+attempt+"/manifest.json", providerRaw)
	_, err = RequestFromExactKeys(context.Background(), struct{ artifacts.Store }{store}, FinalizeRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err == nil {
		t.Fatal("missing normalization completion succeeded")
	}
	if got := err.Error(); !strings.Contains(got, "normalization completion manifest could not be read") || errors.Unwrap(err) == nil {
		t.Fatalf("err=%v", err)
	}
}

type finalizationReadFailure struct {
	*memStore
	key string
	err error
}

func (s finalizationReadFailure) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if key == s.key {
		return 0, "", s.err
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
}
func TestFinalizationArtifactFailureRetainsServiceCauseAndIdentity(t *testing.T) {
	store, _, req := normalizationFinalize(t, "success")
	for _, path := range []string{req.ProviderAttempts[0].Attempt.Path, req.NormalizationAttempt.Path} {
		t.Run(path, func(t *testing.T) {
			key := "runs/" + req.RunID + "/" + path
			cause := artifacts.ServiceFailure(context.Background(), "S3", "GetObject", key, stageServiceError{code: "AccessDenied", status: 403})
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			_, err := RequestFromExactKeys(telemetry.Local(context.Background(), "finalize", req.RunID), finalizationReadFailure{store, key, cause}, FinalizeRequest{RunID: req.RunID, Bucket: req.Bucket, NormalizationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}})
			if !errors.Is(err, cause) {
				t.Fatalf("lost service cause: %v", err)
			}
			detail, ok := artifacts.ServiceMessage(err)
			if !ok || !strings.Contains(detail, "AccessDenied") || !strings.Contains(detail, "request-456") || !strings.Contains(detail, key) {
				t.Fatalf("missing diagnostic: %v (%s)", err, detail)
			}

		})
	}
}

func TestSkipPublisherUsesReservedReviewIDs(t *testing.T) {
	pub := skipPublisher{runID: "abcdefghijklmnop"}
	first, err := pub.Create(context.Background(), "acme", "widget", 1, finalize.ReviewRequest{CommitID: stringsRepeat("b", 40)}, nil)
	if err != nil || first == nil {
		t.Fatalf("create err=%v pub=%v", err, first)
	}
	if first.ReviewID <= fixtureReviewIDBase {
		t.Fatalf("review id %d is not in the reserved fixture range", first.ReviewID)
	}
	again, err := pub.Create(context.Background(), "acme", "widget", 1, finalize.ReviewRequest{CommitID: stringsRepeat("b", 40)}, nil)
	if err != nil || again == nil || again.ReviewID != first.ReviewID {
		t.Fatalf("deterministic id first=%d again=%d err=%v", first.ReviewID, again.ReviewID, err)
	}
	found, err := pub.FindMarker(context.Background(), "acme", "widget", 1, "marker")
	if err != nil || found != nil {
		t.Fatalf("unpublished fixture marker found=%v err=%v", found, err)
	}
	if first.Login != "fixture" {
		t.Fatalf("login=%q", first.Login)
	}
}

func TestPublicationPublisherSkipsMintWhenEveryProviderFailed(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	store, run, req := failedProviderFinalize(t)
	called := false
	pub, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
		called = true
		return "", fmt.Errorf("publication token was minted")
	}}, store, "mar-dev-bucket", run, req)
	if err != nil || pub != nil || called {
		t.Fatalf("publisher=%v err=%v called=%v", pub, err, called)
	}
}

func TestPublicationPublisherSkipsMintWhenNormalizationFailed(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	store, run, req := normalizationFinalize(t, "failed")
	called := false
	pub, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
		called = true
		return "", fmt.Errorf("publication token was minted")
	}}, store, "mar-dev-bucket", run, req)
	if err != nil || pub != nil || called {
		t.Fatalf("publisher=%v err=%v called=%v", pub, err, called)
	}
}

func TestPublicationPublisherMintsOnlyForSuccessfulNormalization(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	store, run, req := normalizationFinalize(t, "success")
	called := false
	pub, err := publicationPublisher(context.Background(), Host{Mint: func(_ context.Context, owner, repo string, publication bool) (string, error) {
		called = true
		if owner != "acme" || repo != "widget" || !publication {
			t.Fatalf("mint owner=%s repo=%s publication=%v", owner, repo, publication)
		}
		return "token-value", nil
	}}, store, "mar-dev-bucket", run, req)
	if err != nil || pub == nil || !called {
		t.Fatalf("publisher=%v err=%v called=%v", pub, err, called)
	}
	if os.Getenv("GH_TOKEN") != "token-value" {
		t.Fatalf("GH_TOKEN=%s", os.Getenv("GH_TOKEN"))
	}
}

func failedProviderFinalize(t *testing.T) (*memStore, prepare.Manifest, finalize.Request) {
	t.Helper()
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	runBody := testRunBody()
	provider := testProviderAttempt(runBody, attempt, "failed", string(reviewer.NativeFailed), nil)
	providerRaw, err := stage.EncodeAttempt(provider)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/"+runID+"/run-manifest.json", runBody)
	put(store, "runs/"+runID+"/providers/codex/review/"+attempt+"/manifest.json", providerRaw)
	req, err := RequestFromExactKeys(context.Background(), store, FinalizeRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, testRunManifest(), req
}

func normalizationFinalize(t *testing.T, outcome string) (*memStore, prepare.Manifest, finalize.Request) {
	t.Helper()
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	normID := "aggregatenorm000"
	runBody := testRunBody()
	native := &manifests.RetainedObject{Path: "native-output", SizeBytes: 1, SHA256: stringsRepeat("d", 64)}
	provider := testProviderAttempt(runBody, attempt, "success", string(reviewer.Success), native)
	providerRaw, err := stage.EncodeAttempt(provider)
	if err != nil {
		t.Fatal(err)
	}
	validSHA := stringsRepeat("b", 64)
	_, groupInstruction, err := normalize.InstructionFor(normalize.OpGroup)
	if err != nil {
		t.Fatal(err)
	}
	norm := manifests.NormalizationAttempt{Agent: "codex",
		SchemaVersion:          manifests.NormalizationAttemptSchema,
		RunID:                  runID,
		NormalizationAttemptID: normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                outcome,
		Classification:         string(reviewer.InvalidOutput),
		StartedAt:              "2026-09-04T00:00:00Z",
		CompletedAt:            "2026-09-04T00:00:01Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   validSHA,
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: groupInstruction},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: normalize.SchemaVersion},
		Input: &manifests.NormalizationInput{
			RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 8, SHA256: validSHA},
			Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: 8, SHA256: validSHA},
			Providers: []manifests.NormalizationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: attempt,
				AttemptManifest:   manifests.LinkedObject{Path: manifests.ProviderAttemptPath(reviewer.Codex, attempt), SizeBytes: 8, SHA256: validSHA},
			}},
		},
	}
	if outcome == "success" {
		norm.Classification = string(reviewer.Success)
		norm.NormalizedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: 1, SHA256: validSHA}
		norm.Warnings = &manifests.RetainedObject{Path: manifests.NormalizationWarningsName, SizeBytes: 1, SHA256: validSHA}
		norm.CallLog = &manifests.RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: validSHA}
	}
	normRaw, err := json.Marshal(norm)
	if err != nil {
		t.Fatal(err)
	}
	normRaw = append(normRaw, '\n')
	put(store, "runs/"+runID+"/run-manifest.json", runBody)
	put(store, "runs/"+runID+"/providers/codex/review/"+attempt+"/manifest.json", providerRaw)
	put(store, "runs/"+runID+"/normalization/"+normID+"/manifest.json", normRaw)
	req, err := RequestFromExactKeys(context.Background(), store, FinalizeRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: normID,
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, testRunManifest(), req
}

func testRunManifest() prepare.Manifest {
	return prepare.Manifest{Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget"}}
}

func testRunBody() []byte {
	return []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}` + "\n")
}

func testProviderAttempt(runBody []byte, attempt, outcome, classification string, native *manifests.RetainedObject) manifests.ProviderAttempt {
	return manifests.ProviderAttempt{
		SchemaVersion:     manifests.ProviderAttemptSchema,
		RunID:             "abcdefghijklmnop",
		ProviderAttemptID: attempt,
		Provider:          reviewer.Codex,
		Input: manifests.InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    mustSum(runBody),
			RunManifestSizeBytes: int64(len(runBody)),
		},
		Model:             "gpt-5.6-luna",
		Reasoning:         "low",
		Outcome:           outcome,
		Classification:    classification,
		StartedAt:         "2026-09-04T00:00:00Z",
		CompletedAt:       "2026-09-04T00:00:01Z",
		ElapsedMS:         1000,
		CheckoutIntegrity: "unknown",
		NativeOutput:      native,
	}
}

func put(store *memStore, key string, body []byte) {
	_, sum := artifacts.HashBytes(body)
	_ = store.PutImmutable(context.Background(), "mar-dev-bucket", key, bytes.NewReader(body), int64(len(body)), sum, "application/json")
}

func mustSum(body []byte) string {
	_, sum := artifacts.HashBytes(body)
	return sum
}

func stringsRepeat(s string, n int) string {
	out := make([]byte, 0, n)
	for len(out) < n {
		out = append(out, s...)
	}
	return string(out[:n])
}

// rejectingPostgres answers every startup message with a FATAL 28P01
// ErrorResponse, like a server whose credentials were rotated.
func rejectingPostgres(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var size [4]byte
			if _, err := io.ReadFull(conn, size[:]); err == nil {
				_, _ = io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4)
				fields := "SFATAL\x00VFATAL\x00C28P01\x00MPRIVATE_SERVER_TEXT for user mar\x00\x00"
				msg := []byte{'E', 0, 0, 0, 0}
				binary.BigEndian.PutUint32(msg[1:], uint32(4+len(fields)))
				_, _ = conn.Write(append(msg, fields...))
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String()
}

func TestFinalizeDatabaseFailureIsCorrelatedAndClassified(t *testing.T) {
	store, _, _ := failedProviderFinalize(t)
	t.Setenv(postgres.DatabaseURLEnv, "postgres://mar:PRIVATE_PASSWORD@"+rejectingPostgres(t)+"/mar?sslmode=disable")
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize").With(logctx.TaskARN, logbudget.TaskARN))
	defer slog.SetDefault(prior)
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)

	out, err := Finalize(context.Background(), raw, Host{Store: store})
	if out.Phase != "database_connect_resume" {
		t.Fatalf("phase=%q", out.Phase)
	}
	stageFailure := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "stage_failure")
	if stageFailure["level"] != "ERROR" || stageFailure["stage"] != nil || stageFailure["run_id"] != "abcdefghijklmnop" || stageFailure["phase"] != "database_connect_resume" || stageFailure["message"] != out.Message {
		t.Fatalf("stage_failure=%v", stageFailure)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatalf("SQLSTATE cause lost: %v", err)
	}
	if out.Status != StatusFinalizerFailed || out.Message != "database connection failed (authentication_failed, SQLSTATE 28P01) after 1 attempt" {
		t.Fatalf("outcome=%+v", out)
	}
	var attempt struct {
		Level     string `json:"level"`
		RunID     string `json:"run_id"`
		Component string `json:"component"`
		Attempt   int    `json:"attempt"`
		Retry     bool   `json:"retry"`
		ElapsedMS *int64 `json:"elapsed_ms"`
		Reason    string `json:"reason"`
		SQLState  string `json:"sqlstate"`
	}
	found := false
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var item struct {
			Msg string `json:"msg"`
		}
		if json.Unmarshal(line, &item) == nil && item.Msg == "database_connect_attempt_failed" {
			found = json.Unmarshal(line, &attempt) == nil
		}
	}
	if !found || attempt.Level != "WARN" || attempt.RunID != "abcdefghijklmnop" || attempt.Component != "finalize" || attempt.Attempt != 1 || attempt.Retry || attempt.ElapsedMS == nil || attempt.Reason != "authentication_failed" || attempt.SQLState != "28P01" {
		t.Fatalf("attempt record=%+v found=%v logs=%s", attempt, found, logs.String())
	}
	if strings.Contains(logs.String(), "PRIVATE_") {
		t.Fatal("server text or credentials leaked into logs")
	}
	logbudgettest.Check(t, logbudget.FinalizeStage, logs.Bytes())
}

func TestFinalizationOutcomeReportsAcceptedReviewAsPublished(t *testing.T) {
	failed := errors.New("review response could not be verified")
	accepted := &postgres.Publication{ReviewID: 0}
	for _, tc := range []struct {
		name                         string
		result                       finalize.Result
		err                          error
		status, publication, history string
	}{
		{"created then failed", finalize.Result{Created: true, Publication: accepted}, failed, StatusFinalizerFailed, "published", "not_recorded"},
		{"reused then failed", finalize.Result{Reused: true, Publication: accepted}, failed, StatusFinalizerFailed, "published", "not_recorded"},
		{"failed before publication", finalize.Result{}, failed, StatusFinalizerFailed, "", ""},
		{"recorded with publication", finalize.Result{Classification: "success", Publication: accepted}, nil, StatusRecorded, "published", "recorded"},
		{"recorded without publication", finalize.Result{Classification: "all_reviewers_failed"}, nil, StatusRecorded, "not_published", "recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := finalizationOutcome(tc.result, tc.err)
			if !errors.Is(err, tc.err) || out.Status != tc.status || out.Publication != tc.publication || out.History != tc.history {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if tc.err != nil && out.Phase != "finalize" {
				t.Fatalf("unnamed Run failure phase=%q", out.Phase)
			}
		})
	}
}

// probingStore has the exact-key listing probe that artifacts.S3 provides,
// answering from the in-memory objects or failing with probeErr. reads counts
// GetExact calls per key.
type probingStore struct {
	*memStore
	probeErr error
	reads    map[string]int
}

func (s *probingStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if s.probeErr != nil {
		return false, s.probeErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok, nil
}

func (s *probingStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	s.mu.Lock()
	if s.reads == nil {
		s.reads = map[string]int{}
	}
	s.reads[key]++
	s.mu.Unlock()
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
}

// notFoundStore answers a read of an absent key with an S3 NoSuchKey and has
// no probe, like a store whose role may list the bucket.
type notFoundStore struct{ *memStore }

func (s notFoundStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	s.mu.Lock()
	_, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return 0, "", stageServiceError{code: "NoSuchKey", status: 404}
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
}

func finalizeRequestFor(normID string) FinalizeRequest {
	return FinalizeRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", NormalizationAttemptID: normID,
		Providers: []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}}}
}

// An uncommitted completion manifest is reported as not committed, not as
// the 403 S3 answers for an absent key under a conditioned ListBucket.
func TestCompletionManifestAbsenceIsNotCommitted(t *testing.T) {
	normKey := "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json"
	providerKey := "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json"
	denied := artifacts.ServiceFailure(context.Background(), "S3", "ListObjectsV2", normKey, stageServiceError{code: "AccessDenied", status: 403})
	for _, tc := range []struct {
		name, remove, message string
		probeErr              error
		noProbe               bool
	}{
		{name: "normalization absent", remove: normKey, message: "normalization completion manifest was not committed"},
		{name: "provider absent", remove: providerKey, message: "provider completion manifest was not committed"},
		{name: "normalization not found without probe", remove: normKey, message: "normalization completion manifest was not committed", noProbe: true},
		{name: "denied probe is a failure", probeErr: denied, message: "provider completion manifest could not be read"},
		{name: "present manifests", message: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem, _, _ := normalizationFinalize(t, "success")
			delete(mem.objects, tc.remove)
			probing := &probingStore{memStore: mem, probeErr: tc.probeErr}
			var store artifacts.Store = probing
			if tc.noProbe {
				store = notFoundStore{mem}
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "cloudstage"))
			defer slog.SetDefault(prior)
			req, err := RequestFromExactKeys(context.Background(), store, finalizeRequestFor("aggregatenorm000"))
			if tc.message == "" {
				if err != nil || req.NormalizationAttempt == nil || len(req.ProviderAttempts) != 1 {
					t.Fatalf("present manifests: req=%+v err=%v", req, err)
				}
				return
			}
			if err == nil || reviewer.FailureMessage(err) != tc.message {
				t.Fatalf("err=%v", err)
			}
			out := withFailureDetail(Outcome{Phase: "resolve_finalization_artifacts"}, err)
			if tc.probeErr != nil {
				// A denied listing is never evidence of absence; its service
				// diagnosis stays the stage message.
				if !errors.Is(err, denied) || !strings.Contains(out.Message, "code=AccessDenied") {
					t.Fatalf("denied probe lost its cause: %v out=%+v", err, out)
				}
				return
			}
			if out.Message != tc.message || out.Phase != "resolve_finalization_artifacts" {
				t.Fatalf("outcome=%+v", out)
			}
			if !tc.noProbe && probing.reads[tc.remove] != 0 {
				t.Fatal("absent manifest was read after the probe")
			}
			for _, record := range decodeLogRecords(t, logs.Bytes()) {
				if record["msg"] == "service_failure" {
					t.Fatalf("absent manifest logged a service failure: %v", record)
				}
			}
		})
	}
}

// Decode and re-verification failures carry a MAR-authored message instead
// of the generic "stage failed".
func TestFinalizationManifestFailuresAreAuthored(t *testing.T) {
	t.Run("invalid provider manifest", func(t *testing.T) {
		store, _, _ := normalizationFinalize(t, "success")
		put(store, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", []byte("{\"schema_version\":\"PRIVATE_NOT_A_MANIFEST\"}\n"))
		_, err := RequestFromExactKeys(context.Background(), store, finalizeRequestFor("aggregatenorm000"))
		if got := withFailureDetail(Outcome{}, err).Message; got != "provider completion manifest is invalid" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
	t.Run("normalization manifest changed after resolution", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "")
		store, run, req := normalizationFinalize(t, "success")
		put(store, "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json", []byte("{}\n"))
		_, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
			t.Fatal("minted a token for an unverified normalization")
			return "", nil
		}}, store, "mar-dev-bucket", run, req)
		if got := withFailureDetail(Outcome{}, err).Message; got != "normalization completion manifest could not be re-verified" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
	t.Run("run manifest changed after resolution", func(t *testing.T) {
		store, _, req := normalizationFinalize(t, "success")
		put(store, "runs/abcdefghijklmnop/run-manifest.json", []byte("{}\n"))
		_, err := readRunManifest(context.Background(), store, "mar-dev-bucket", req)
		if got := withFailureDetail(Outcome{}, err).Message; got != "run manifest could not be re-verified" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
}

// Every Finalize failure before finalize.Run names its phase on the outcome
// and on the stage_failure record, which is the summary for these failures.
func TestFinalizePreRunFailuresNamePhase(t *testing.T) {
	valid := `{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`
	for _, tc := range []struct {
		name, raw, phase, message string
		store                     func(t *testing.T) artifacts.Store
		metadata                  string
		diagnosticsIncomplete     bool
	}{
		{name: "invalid request", raw: `{"run_id":"abcdefghijklmnop"}`, phase: "decode_request", message: "attempt identity is invalid"},
		{name: "no artifact store", raw: valid, phase: "open_store", message: "AWS Region is not configured"},
		{name: "missing stored input", raw: `{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","stored_input":{"size_bytes":100,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`, phase: "hydrate_input",
			store: func(*testing.T) artifacts.Store { return &memStore{} }},
		{name: "task metadata unavailable", raw: valid, phase: "initialize_durable_timing", metadata: "invalid", diagnosticsIncomplete: true,
			store: func(*testing.T) artifacts.Store { return &memStore{} }},
		{name: "missing run manifest", raw: valid, phase: "resolve_finalization_artifacts", message: "run manifest could not be read",
			store: func(*testing.T) artifacts.Store { return &memStore{} }},
		{name: "uncommitted normalization", raw: valid, phase: "resolve_finalization_artifacts", message: "normalization completion manifest was not committed",
			store: func(t *testing.T) artifacts.Store {
				mem, _, _ := normalizationFinalize(t, "success")
				delete(mem.objects, "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json")
				return &probingStore{memStore: mem}
			}},
		{name: "database secret missing", raw: valid, phase: "database_credentials", message: "database secret is not configured",
			store: func(t *testing.T) artifacts.Store { mem, _, _ := failedProviderFinalize(t); return mem }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ECS_CONTAINER_METADATA_URI_V4", tc.metadata)
			t.Setenv(postgres.DatabaseURLEnv, "")
			t.Setenv(postgres.SecretJSONEnv, "")
			t.Setenv("AWS_REGION", "")
			t.Setenv("AWS_DEFAULT_REGION", "")
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("AWS_CONFIG_FILE", os.DevNull)
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
			host := Host{}
			if tc.store != nil {
				host.Store = tc.store(t)
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "cloudstage"))
			defer slog.SetDefault(prior)
			out, err := Finalize(context.Background(), []byte(tc.raw), host)
			if err == nil || out.Status != StatusFinalizerFailed || out.Phase != tc.phase || out.DiagnosticsIncomplete != tc.diagnosticsIncomplete {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if tc.message != "" && out.Message != tc.message {
				t.Fatalf("message=%q", out.Message)
			}
			if out.Message == "stage failed" || out.Message == "" {
				t.Fatalf("unauthored message=%q err=%v", out.Message, err)
			}
			record := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "stage_failure")
			if record["level"] != "ERROR" || record["stage"] != nil || record["run_id"] != "abcdefghijklmnop" || record["phase"] != tc.phase || record["message"] != out.Message {
				t.Fatalf("stage_failure=%v", record)
			}
		})
	}
}

// uniqueFailedProviderRun commits a run whose only provider failed under a
// fresh run ID, so real PostgreSQL history from other runs cannot collide.
func uniqueFailedProviderRun(t *testing.T) (*memStore, string) {
	t.Helper()
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	store := &memStore{objects: map[string][]byte{}}
	runBody := bytes.ReplaceAll(testRunBody(), []byte("abcdefghijklmnop"), []byte(runID))
	provider := testProviderAttempt(runBody, "codexattempt0001", "failed", string(reviewer.NativeFailed), nil)
	provider.RunID = runID
	providerRaw, err := stage.EncodeAttempt(provider)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/"+runID+"/run-manifest.json", runBody)
	put(store, "runs/"+runID+"/providers/codex/review/codexattempt0001/manifest.json", providerRaw)
	return store, runID
}

func requireDatabase(t *testing.T) {
	t.Helper()
	if postgres.URLFromEnv() == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
}

func TestFinalizeRecordsHistoryForAllFailedRun(t *testing.T) {
	requireDatabase(t)
	store, runID := uniqueFailedProviderRun(t)
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "cloudstage"))
	defer slog.SetDefault(prior)
	raw := []byte(`{"run_id":"` + runID + `","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Finalize(context.Background(), raw, Host{Store: store})
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.NativeFailed) || out.Publication != "not_published" || out.History != "recorded" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	requireFailedProviderHistory(t, runID)
	records := decodeLogRecords(t, logs.Bytes())
	for _, record := range records {
		if record["msg"] == "stage_failure" || record["msg"] == "finalization_completed" {
			t.Fatalf("successful finalization logged %v", record)
		}
		// Every provider failed, so no publication token is minted.
		if record["msg"] == logctx.PhaseMessage && record["operation"] == "mint_github_token" {
			t.Fatalf("finalization without publication logged a token mint: %v", record)
		}
	}
}

// lostFinalTiming fails only the last stage-timing write, after the history
// transaction has committed.
type lostFinalTiming struct{ *memStore }

func (s lostFinalTiming) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if strings.Contains(key, "/finalization/timing/") && bytes.Contains(data, []byte(`"name":"stage"`)) {
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, stageServiceError{code: "SlowDown", status: 503})
	}
	return s.memStore.PutImmutable(ctx, bucket, key, bytes.NewReader(data), size, sum, contentType)
}

// Losing timing evidence after history committed does not fail the recorded
// finalization: the outcome reports diagnostics_incomplete and the ERROR
// stage_timing_storage_failed record names the missing evidence.
func TestFinalizeTimingLossAfterCommitKeepsRecordedOutcome(t *testing.T) {
	requireDatabase(t)
	store, runID := uniqueFailedProviderRun(t)
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "cloudstage"))
	defer slog.SetDefault(prior)
	raw := []byte(`{"run_id":"` + runID + `","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Finalize(context.Background(), raw, Host{Store: lostFinalTiming{store}})
	if err != nil || out.Status != StatusRecorded || out.History != "recorded" || !out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	records := decodeLogRecords(t, logs.Bytes())
	lost := onlyRecord(t, records, "stage_timing_storage_failed")
	if lost["level"] != "ERROR" || lost["run_id"] != runID || lost["stage"] != nil {
		t.Fatalf("timing loss record=%v", lost)
	}
	for _, record := range records {
		if record["msg"] == "finalization_completed" || record["msg"] == "stage_failure" {
			t.Fatalf("recorded finalization logged %v", record)
		}
	}
	requireFailedProviderHistory(t, runID)
}

// requireFailedProviderHistory reads the committed history of a
// uniqueFailedProviderRun: one finalized, unpublished run and its one failed
// provider attempt.
func requireFailedProviderHistory(t *testing.T, runID string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), `
SELECT r.finalized_at IS NOT NULL, r.github_review_id IS NULL, a.stage, a.attempt_id, a.outcome, a.classification
  FROM review_runs r JOIN stage_attempts a USING (run_id)
 WHERE r.run_id = $1`, runID)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		finalized, unpublished                  bool
		stage, attempt, outcome, classification string
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.finalized, &x.unpublished, &x.stage, &x.attempt, &x.outcome, &x.classification)
	})
	want := []row{{true, true, "provider", "codexattempt0001", "failed", string(reviewer.NativeFailed)}}
	if err != nil || len(got) != 1 || got[0] != want[0] {
		t.Fatalf("stored history=%+v err=%v, want %+v", got, err, want)
	}
}

// publishedFixtureRun drives the fixture pipeline (review, extraction and
// grouping) for one reviewer under a fresh run ID, so real PostgreSQL history
// from other runs cannot collide. It returns the store and the Finalize
// request for that run.
func publishedFixtureRun(t *testing.T) (*memStore, string, []byte) {
	t.Helper()
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	base, providers := fixtureRun(t, "codex")
	store := &memStore{objects: map[string][]byte{}}
	for key, body := range base.objects {
		put(store, strings.Replace(key, fixtureRunID, runID, 1), bytes.ReplaceAll(body, []byte(fixtureRunID), []byte(runID)))
	}
	p := providers[0]
	if out, err := runStage(t, Review, store, ReviewRequest{RunID: runID, Bucket: "mar-dev-bucket", Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, Fixture: true}); err != nil || out.Status != StatusRecorded {
		t.Fatalf("review: %+v %v", out, err)
	}
	extract := extractRequest(p)
	extract.RunID = runID
	if out, err := runStage(t, Extract, store, extract); err != nil || out.Status != StatusRecorded {
		t.Fatalf("extract: %+v %v", out, err)
	}
	if out, err := runStage(t, Normalize, store, NormalizeRequest{RunID: runID, Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true}); err != nil || out.Classification != string(reviewer.Success) {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	raw, err := json.Marshal(FinalizeRequest{RunID: runID, Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true, SkipGitHub: true})
	if err != nil {
		t.Fatal(err)
	}
	return store, runID, raw
}

// A publishable run verifies the grouped review, publishes it once through
// the (fixture) publisher and records history that names that publication.
// The fixture publisher is the only one cloudstage can drive without GitHub,
// so the stage reports publication=skipped_fixture; GitHub publication itself
// is covered through finalize.Run with a fake gh.
func TestFinalizeRecordsPublishedFixtureReview(t *testing.T) {
	requireDatabase(t)
	store, runID, raw := publishedFixtureRun(t)
	records := captureStageLogs(t)
	out, err := Finalize(context.Background(), raw, Host{Store: store})
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) || out.Publication != "skipped_fixture" || out.History != "recorded" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	for _, record := range records() {
		if record["msg"] == "stage_failure" || record["msg"] == "finalization_completed" {
			t.Fatalf("successful finalization logged %v", record)
		}
	}
	db, err := postgres.Open(context.Background(), postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stored, err := db.ExistingPublication(context.Background(), runID)
	if err != nil || stored == nil || stored.ReviewID != fixtureReviewID(runID) {
		t.Fatalf("history does not name the publication: %+v err=%v", stored, err)
	}
}

func (m *memStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

// A Finalize task whose review may no longer write (its registration was
// finished by an update, or the writer gate is closed) fails like any other
// refused write: one classified stage_failure, nothing published or recorded.
func TestFinalizeRefusedByLifecycleRecordsNothing(t *testing.T) {
	requireDatabase(t)
	store, runID, raw := publishedFixtureRun(t)
	records := captureStageLogs(t)
	checks := 0
	refuse := func(context.Context) error { checks++; return maintenance.ErrPaused }
	out, err := Finalize(context.Background(), raw, Host{Store: store, AuthorizeWrite: refuse})
	if !errors.Is(err, maintenance.ErrPaused) || checks != 1 || out.Status != StatusFinalizerFailed || out.Phase != "lifecycle" || out.History == "recorded" || out.Publication == "published" {
		t.Fatalf("outcome=%+v err=%v checks=%d", out, err, checks)
	}
	failure := onlyRecord(t, records(), "stage_failure")
	if failure["level"] != "ERROR" || failure["run_id"] != runID || failure["phase"] != "lifecycle" || failure["message"] != out.Message {
		t.Fatalf("stage_failure=%v", failure)
	}
	db, err := postgres.Open(context.Background(), postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if stored, err := db.ExistingPublication(context.Background(), runID); err != nil || stored != nil {
		t.Fatalf("refused finalization recorded history: %+v err=%v", stored, err)
	}
}

// A review retired while Finalize's history transaction ran must record
// nothing; it reports what a failed history write reports.
func TestFinalizeRetiredBeforeHistoryCommitRecordsNothing(t *testing.T) {
	requireDatabase(t)
	store, runID, raw := publishedFixtureRun(t)
	records := captureStageLogs(t)
	checks := 0
	retireAtCommit := func(context.Context) error {
		checks++
		if checks == 1 {
			return nil // The publication check passes.
		}
		return maintenance.ErrPaused
	}
	out, err := Finalize(context.Background(), raw, Host{Store: store, AuthorizeWrite: retireAtCommit})
	if !errors.Is(err, maintenance.ErrPaused) || checks != 2 || out.Status != StatusFinalizerFailed || out.Phase != "lifecycle" || out.Publication != "skipped_fixture" || out.History != "not_recorded" {
		t.Fatalf("outcome=%+v err=%v checks=%d", out, err, checks)
	}
	if failure := onlyRecord(t, records(), "stage_failure"); failure["phase"] != "lifecycle" || failure["run_id"] != runID {
		t.Fatalf("stage_failure=%v", failure)
	}
	db, err := postgres.Open(context.Background(), postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if stored, err := db.ExistingPublication(context.Background(), runID); err != nil || stored != nil {
		t.Fatalf("history committed after the lifecycle refused it: %+v err=%v", stored, err)
	}
}
