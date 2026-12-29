package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type normalizationBranchKey struct{}

// concurrentS3 uses the repository's loopback S3 service for every operation.
// It only waits for both public handler calls to reach an artifact read.
type concurrentS3 struct {
	*s3.Client
	mu   sync.Mutex
	seen map[string]bool
	both chan struct{}
}

func (s *concurrentS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if branch, ok := ctx.Value(normalizationBranchKey{}).(string); ok {
		s.mu.Lock()
		if !s.seen[branch] {
			s.seen[branch] = true
			if len(s.seen) == 2 {
				close(s.both)
			}
		}
		s.mu.Unlock()
		select {
		case <-s.both:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Client.GetObject(ctx, in, opts...)
}

func seedNormalizationService(t *testing.T, store artifacts.Store, bucket, runID string) string {
	t.Helper()
	const normID = "testnorm00000001"
	put := func(rel string, body []byte) (int64, string) {
		t.Helper()
		size, sum := artifacts.HashBytes(body)
		key := "runs/" + runID + "/" + rel
		if err := store.PutImmutable(context.Background(), bucket, key, bytes.NewReader(body), size, sum, "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
		return size, sum
	}
	checkoutSize, checkoutHash := artifacts.HashBytes([]byte("checkout"))
	diff := []byte("diff")
	diffSize, diffHash := artifacts.HashBytes(diff)
	commit := strings.Repeat("a", 40)
	run := prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: runID,
		Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 7,
		BaseCommit: commit, HeadCommit: commit, MergeBaseCommit: commit, PreparedAt: "2026-09-22T12:00:00Z",
		SelectedReviewers: []string{"codex", "claude"},
		Artifacts:         []prepare.Artifact{{Path: "checkout.tar.gz", SizeBytes: checkoutSize, SHA256: checkoutHash}, {Path: "diff.patch", SizeBytes: diffSize, SHA256: diffHash}}}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	put(artifacts.PrepareResultPath, testevidence.Preparation(t, raw, diff))
	runSize, runHash := artifacts.HashBytes(raw)
	providers := []cloudstage.ProviderWork{}
	for _, provider := range []string{"codex", "claude"} {
		attempt := map[string]string{"codex": "codexattempt0001", "claude": "claudeattempt001"}[provider]
		body := []byte("A native review found an empty input panic.\n")
		size, sum := artifacts.HashBytes(body)
		m := stage.NewProviderManifest(runID, provider, attempt, "fixture-model", "high", runHash, runSize, time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC))
		m.CompletedAt, m.CheckoutIntegrity = "2026-09-22T12:01:00Z", "clean"
		m.Outcome, m.Classification = "success", "success"
		m.NativeOutput = &manifests.RetainedObject{SizeBytes: size, SHA256: sum}
		raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, NativeOutput: body, Measurements: telemetry.UnstartedMeasurements()})
		if err != nil {
			t.Fatal(err)
		}
		put(manifests.ReviewResultPath(provider, provider, attempt), raw)
		providers = append(providers, cloudstage.ProviderWork{Provider: provider, ProviderAttemptID: attempt})
	}
	input, err := json.Marshal(cloudstage.PrepareRequest{RunID: runID, Repository: "acme/widget", PullNumber: 7,
		Bucket: bucket, ConsolidationAttemptID: normID, Providers: providers})
	if err != nil {
		t.Fatal(err)
	}
	return string(input)
}

func TestNormalizationHandlerRecordsConcurrentCaughtFailures(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("explicit loopback service qualification required")
	}
	endpoint := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		t.Fatal("loopback S3 endpoint required")
	}
	captureLogs(t)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "mar-extraction-" + id
	if _, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	store := &artifacts.S3{Client: client}
	input := seedNormalizationService(t, store, bucket, id)
	objects := &concurrentS3{Client: client, seen: map[string]bool{}, both: make(chan struct{})}
	h, err := newHandler("extraction", env(map[string]string{"MAR_BUCKET": bucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"]}),
		awsClients{S3: objects, SFN: executionStub{input: input}})
	if err != nil {
		t.Fatal(err)
	}
	report := h.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type answer struct {
		provider string
		result   reviewstatus.Result
		err      error
	}
	answers := make(chan answer, 2)
	for _, provider := range []string{"codex", "claude"} {
		go func(provider string) {
			event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", Normalization: &reviewstatus.NormalizationReport{
				Provider: provider, ReviewerID: provider,
				ProviderAttemptID: map[string]string{"codex": "codexattempt0001", "claude": "claudeattempt001"}[provider],
				TaskFailure:       &reviewstatus.TaskFailure{Error: "States.TaskFailed", Cause: "CannotPullContainerError"}}}
			result, err := report(context.WithValue(ctx, normalizationBranchKey{}, provider), event)
			answers <- answer{provider, result, err}
		}(provider)
	}
	for range 2 {
		a := <-answers
		if a.err != nil || a.result.Branch == nil || a.result.Branch.Normalization != manifests.NormalizationFailed || a.result.Branch.Provider != a.provider {
			t.Fatalf("%s branch = %+v, %v", a.provider, a.result, a.err)
		}
	}
	select {
	case <-objects.both:
	default:
		t.Fatal("branch artifact reads did not overlap")
	}
	for _, provider := range []string{"codex", "claude"} {
		key := "runs/" + id + "/" + manifests.NormalizeResultPath(provider, "testnorm00000001")
		var body bytes.Buffer
		if _, _, err := store.GetExact(context.Background(), bucket, key, &body, manifests.MaxFindingsResultBytes); err != nil {
			t.Fatalf("%s branch manifest not retained: %v", provider, err)
		}
		if _, err := manifests.ReadNormalizeResult(bytes.NewReader(body.Bytes())); err != nil {
			t.Fatalf("%s branch manifest invalid: %v", provider, err)
		}
	}
	// No GitHub identity, private-key configuration, SSM client, or Check client
	// was supplied. Successful branch records therefore cannot reach Check I/O.
}
