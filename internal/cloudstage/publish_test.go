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
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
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
		return 0, "", stageServiceError{code: "NoSuchKey", status: 404}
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
	runBody := []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"18ac3e7343f016890c510e93f935261169d9e3f565436429830faf0934f4f8e4"}]}` + "\n")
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
	providerRaw := fixtureReviewResult(t, provider)
	put(store, "runs/"+runID+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runBody, []byte("d")))
	put(store, "runs/"+runID+"/"+manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, attempt), providerRaw)
	req, err := RequestFromExactKeys(context.Background(), store, PublishRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		ConsolidationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.RunManifest.SHA256 != mustSum(runBody) || len(req.ProviderAttempts) != 1 || req.ProviderAttempts[0].Attempt.SHA256 != mustSum(providerRaw) {
		t.Fatalf("derived identities=%+v", req)
	}
	if req.ConsolidationAttempt != nil {
		t.Fatal("failed provider included a normalization identity")
	}
}

func TestRequestFromExactKeysMissingManifestIsInfrastructureFailure(t *testing.T) {
	_, err := RequestFromExactKeys(context.Background(), &memStore{objects: map[string][]byte{}}, PublishRequest{
		RunID:                  "abcdefghijklmnop",
		Bucket:                 "mar-dev-bucket",
		ConsolidationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}},
	})
	if err == nil {
		t.Fatal("missing manifest succeeded")
	}
}

func TestRequestFromExactKeysRequiresCommittedConsolidationWhenAProviderSucceeded(t *testing.T) {
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	runBody := []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"18ac3e7343f016890c510e93f935261169d9e3f565436429830faf0934f4f8e4"}]}` + "\n")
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
		NativeOutput:      &manifests.RetainedObject{SizeBytes: 1, SHA256: stringsRepeat("d", 64)},
	}
	providerRaw := fixtureReviewResult(t, provider)
	put(store, "runs/"+runID+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runBody, []byte("d")))
	put(store, "runs/"+runID+"/"+manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, attempt), providerRaw)
	_, err := RequestFromExactKeys(context.Background(), struct{ artifacts.Store }{store}, PublishRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		ConsolidationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err == nil {
		t.Fatal("missing normalization completion succeeded")
	}
	if got := err.Error(); !strings.Contains(got, "Consolidate did not save its result") {
		t.Fatalf("err=%v", err)
	}
}

type publicationReadFailure struct {
	*memStore
	key string
	err error
}

func (s publicationReadFailure) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if key == s.key {
		return 0, "", s.err
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
}
func TestPublicationArtifactFailureRetainsServiceCauseAndIdentity(t *testing.T) {
	store, _, req := consolidationPublish(t, "success")
	for _, path := range []string{req.ProviderAttempts[0].Attempt.Path, req.ConsolidationAttempt.Path} {
		t.Run(path, func(t *testing.T) {
			key := "runs/" + req.RunID + "/" + path
			cause := artifacts.ServiceFailure(context.Background(), "S3", "GetObject", key, stageServiceError{code: "AccessDenied", status: 403})
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			_, err := RequestFromExactKeys(telemetry.Local(context.Background(), "finalize", req.RunID), publicationReadFailure{store, key, cause}, PublishRequest{RunID: req.RunID, Bucket: req.Bucket, ConsolidationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}})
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
	first, err := pub.Create(context.Background(), "acme", "widget", 1, publish.ReviewRequest{CommitID: stringsRepeat("b", 40)}, nil)
	if err != nil || first == nil {
		t.Fatalf("create err=%v pub=%v", err, first)
	}
	if first.ReviewID <= fixtureReviewIDBase {
		t.Fatalf("review id %d is not in the reserved fixture range", first.ReviewID)
	}
	again, err := pub.Create(context.Background(), "acme", "widget", 1, publish.ReviewRequest{CommitID: stringsRepeat("b", 40)}, nil)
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
	store, run, req := failedProviderPublish(t)
	called := false
	pub, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
		called = true
		return "", fmt.Errorf("publication token was minted")
	}}, store, "mar-dev-bucket", run, req)
	if err != nil || pub != nil || called {
		t.Fatalf("publisher=%v err=%v called=%v", pub, err, called)
	}
}

func TestPublicationPublisherSkipsMintWhenConsolidationFailed(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	store, run, req := consolidationPublish(t, "failed")
	called := false
	pub, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
		called = true
		return "", fmt.Errorf("publication token was minted")
	}}, store, "mar-dev-bucket", run, req)
	if err != nil || pub != nil || called {
		t.Fatalf("publisher=%v err=%v called=%v", pub, err, called)
	}
}

func TestPublicationPublisherMintsOnlyForSuccessfulConsolidation(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	store, run, req := consolidationPublish(t, "success")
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

func failedProviderPublish(t *testing.T) (*memStore, prepare.Manifest, publish.Request) {
	t.Helper()
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	runBody := testRunBody()
	provider := testProviderAttempt(runBody, attempt, "failed", string(reviewer.NativeFailed), nil)
	providerRaw := fixtureReviewResult(t, provider)
	put(store, "runs/"+runID+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runBody, []byte("d")))
	put(store, "runs/"+runID+"/"+manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, attempt), providerRaw)
	req, err := RequestFromExactKeys(context.Background(), store, PublishRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		ConsolidationAttemptID: "aggregatenorm000",
		Providers:              []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: attempt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, testRunManifest(), req
}

