package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestTaskResultRetriesTransientS3Put(t *testing.T) {
	const run = "abcdefghijklmnop"
	const path = "/mar-test-bucket/runs/abcdefghijklmnop/publish/3-2/result.json"
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || r.URL.Path != path || r.Header.Get("If-None-Match") != "*" {
			t.Errorf("unexpected S3 request %s %s, conditional header %q, error %v",
				r.Method, r.URL.Path, r.Header.Get("If-None-Match"), err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	store := &artifacts.S3{Client: s3.New(s3.Options{
		Region: "us-east-1", UsePathStyle: true, BaseEndpoint: aws.String(server.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:  server.Client(),
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, trace := telemetry.Collect(ctx, "finalize", run)
	finalizedAt := time.Now().UTC().Truncate(time.Microsecond)
	r := TaskResult{
		SchemaVersion: TaskResultSchema, RunID: run, Generation: 3, RedriveCount: 2,
		TaskFacts:    TaskFacts{Outcome: "skipped", Classification: "no_publishable_review", HistoryRunID: run, FinalizedAt: &finalizedAt},
		Measurements: trace.Measurements(ctx),
	}
	if err := WriteTaskResult(ctx, store, "mar-test-bucket", r); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("expected two identical conditional PUT bodies, got %d requests", len(bodies))
	}
	if _, err := DecodeTaskResult(bodies[1], run, 3, 2); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeTaskResultPublicationFacts(t *testing.T) {
	const run = "abcdefghijklmnop"
	const reviewID = int64(4611686018427387905)
	const at = "2026-11-22T12:00:00.123456Z"
	ctx, trace := telemetry.Collect(t.Context(), "finalize", run)
	current := map[string]any{
		"schema_version": TaskResultSchema, "run_id": run, "generation": 0, "redrive_count": 0,
		"outcome": "skipped", "classification": "success", "fixture": true, "history_run_id": run,
		"github_review_id": "4611686018427387905", "github_review_url": "https://example.invalid/fixture",
		"publisher_login": "fixture", "finalized_at": at, "marker": MarkerLine(run), "measurements": trace.Measurements(ctx),
	}
	legacy := maps.Clone(current)
	legacy["schema_version"], legacy["outcome"], legacy["github_review_id"] = "publish-result.v1", "published", 451
	for _, key := range []string{"fixture", "github_review_url", "publisher_login", "finalized_at"} {
		delete(legacy, key)
	}
	legacyNoReview := maps.Clone(legacy)
	legacyNoReview["outcome"] = "skipped"
	unpublished := maps.Clone(current)
	for _, key := range []string{"github_review_id", "github_review_url", "publisher_login"} {
		delete(unpublished, key)
	}
	failed := maps.Clone(unpublished)
	failed["outcome"], failed["classification"], failed["failure_phase"] = "failed", "finalizer_failed", "database"
	delete(failed, "history_run_id")
	delete(failed, "finalized_at")
	for _, tc := range []struct {
		name string
		base map[string]any
		edit map[string]any
		ok   bool
		id   int64
	}{
		{name: "exact fixture ID", base: current, ok: true, id: reviewID},
		{name: "legacy numeric ID", base: legacy, ok: true, id: 451},
		{name: "legacy zero ID as absent", base: legacyNoReview, edit: map[string]any{"github_review_id": 0}, ok: true},
		{name: "legacy null ID as absent", base: legacyNoReview, edit: map[string]any{"github_review_id": json.RawMessage("null")}, ok: true},
		{name: "legacy string ID", base: legacy, edit: map[string]any{"github_review_id": "451"}},
		{name: "v2 numeric ID", base: current, edit: map[string]any{"github_review_id": reviewID}},
		{name: "explicit zero ID", base: unpublished, edit: map[string]any{"github_review_id": "0"}},
		{name: "null ID", base: unpublished, edit: map[string]any{"github_review_id": json.RawMessage("null")}},
		{name: "ID with leading zero", base: current, edit: map[string]any{"github_review_id": "0451"}},
		{name: "ID with plus sign", base: current, edit: map[string]any{"github_review_id": "+451"}},
		{name: "missing time", base: current, edit: map[string]any{"finalized_at": nil}},
		{name: "sub-microsecond time", base: current, edit: map[string]any{"finalized_at": "2026-11-22T12:00:00.1234567Z"}},
		{name: "impossible calendar date", base: current, edit: map[string]any{"finalized_at": "2026-02-30T12:00:00Z"}},
		{name: "numeric offset", base: current, edit: map[string]any{"finalized_at": "2026-11-22T12:00:00.123456+00:00"}},
		{name: "empty history ID on unconfirmed write", base: failed, edit: map[string]any{"history_run_id": ""}, ok: true},
		{name: "time on unconfirmed write", base: failed, edit: map[string]any{"finalized_at": at}},
		{name: "URL on unconfirmed write", base: failed, edit: map[string]any{"github_review_url": "https://example.invalid/fixture"}},
		{name: "mixed case URL on unconfirmed write", base: failed, edit: map[string]any{"GitHub_Review_URL": "x"}},
		{name: "mixed case login alongside canonical login", base: current, edit: map[string]any{"Publisher_Login": "bad-alias"}},
		{name: "login on legacy result", base: legacy, edit: map[string]any{"publisher_login": "fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := maps.Clone(tc.base)
			for k, v := range tc.edit {
				if v == nil {
					delete(doc, k)
				} else {
					doc[k] = v
				}
			}
			body, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			result, err := DecodeTaskResult(body, run, 0, 0)
			if (err == nil) != tc.ok || tc.ok && result.GitHubReviewID != tc.id {
				t.Fatalf("decode returned ID %d, err=%v", result.GitHubReviewID, err)
			}
			if tc.ok && tc.id == reviewID && (result.FinalizedAt == nil || result.FinalizedAt.Format(time.RFC3339Nano) != at) {
				t.Fatalf("decoded finalization time=%v, want %s", result.FinalizedAt, at)
			}
		})
	}
}

func TestDecodeTaskResultRequiresExactKeys(t *testing.T) {
	const run = "abcdefghijklmnop"
	const body = `{
		"schema_version":"publish-result.v2","run_id":"abcdefghijklmnop","generation":0,"redrive_count":0,
		"outcome":"skipped","classification":"success","fixture":true,"history_run_id":"abcdefghijklmnop",
		"finalized_at":"2026-11-22T12:00:01Z",
		"measurements":{"events":[{"version":"stage-timing.v1","name":"stage","phase":"completed",
			"time":"2026-11-22T12:00:01Z","elapsed_ms":1,"run_id":"abcdefghijklmnop","stage":"finalize"}],
			"task":{"version":"task-timing.v1","TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/publish",
				"Containers":[{"KnownStatus":"RUNNING"}]}},
		"resources":{"Fixture":12,"test":{"History_Run_ID":"free form"}}
	}`
	valid, err := DecodeTaskResult([]byte(body), run, 0, 0)
	if err != nil || valid.SchemaVersion != TaskResultSchema {
		t.Fatalf("exact result returned schema %q, err=%v", valid.SchemaVersion, err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"schema downgrade", `"finalized_at":"2026-11-22T12:00:01Z"`, `"Schema_Version":"publish-result.v1"`},
		{"identity", `"generation"`, `"Generation"`},
		{"fixture", `"fixture"`, `"Fixture"`},
		{"history", `"history_run_id"`, `"History_Run_ID"`},
		{"measurements", `"events"`, `"Events"`},
		{"event", `"elapsed_ms"`, `"Elapsed_MS"`},
		{"task", `"TaskARN"`, `"taskarn"`},
		{"container", `"KnownStatus"`, `"knownstatus"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alias := strings.Replace(body, tc.from, tc.to, 1)
			if alias == body {
				t.Fatal("alias did not replace a field")
			}
			if _, err := DecodeTaskResult([]byte(alias), run, 0, 0); err == nil {
				t.Fatal("accepted a case-folded key")
			}
		})
	}
}

type conditionalTaskResultStore struct{ *memStore }

func (s conditionalTaskResultStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if _, exists := s.objects[key]; exists {
		return artifacts.ErrAlreadyExists
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

func TestWriteTaskResultRetryWithLaterFinalizationTime(t *testing.T) {
	const run = "abcdefghijklmnop"
	const bucket = "mar-test-bucket"
	for _, outcome := range []string{"published", "skipped"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, trace := telemetry.Collect(t.Context(), "finalize", run)
			at := time.Date(2026, 11, 22, 12, 0, 0, 123456000, time.UTC)
			r := TaskResult{SchemaVersion: TaskResultSchema, RunID: run, Measurements: trace.Measurements(ctx),
				TaskFacts: TaskFacts{Outcome: outcome, Classification: "success", HistoryRunID: run, FinalizedAt: &at}}
			if outcome == "published" {
				r.GitHubReviewID, r.GitHubReviewURL, r.PublisherLogin, r.Marker = 451, "https://example.invalid/451", "publisher", MarkerLine(run)
			}
			store := conditionalTaskResultStore{&memStore{objects: make(map[string][]byte)}}
			if err := WriteTaskResult(ctx, store, bucket, r); err != nil {
				t.Fatal(err)
			}
			later := at.Add(time.Minute)
			r.FinalizedAt = &later
			if err := WriteTaskResult(ctx, store, bucket, r); (err != nil) != (outcome == "published") {
				t.Fatalf("retry with changed time returned %v", err)
			}
			var body bytes.Buffer
			if _, _, err := store.GetExact(ctx, bucket, TaskResultKey(run, 0, 0), &body, artifacts.MaxManifestBytes); err != nil {
				t.Fatal(err)
			}
			result, err := DecodeTaskResult(body.Bytes(), run, 0, 0)
			if err != nil || result.FinalizedAt == nil || !result.FinalizedAt.Equal(at) {
				t.Fatalf("retry changed original result timestamp: %v, err=%v", result.FinalizedAt, err)
			}
		})
	}
}
