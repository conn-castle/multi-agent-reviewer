package cloudstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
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
	_, err = RequestFromExactKeys(context.Background(), store, FinalizeRequest{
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
			cause := artifacts.ServiceFailure("S3", "GetObject", key, stageServiceError{code: "AccessDenied", status: 403})
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			_, err := RequestFromExactKeys(telemetry.Local(context.Background(), "finalize", req.RunID), finalizationReadFailure{store, key, cause}, FinalizeRequest{RunID: req.RunID, Bucket: req.Bucket, NormalizationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}})
			if !errors.Is(err, cause) {
				t.Fatalf("lost service cause: %v", err)
			}
			for _, text := range []string{key, "AccessDenied", "request-456", "download_manifest"} {
				if !strings.Contains(logs.String(), text) {
					t.Fatalf("missing diagnostic %s: %s", text, logs.String())
				}
			}
		})
	}
}

func TestSkipPublisherUsesReservedReviewIDs(t *testing.T) {
	pub := skipPublisher{runID: "abcdefghijklmnop"}
	first, err := pub.Create(context.Background(), "acme", "widget", 1, finalize.ReviewRequest{CommitID: stringsRepeat("b", 40)})
	if err != nil || first == nil {
		t.Fatalf("create err=%v pub=%v", err, first)
	}
	if first.ReviewID <= fixtureReviewIDBase {
		t.Fatalf("review id %d is not in the reserved fixture range", first.ReviewID)
	}
	again, err := pub.Create(context.Background(), "acme", "widget", 1, finalize.ReviewRequest{CommitID: stringsRepeat("b", 40)})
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
	norm := manifests.NormalizationAttempt{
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
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "normalization-instruction.v6"},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v3"},
		ModelInput:             &manifests.RetainedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
		Input: &manifests.NormalizationInput{
			RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 8, SHA256: validSHA},
			Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: 8, SHA256: validSHA},
			ModelInput:  manifests.LinkedObject{Path: "model-input", SizeBytes: 8, SHA256: validSHA},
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
		norm.DraftOutput = &manifests.RetainedObject{Path: "draft-output", SizeBytes: 1, SHA256: validSHA}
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