func consolidationPublish(t *testing.T, outcome string) (*memStore, prepare.Manifest, publish.Request) {
	t.Helper()
	store := &memStore{objects: map[string][]byte{}}
	runID := "abcdefghijklmnop"
	attempt := "codexattempt0001"
	normID := "aggregatenorm000"
	runBody := testRunBody()
	native := &manifests.RetainedObject{SizeBytes: 1, SHA256: stringsRepeat("d", 64)}
	provider := testProviderAttempt(runBody, attempt, "success", string(reviewer.Success), native)
	providerRaw := fixtureReviewResult(t, provider)
	validSHA := stringsRepeat("b", 64)
	_, groupInstruction, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		t.Fatal(err)
	}
	norm := manifests.ConsolidationAttempt{Agent: "codex",
		SchemaVersion:          manifests.ConsolidationAttemptSchema,
		RunID:                  runID,
		ConsolidationAttemptID: normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                outcome,
		Classification:         string(reviewer.InvalidOutput),
		StartedAt:              "2026-09-04T00:00:00Z",
		CompletedAt:            "2026-09-04T00:00:01Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   validSHA,
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: groupInstruction},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: findings.SchemaVersion},
		Input: &manifests.ConsolidationInput{
			RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 8, SHA256: validSHA},
			Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: 8, SHA256: validSHA},
			Providers: []manifests.ConsolidationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: attempt,
				AttemptManifest:   manifests.LinkedObject{Path: manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, attempt), SizeBytes: 8, SHA256: validSHA},
			}},
		},
	}
	if outcome == "success" {
		norm.Classification = string(reviewer.Success)
		norm.ConsolidatedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: 1, SHA256: validSHA}
		norm.Warnings = &manifests.RetainedObject{Path: manifests.ConsolidationWarningsName, SizeBytes: 1, SHA256: validSHA}
		norm.CallLog = &manifests.RetainedObject{Path: "call-log", SizeBytes: 1, SHA256: validSHA}
	}
	normRaw := testevidence.ManifestPrefix(t, manifests.ConsolidateResultSchema, norm)
	put(store, "runs/"+runID+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runBody, []byte("d")))
	put(store, "runs/"+runID+"/"+manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, attempt), providerRaw)
	put(store, "runs/"+runID+"/"+manifests.ConsolidateResultPath(normID), normRaw)
	req, err := RequestFromExactKeys(context.Background(), store, PublishRequest{
		RunID:                  runID,
		Bucket:                 "mar-dev-bucket",
		ConsolidationAttemptID: normID,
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
	return []byte(`{"schema_version":"run-manifest.v2","run_id":"abcdefghijklmnop","repository":{"owner":"acme","name":"widget","id":1},"pull_request":3,"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","merge_base_commit":"cccccccccccccccccccccccccccccccccccccccc","selected_reviewers":["codex"],"prepared_at":"2026-09-04T00:00:00Z","artifacts":[{"path":"checkout.tar.gz","size_bytes":1,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"path":"diff.patch","size_bytes":1,"sha256":"18ac3e7343f016890c510e93f935261169d9e3f565436429830faf0934f4f8e4"}]}` + "\n")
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

func publishTestWorkContext(t *testing.T, raw []byte, run string) context.Context {
	ctx, _ := stageprogress.With(t.Context(), false)
	execution := "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewer-ReviewMachine-0123456789ab:" + run
	ctx = WorkContext(ctx, "finalize", raw, execution)
	return logctx.With(ctx, logctx.TaskARN, logbudget.TaskARN)
}

func TestPublishDatabaseFailureIsCorrelatedAndClassified(t *testing.T) {
	store, _, _ := failedProviderPublish(t)
	t.Setenv(postgres.DatabaseURLEnv, "postgres://mar:PRIVATE_PASSWORD@"+rejectingPostgres(t)+"/mar?sslmode=disable")
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize").With(logctx.TaskARN, logbudget.TaskARN))
	defer slog.SetDefault(prior)
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)

	out, err := Publish(publishTestWorkContext(t, raw, "abcdefghijklmnop"), raw, Host{Store: store})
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
	if out.Status != StatusStageFailed || out.Message != "database connection failed (authentication_failed, SQLSTATE 28P01) after 1 attempt" {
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
	logbudgettest.Check(t, logbudget.PublishStage, logs.Bytes())
}

func TestPublicationOutcomeReportsAcceptedReviewAsPublished(t *testing.T) {
	failed := errors.New("review response could not be verified")
	accepted := &postgres.Publication{ReviewID: 0}
	for _, tc := range []struct {
		name                         string
		result                       publish.Result
		err                          error
		status, publication, history string
	}{
		{"created then failed", publish.Result{Created: true, Publication: accepted}, failed, StatusStageFailed, "published", "not_recorded"},
		{"reused then failed", publish.Result{Reused: true, Publication: accepted}, failed, StatusStageFailed, "published", "not_recorded"},
		{"failed before publication", publish.Result{}, failed, StatusStageFailed, "", ""},
		{"recorded with publication", publish.Result{Classification: "success", Publication: accepted}, nil, StatusRecorded, "published", "recorded"},
		{"recorded without publication", publish.Result{Classification: "all_reviewers_failed"}, nil, StatusRecorded, "not_published", "recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := publicationOutcome(tc.result, tc.err)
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
	probeErr        error
	prepareProbeErr error
	failFirstRead   string
	reads           map[string]int
}

func (s *probingStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if strings.HasSuffix(key, "/"+artifacts.PrepareResultPath) && s.prepareProbeErr != nil {
		return false, s.prepareProbeErr
	}
	if s.probeErr != nil && !strings.HasSuffix(key, "/"+artifacts.PrepareResultPath) {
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
	fail := key == s.failFirstRead && s.reads[key] == 1
	s.mu.Unlock()
	if fail {
		return 0, "", errors.New("read interrupted")
	}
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

func publishRequestFor(normID string) PublishRequest {
	return PublishRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", ConsolidationAttemptID: normID,
		Providers: []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}}}
}

// An uncommitted completion manifest is reported as not committed, not as
// the 403 S3 answers for an absent key under a conditioned ListBucket.
func TestCompletionManifestAbsenceIsNotCommitted(t *testing.T) {
	normKey := "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz"
	providerKey := "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
	denied := artifacts.ServiceFailure(context.Background(), "S3", "ListObjectsV2", normKey, stageServiceError{code: "AccessDenied", status: 403})
	for _, tc := range []struct {
		name, remove, message string
		probeErr              error
		noProbe               bool
	}{
		{name: "normalization absent", remove: normKey, message: "Consolidate did not save its result"},
		{name: "provider absent", remove: providerKey, message: "a reviewer did not save its result"},
		{name: "normalization not found without probe", remove: normKey, message: "Consolidate did not save its result", noProbe: true},
		{name: "denied probe is a failure", probeErr: denied, message: "MAR could not read a reviewer's saved result"},
		{name: "present manifests", message: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem, _, _ := consolidationPublish(t, "success")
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
			req, err := RequestFromExactKeys(context.Background(), store, publishRequestFor("aggregatenorm000"))
			if tc.message == "" {
				if err != nil || req.ConsolidationAttempt == nil || len(req.ProviderAttempts) != 1 {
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
// of the generic step-failed message.
func TestPublicationManifestFailuresAreAuthored(t *testing.T) {
	t.Run("invalid provider manifest", func(t *testing.T) {
		store, _, _ := consolidationPublish(t, "success")
		put(store, "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz", []byte("{\"schema_version\":\"PRIVATE_NOT_A_MANIFEST\"}\n"))
		_, err := RequestFromExactKeys(context.Background(), store, publishRequestFor("aggregatenorm000"))
		if got := withFailureDetail(Outcome{}, err).Message; got != "a reviewer's saved result is damaged or does not match this run" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
	t.Run("normalization manifest changed after resolution", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "")
		store, run, req := consolidationPublish(t, "success")
		put(store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", []byte("{}\n"))
		_, err := publicationPublisher(context.Background(), Host{Mint: func(context.Context, string, string, bool) (string, error) {
			t.Fatal("minted a token for an unverified normalization")
			return "", nil
		}}, store, "mar-dev-bucket", run, req)
		if got := withFailureDetail(Outcome{}, err).Message; got != "the saved Consolidate result is damaged or does not match this run" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
	t.Run("run manifest changed after resolution", func(t *testing.T) {
		store, _, req := consolidationPublish(t, "success")
		put(store, "runs/abcdefghijklmnop/prepare/result.json.gz", []byte("{}\n"))
		_, err := readRunManifest(context.Background(), store, "mar-dev-bucket", req)
		if got := withFailureDetail(Outcome{}, err).Message; got != "Prepare result gzip header is invalid" {
			t.Fatalf("message=%q err=%v", got, err)
		}
	})
}

// Every Publish failure before publish.Run names its phase on the outcome
// and on the stage_failure record, which is the summary for these failures.
func TestPublishPreRunFailuresNamePhase(t *testing.T) {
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
		{name: "task metadata unavailable", raw: valid, phase: "capture_task_metadata", metadata: "invalid", diagnosticsIncomplete: true,
			store: func(*testing.T) artifacts.Store { return &memStore{} }},
		{name: "missing run manifest", raw: valid, phase: "resolve_finalization_artifacts", message: "MAR could not read this run's saved record",
			store: func(*testing.T) artifacts.Store { return &memStore{} }},
		{name: "uncommitted normalization", raw: valid, phase: "resolve_finalization_artifacts", message: "Consolidate did not save its result",
			store: func(t *testing.T) artifacts.Store {
				mem, _, _ := consolidationPublish(t, "success")
				delete(mem.objects, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz")
				return &probingStore{memStore: mem}
			}},
		{name: "database secret missing", raw: valid, phase: "database_credentials", message: "database secret is not configured",
			store: func(t *testing.T) artifacts.Store { mem, _, _ := failedProviderPublish(t); return mem }},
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
			out, err := Publish(context.Background(), []byte(tc.raw), host)
			if err == nil || out.Status != StatusStageFailed || out.Phase != tc.phase || out.DiagnosticsIncomplete != tc.diagnosticsIncomplete {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if host.Store != nil {
				result := requirePublishResult(t, host.Store, "abcdefghijklmnop", 0, 0)
				if result.Outcome != "failed" || result.FailurePhase != tc.phase || result.Classification != out.Classification {
					t.Fatalf("failed result=%+v", result.TaskFacts)
				}
			}
			if tc.message != "" && out.Message != tc.message {
				t.Fatalf("message=%q", out.Message)
			}
			if out.Message == "this step failed; check the MAR logs for details" || out.Message == "" {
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
	providerRaw := fixtureReviewResult(t, provider)
	put(store, "runs/"+runID+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runBody, []byte("d")))
	put(store, "runs/"+runID+"/"+manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, "codexattempt0001"), providerRaw)
	return store, runID
}

func requireDatabase(t *testing.T) {
	t.Helper()
	if postgres.URLFromEnv() == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
}

func TestPublishRecordsHistoryForAllFailedRun(t *testing.T) {
	requireDatabase(t)
	store, runID := uniqueFailedProviderRun(t)
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "cloudstage"))
	defer slog.SetDefault(prior)
	raw := []byte(`{"run_id":"` + runID + `","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	observed := &publishResultStore{memStore: store}
	out, err := Publish(context.Background(), raw, Host{Store: observed})
	if !slices.Equal(observed.writes, []string{"runs/" + runID + "/publish/0-0/result.json"}) {
		t.Fatalf("skipped task wrote %v", observed.writes)
	}
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.NativeFailed) || out.Publication != "not_published" || out.History != "recorded" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	requireFailedProviderHistory(t, runID)
	result := requirePublishResult(t, store, runID, 0, 0)
	if result.Outcome != "skipped" || result.Classification != string(reviewer.NativeFailed) ||
		result.HistoryRunID != runID || result.GitHubReviewID != 0 || result.Marker != "" {
		t.Fatalf("skipped result=%+v", result.TaskFacts)
	}
	requireResultMatchesHistory(t, result)
	records := decodeLogRecords(t, logs.Bytes())
	for _, record := range records {
		if record["msg"] == "stage_failure" || record["msg"] == "finalization_completed" {
			t.Fatalf("successful Publish logged %v", record)
		}
		// Every provider failed, so no publication token is minted.
		if record["msg"] == logctx.PhaseMessage && record["operation"] == "mint_github_token" {
			t.Fatalf("Publish without publication logged a token mint: %v", record)
		}
	}
}

// publishResultStore observes all task writes and implements S3 conditional creation.
type publishResultStore struct {
	*memStore
	writes      []string
	resultReads int
	refuse      bool
}

func (s *publishResultStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	s.writes = append(s.writes, key)
	if s.refuse {
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, stageServiceError{code: "AccessDenied", status: 403})
	}
	if exists, _ := s.ExactObjectExists(ctx, bucket, key); exists {
		return artifacts.ErrAlreadyExists
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

func (s *publishResultStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, limit int64) (int64, string, error) {
	if strings.Contains(key, "/publish/") {
		s.resultReads++
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, limit)
}

func requirePublishResult(t *testing.T, store artifacts.Store, run string, generation int64, redrive int32) publish.TaskResult {
	t.Helper()
	key := fmt.Sprintf("runs/%s/publish/%d-%d/result.json", run, generation, redrive)
	var body bytes.Buffer
	if _, _, err := store.GetExact(t.Context(), "mar-dev-bucket", key, &body, artifacts.MaxManifestBytes); err != nil {
		t.Fatal(err)
	}
	result, err := publish.DecodeTaskResult(body.Bytes(), run, generation, redrive)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func requireResultMatchesHistory(t *testing.T, result publish.TaskResult) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var id int64
	var url, login string
	var finalizedAt time.Time
	err = conn.QueryRow(t.Context(), `
SELECT COALESCE(github_review_id, 0), COALESCE(github_review_url, ''), COALESCE(publisher_login, ''), finalized_at
  FROM review_runs WHERE run_id = $1`, result.RunID).Scan(&id, &url, &login, &finalizedAt)
	if err != nil {
		t.Fatal(err)
	}
	if result.HistoryRunID != result.RunID || result.GitHubReviewID != id ||
		result.GitHubReviewURL != url || result.PublisherLogin != login ||
		result.FinalizedAt == nil || !result.FinalizedAt.Equal(finalizedAt) {
		t.Fatalf("result facts %+v disagree with committed ID %d, URL %q, login %q and finalization time %s",
			result.TaskFacts, id, url, login, finalizedAt.Format(time.RFC3339Nano))
	}
}

func TestPublishRecordsResultAndRecoversWithoutRepublishing(t *testing.T) {
	requireDatabase(t)
	for _, loseResult := range []bool{false, true} {
		t.Run(fmt.Sprintf("lose_result_%t", loseResult), func(t *testing.T) {
			mem, runID, fixture := publishedFixtureRun(t)
			var req PublishRequest
			if err := json.Unmarshal(fixture, &req); err != nil {
				t.Fatal(err)
			}
			req.SkipGitHub = false
			req.RedriveCount = 2
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			store := &publishResultStore{memStore: mem, refuse: loseResult}
			prepared, err := stage.LoadRunManifest(t.Context(), mem, req.Bucket, runID)
			if err != nil {
				t.Fatal(err)
			}
			run := prepared.Manifest
			gh := t.TempDir()
			postLog := filepath.Join(gh, "posted")
			if err := os.WriteFile(filepath.Join(gh, "head"), []byte(run.HeadCommit), 0o600); err != nil {
				t.Fatal(err)
			}
			reviewID := (fixtureReviewID(runID) & ((1 << 50) - 1)) + 1
			if err := os.WriteFile(filepath.Join(gh, "review-id"), []byte(fmt.Sprint(reviewID)), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GH_TOKEN", "")
			t.Setenv("PATH", gh)
			script := `#!/bin/sh
case " $* " in
  *" graphql "*) printf '%s' '{"data":{"viewer":{"login":"mar-test"}}}' ;;
  *" --paginate "*) printf '%s' '[[]]' ;;
  *" --method POST "*)
    /bin/cat >> "${0%/*}/posted"
    printf '\n' >> "${0%/*}/posted"
    printf '{"id":%s,"html_url":"https://example.invalid/review/72","commit_id":"%s","user":{"login":"mar-test"}}' "$(/bin/cat "${0%/*}/review-id")" "$(/bin/cat "${0%/*}/head")" ;;
  *) exit 10 ;;
esac
`
			if err := os.WriteFile(filepath.Join(gh, "gh"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "finalize").With(logctx.TaskARN, logbudget.TaskARN))
			t.Cleanup(func() { slog.SetDefault(prior) })
			now := time.Date(2026, 11, 22, 12, 0, 0, 123456789, time.UTC)
			finalizedAt := now.Truncate(time.Microsecond)
			host := Host{Store: store, Mint: mintedToken, Now: func() time.Time { return now }}
			key := "runs/" + runID + "/publish/0-2/result.json"
			ctx := publishTestWorkContext(t, raw, runID)
			out, err := Publish(ctx, raw, host)
			if err != nil || out.Status != StatusRecorded || out.Publication != "published" || out.History != "recorded" ||
				out.DiagnosticsIncomplete != loseResult || !slices.Equal(store.writes, []string{key}) || store.resultReads != 0 {
				t.Fatalf("first Publish outcome=%+v writes=%v reads=%d err=%v", out, store.writes, store.resultReads, err)
			}
			first := slices.Clone(mem.objects[key])
			if loseResult {
				lost := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "publish_result_storage_failed")
				if lost["key"] != key || lost["run_id"] != runID || lost["outcome"] != "published" || lost["fixture"] != false ||
					lost["github_review_id"] != float64(reviewID) || lost["history_run_id"] != runID {
					t.Fatalf("result loss record=%v", lost)
				}
				if first != nil {
					t.Fatal("refused write left a result")
				}
			} else {
				requireResultMatchesHistory(t, requirePublishResult(t, mem, runID, 0, 2))
			}
			logbudgettest.Check(t, logbudget.PublishStage, logs.Bytes())
			logs.Reset()
			store.refuse = false
			store.writes = nil
			now = now.Add(time.Hour)
			out, err = Publish(ctx, raw, host)
			wantReads := 1
			if loseResult {
				wantReads = 0
			}
			if err != nil || out.Status != StatusRecorded || out.Publication != "published" || out.DiagnosticsIncomplete ||
				!slices.Equal(store.writes, []string{key}) || store.resultReads != wantReads ||
				(!loseResult && !bytes.Equal(first, mem.objects[key])) {
				t.Fatalf("retry outcome=%+v writes=%v reads=%d err=%v", out, store.writes, store.resultReads, err)
			}
			logbudgettest.Check(t, logbudget.PublishStage, logs.Bytes())
			post, err := os.ReadFile(postLog)
			if err != nil || bytes.Count(post, []byte("\n")) != 1 {
				t.Fatalf("expected one review POST, got %q err=%v", post, err)
			}
			result := requirePublishResult(t, mem, runID, 0, 2)
			if result.Outcome != "published" || result.Classification != string(reviewer.Success) ||
				result.GitHubReviewID != reviewID || result.Marker != publish.MarkerLine(runID) || result.HistoryRunID != runID ||
				result.GitHubReviewURL != "https://example.invalid/review/72" || result.PublisherLogin != "mar-test" ||
				result.FinalizedAt == nil || !result.FinalizedAt.Equal(finalizedAt) ||
				result.InlineComments == nil || result.SourceFindings == nil || result.FidelityWarnings == nil {
				t.Fatalf("published result=%+v", result.TaskFacts)
			}
			requireResultMatchesHistory(t, result)
			for _, name := range []string{"decode_request", "verify_artifacts", "database_history_write", "github_query"} {
				if !slices.ContainsFunc(result.Measurements.Events, func(event telemetry.Event) bool {
					return event.Name == name && event.Phase == "completed" && event.DurationMS != nil
				}) {
					t.Fatalf("missing %s duration", name)
				}
			}
		})
	}
}

func TestPublishMarkerLookupFailureKeepsKnownFacts(t *testing.T) {
	requireDatabase(t)
	mem, runID, fixture := publishedFixtureRun(t)
	var req PublishRequest
	if err := json.Unmarshal(fixture, &req); err != nil {
		t.Fatal(err)
	}
	req.SkipGitHub = false
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	gh := t.TempDir()
	t.Setenv("PATH", gh)
	t.Setenv("GH_TOKEN", "")
	script := `#!/bin/sh
case " $* " in
  *" graphql "*) printf '%s' '{"data":{"viewer":{"login":"mar-test"}}}' ;;
  *" --paginate "*) printf 'HTTP/1.1 502 Bad Gateway\r\n\r\n'; exit 1 ;;
  *) exit 10 ;;
esac
`
	if err := os.WriteFile(filepath.Join(gh, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	logs := logbudgettest.Capture(t, "finalize", logctx.TaskARN, logbudget.TaskARN)
	store := &publishResultStore{memStore: mem}
	out, err := Publish(publishTestWorkContext(t, raw, runID), raw, Host{Store: store, Mint: mintedToken})
	logbudgettest.Check(t, logbudget.PublishStage, logs.Bytes())
	key := "runs/" + runID + "/publish/0-0/result.json"
	if err == nil || out.Phase != "github" || !slices.Equal(store.writes, []string{key}) {
		t.Fatalf("marker lookup outcome=%+v writes=%v err=%v", out, store.writes, err)
	}
	result := requirePublishResult(t, mem, runID, 0, 0)
	if result.Outcome != "failed" || result.FailurePhase != "github" ||
		result.Marker != publish.MarkerLine(runID) || result.SourceFindings == nil || result.InlineComments == nil ||
		result.FidelityWarnings == nil || result.GitHubReviewID != 0 || result.HistoryRunID != "" ||
		result.FinalizedAt != nil || result.GitHubReviewURL != "" || result.PublisherLogin != "" {
		t.Fatalf("result facts=%+v", result.TaskFacts)
	}
	lines := decodeLogRecords(t, logs.Bytes())
	failure := onlyRecord(t, lines, "stage_failure")
	if failure["execution_arn"] == nil || failure["task_arn"] != logbudget.TaskARN || failure["generation"] != float64(0) {
		t.Fatalf("expected deployed correlation on the failure record: %v", failure)
	}
	var cleanupSequence []any
	for _, line := range lines {
		if line["msg"] != logctx.PublishPhaseMessage {
			continue
		}
		switch line["operation"] {
		case "release_publication_lock", "cleanup_publish", "write_publish_result":
			cleanupSequence = append(cleanupSequence, line["operation"], line["phase"])
		}
	}
	if !slices.Equal(cleanupSequence, []any{
		"release_publication_lock", "started", "release_publication_lock", "completed",
		"cleanup_publish", "started", "cleanup_publish", "completed",
		"write_publish_result", "started", "write_publish_result", "completed",
	}) {
		t.Fatalf("cleanup and write phase sequence: %v", cleanupSequence)
	}
	for operation, want := range map[string]string{
		"load_publish_input": "success", "database_publication_lock": "success", "verify_artifacts": "success",
		"prepare_publisher": "success", "github_marker_lookup": "failed", "write_publish_result": "success",
	} {
		var phases []any
		for _, line := range lines {
			if line["msg"] != "publish_phase" || line["operation"] != operation {
				continue
			}
			phases = append(phases, line["phase"])
			if line["level"] != "INFO" || line["run_id"] != runID || line["task_arn"] != nil ||
				line["execution_arn"] != nil || line["normalization_attempt_id"] != nil || line["generation"] != nil ||
				line["phase"] == "completed" && (line["outcome"] != want || line["duration_ms"] == nil) {
				t.Fatalf("unexpected Publish phase log: %v", line)
			}
		}
		if !slices.Equal(phases, []any{"started", "completed"}) {
			t.Fatalf("%s phase logs=%v", operation, phases)
		}
	}
}

type panickingPublishInputStore struct{ *publishResultStore }

func (panickingPublishInputStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	panic("synthetic hydration panic")
}

func TestPublishCompletesInputPhaseOnPanic(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	store := &publishResultStore{memStore: &memStore{}}
	raw := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket",
		"normalization_attempt_id":"aggregatenorm000","stored_input":{"size_bytes":100,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`)
	records := captureStageLogs(t)
	defer func() {
		if got := recover(); got != "synthetic hydration panic" {
			t.Fatalf("panic=%v", got)
		}
		var phases []any
		for _, record := range records() {
			if record["msg"] == logctx.PublishPhaseMessage && record["operation"] == "load_publish_input" {
				phases = append(phases, record["phase"], record["outcome"])
			}
		}
		if !slices.Equal(phases, []any{"started", nil, "completed", "failed"}) || len(store.writes) != 0 {
			t.Fatalf("input phase logs=%v artifact writes=%v", phases, store.writes)
		}
	}()
	_, _ = Publish(t.Context(), raw, Host{Store: panickingPublishInputStore{store}})
}

func TestPublishCompletesPublisherReadinessOnPanic(t *testing.T) {
	requireDatabase(t)
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	mem, _, fixture := publishedFixtureRun(t)
	var req PublishRequest
	if err := json.Unmarshal(fixture, &req); err != nil {
		t.Fatal(err)
	}
	req.SkipGitHub = false
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	store := &publishResultStore{memStore: mem}
	records := captureStageLogs(t)
	defer func() {
		if got := recover(); got != "synthetic token minting panic" {
			t.Fatalf("panic=%v", got)
		}
		var phases []any
		for _, record := range records() {
			if record["msg"] == logctx.PublishPhaseMessage && record["operation"] == "prepare_publisher" {
				phases = append(phases, record["phase"], record["outcome"])
			}
		}
		if !slices.Equal(phases, []any{"started", nil, "completed", "failed"}) || len(store.writes) != 0 {
			t.Fatalf("publisher readiness logs=%v artifact writes=%v", phases, store.writes)
		}
	}()
	_, _ = Publish(t.Context(), raw, Host{Store: store, Mint: func(context.Context, string, string, bool) (string, error) {
		panic("synthetic token minting panic")
	}})
}

func TestPublishFailedResumeRecordsItsGenerationAndRedrive(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	store := &publishResultStore{memStore: &memStore{}}
	out, err := Publish(t.Context(), []byte(`{
		"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket",
		"normalization_attempt_id":"aggregatenorm000","stored_input_path":"recovery/4/execution-input.json","redrive_count":2,
		"stored_input":{"size_bytes":100,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	}`), Host{Store: store})
	key := "runs/abcdefghijklmnop/publish/4-2/result.json"
	if err == nil || out.Phase != "hydrate_input" || !slices.Equal(store.writes, []string{key}) {
		t.Fatalf("outcome=%+v writes=%v err=%v", out, store.writes, err)
	}
	result := requirePublishResult(t, store, "abcdefghijklmnop", 4, 2)
	if result.Outcome != "failed" || result.FailurePhase != "hydrate_input" {
		t.Fatalf("result=%+v", result.TaskFacts)
	}
}

// requireFailedProviderHistory reads the committed history of a
// uniqueFailedProviderRun: one historyRecorded, unpublished run and its one failed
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
		historyRecorded, unpublished            bool
		stage, attempt, outcome, classification string
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.historyRecorded, &x.unpublished, &x.stage, &x.attempt, &x.outcome, &x.classification)
	})
	want := []row{{true, true, "provider", "codexattempt0001", "failed", string(reviewer.NativeFailed)}}
	if err != nil || len(got) != 1 || got[0] != want[0] {
		t.Fatalf("stored history=%+v err=%v, want %+v", got, err, want)
	}
}

// publishedFixtureRun drives the fixture pipeline (review, normalization and
// consolidation) for one reviewer under a fresh run ID, so real PostgreSQL history
// from other runs cannot collide. It returns the store and the Publish
// request for that run.
func publishedFixtureRun(t *testing.T) (*memStore, string, []byte) {
	t.Helper()
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	store, providers := fixtureRunWithID(t, runID, "codex")
	p := providers[0]
	if out, err := runStage(t, Review, store, ReviewRequest{RunID: runID, Bucket: "mar-dev-bucket", Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, Fixture: true}); err != nil || out.Status != StatusRecorded {
		t.Fatalf("review: %+v %v", out, err)
	}
	normalize := normalizeRequest(p)
	normalize.RunID = runID
	if out, err := runStage(t, Normalize, store, normalize); err != nil || out.Status != StatusRecorded {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	if out, err := runStage(t, Consolidate, store, ConsolidateRequest{RunID: runID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true}); err != nil || out.Classification != string(reviewer.Success) {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	raw, err := json.Marshal(PublishRequest{RunID: runID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true, SkipGitHub: true})
	if err != nil {
		t.Fatal(err)
	}
	return store, runID, raw
}

// A publishable run verifies the grouped review, publishes it once through
// the (fixture) publisher and records history that names that publication.
// The fixture publisher is the only one cloudstage can drive without GitHub,
// so the stage reports publication=skipped_fixture; GitHub publication itself
// is covered through publish.Run with a fake gh.
func TestPublishRecordsPublishedFixtureReview(t *testing.T) {
	requireDatabase(t)
	store, runID, raw := publishedFixtureRun(t)
	records := captureStageLogs(t)
	observed := &publishResultStore{memStore: store}
	host := Host{Store: observed}
	out, err := Publish(context.Background(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) || out.Publication != "skipped_fixture" || out.History != "recorded" || out.DiagnosticsIncomplete {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	for _, record := range records() {
		if record["msg"] == "stage_failure" || record["msg"] == "finalization_completed" {
			t.Fatalf("successful Publish logged %v", record)
		}
	}
	result := requirePublishResult(t, store, runID, 0, 0)
	if !result.Fixture || result.Outcome != "skipped" || result.GitHubReviewID != fixtureReviewID(runID) ||
		result.GitHubReviewURL != "https://example.invalid/reviews/"+runID || result.PublisherLogin != "fixture" {
		t.Fatalf("fixture result=%+v", result.TaskFacts)
	}
	requireResultMatchesHistory(t, result)

	observed.refuse = true
	out, err = Publish(t.Context(), raw, host)
	if err != nil || out.Status != StatusRecorded || !out.DiagnosticsIncomplete {
		t.Fatalf("fixture result storage failure: outcome=%+v err=%v", out, err)
	}
	lost := onlyRecord(t, records(), "publish_result_storage_failed")
	if lost["fixture"] != true || lost["github_review_id"] != nil || lost["fixture_review_id"] != fmt.Sprint(result.GitHubReviewID) {
		t.Fatalf("fixture result loss record=%v", lost)
	}
}

func (m *memStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

// A Publish task whose review may no longer write (its registration was
// finished by an update, or the writer gate is closed) fails like any other
// refused write: one classified stage_failure, nothing published or recorded.
func TestPublishRefusedByLifecycleRecordsNothing(t *testing.T) {
	requireDatabase(t)
	store, runID, raw := publishedFixtureRun(t)
	records := captureStageLogs(t)
	checks := 0
	refuse := func(context.Context) error { checks++; return maintenance.ErrPaused }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := Publish(ctx, raw, Host{Store: store, AuthorizeWrite: refuse})
	if !errors.Is(err, maintenance.ErrPaused) || checks != 1 || out.Status != StatusStageFailed || out.Phase != "lifecycle" || out.History == "recorded" || out.Publication == "published" {
		t.Fatalf("outcome=%+v err=%v checks=%d", out, err, checks)
	}
	failure := onlyRecord(t, records(), "stage_failure")
	if failure["level"] != "ERROR" || failure["run_id"] != runID || failure["phase"] != "lifecycle" || failure["message"] != out.Message {
		t.Fatalf("stage_failure=%v", failure)
	}
	db, err := postgres.OpenWithResume(ctx, postgres.URLFromEnv(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if stored, err := db.ExistingPublication(ctx, runID); err != nil || stored != nil {
		t.Fatalf("refused Publish recorded history: %+v err=%v", stored, err)
	}
}

// A review retired while Publish's history transaction ran must record
// nothing; it reports what a failed history write reports.
func TestPublishRetiredBeforeHistoryCommitRecordsNothing(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := Publish(ctx, raw, Host{Store: store, AuthorizeWrite: retireAtCommit})
	if !errors.Is(err, maintenance.ErrPaused) || checks != 2 || out.Status != StatusStageFailed || out.Phase != "lifecycle" || out.Publication != "skipped_fixture" || out.History != "not_recorded" {
		t.Fatalf("outcome=%+v err=%v checks=%d", out, err, checks)
	}
	if failure := onlyRecord(t, records(), "stage_failure"); failure["phase"] != "lifecycle" || failure["run_id"] != runID {
		t.Fatalf("stage_failure=%v", failure)
	}
	db, err := postgres.OpenWithResume(ctx, postgres.URLFromEnv(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if stored, err := db.ExistingPublication(ctx, runID); err != nil || stored != nil {
		t.Fatalf("history committed after the lifecycle refused it: %+v err=%v", stored, err)
	}
	result := requirePublishResult(t, store, runID, 0, 0)
	if result.Outcome != "failed" || result.HistoryRunID != "" || result.FinalizedAt != nil ||
		result.GitHubReviewID != 0 || result.GitHubReviewURL != "" || result.PublisherLogin != "" {
		t.Fatalf("rolled-back publication result=%+v", result.TaskFacts)
	}
}

func fixtureReviewResult(t *testing.T, m manifests.ProviderAttempt) []byte {
	t.Helper()
	var native []byte
	if m.NativeOutput != nil {
		native = []byte("Valid synthetic review.")
		n, sum := artifacts.HashBytes(native)
		m.NativeOutput = &manifests.RetainedObject{SizeBytes: n, SHA256: sum}
	}
	raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, NativeOutput: native, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
