package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type qualificationECR struct{}

func (qualificationECR) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImageDigest: in.ImageIds[0].ImageDigest}}}, nil
}

// qualificationNormalizer replaces only the model. Normalization drives the real
// finding tool; consolidation keeps every finding separate and flags the surviving
// sample from its supplied source text, so the real stages retain a nonblocking
// fidelity warning. Each call retains real execution evidence under its stage's
// evidence prefix.
type qualificationFindingsAgent struct {
	evidence reviewer.EvidenceConfig
}

func (q qualificationFindingsAgent) Run(ctx context.Context, req findings.Request) error {
	err := qualificationCall(req)
	cfg := reviewer.Config{}
	evidence := q.evidence
	sealed := *evidence.Sealed
	sealed.Call = req.Sequence
	evidence.Sealed = &sealed
	evidence.Operation, evidence.Model, evidence.Reasoning, evidence.Result = string(req.Operation), req.Model, req.Reasoning, req.Evidence
	if configErr := cfg.ConfigureEvidence(evidence); configErr != nil {
		return reviewer.WithSecondary(err, configErr)
	}
	sequence := cfg.NewProcessSequence(ctx)
	if output, readErr := os.ReadFile(req.OutputPath); readErr == nil {
		sequence.Snapshot("qualification-output", output)
	} else if err == nil {
		sequence.EvidenceGap("qualification output is missing")
	}
	return sequence.Finish(err)
}

func qualificationCall(req findings.Request) error {
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	if req.Operation == findings.OpNormalize {
		state := filepath.Join(filepath.Dir(req.OutputPath), "findings.json")
		env := func(key string) string {
			return map[string]string{"MAR_FINDINGS_SOURCE": req.InputPath, "MAR_FINDINGS_STATE": state}[key]
		}
		body := strings.TrimRight(string(input), "\n")
		entry, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": 0, "end_index": len(body), "body": body, "comment": qualificationComment(body)})
		var result strings.Builder
		if findings.RunFindingTool([]string{"add"}, bytes.NewReader(entry), &result, &result, env) != 0 {
			return fmt.Errorf("add: %s", result.String())
		}
		if findings.RunFindingTool([]string{"finish"}, strings.NewReader(""), &result, &result, env) != 0 {
			return fmt.Errorf("finish: %s", result.String())
		}
		raw, err := os.ReadFile(state)
		if err != nil {
			return err
		}
		return os.WriteFile(req.OutputPath, raw, 0o600)
	}
	var payload struct {
		Findings []struct {
			ID      string `json:"id"`
			Source  string `json:"source"`
			Comment string `json:"comment"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(input, &payload); err != nil {
		return err
	}
	consolidation := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
	for _, finding := range payload.Findings {
		consolidation.Groups = append(consolidation.Groups, findings.FindingGroup{Members: []string{finding.ID}, Representative: finding.ID, Rationale: "Distinct connected finding."})
		if finding.Source == "Surviving connected finding.\n" {
			consolidation.Warnings = append(consolidation.Warnings, findings.FidelityWarning{FindingID: finding.ID, Reason: "Qualification: flagged to prove warnings never block publication."})
		}
	}
	raw, err := json.Marshal(consolidation)
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, raw, 0o600)
}

func qualificationComment(body string) string {
	return "### Connected finding\n\n" + body
}

type partialPublisher struct {
	mu      sync.Mutex
	creates int
	body    string
}

func (*partialPublisher) Identity(context.Context) (string, error) { return "qualification-bot", nil }
func (*partialPublisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return nil, nil
}
func (p *partialPublisher) Create(ctx context.Context, _, _ string, _ int, review ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates++
	p.body = review.Body
	id := time.Now().UnixNano()
	return &postgres.Publication{ReviewID: id, URL: "https://example.test/review/" + fmt.Sprint(id), Commit: review.CommitID, Login: "qualification-bot"}, nil
}

// This connected test starts with a truly absent provider manifest. The
// trusted reconciler writes it through the real S3 SDK/service boundary, then
// publication verifies all four manifests and publishes the three successful
// providers exactly once through real PostgreSQL recovery state.
func TestLocalServicesAbsentContainerManifestPublishesPartialReviewExactlyOnce(t *testing.T) {
	qualifyReviewerInstances(t, 0)
}

func TestLocalServicesRepeatedReviewerInstancesRetainAllOutcomesAndCoverage(t *testing.T) {
	qualifyReviewerInstances(t, reviewsettings.MaxEnabledReviewers-4)
}

func qualifyReviewerInstances(t *testing.T, duplicates int) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("explicit local service qualification required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	endpoint, dsn := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT"), postgres.URLFromEnv()
	for name, raw := range map[string]string{"S3": endpoint, "PostgreSQL": dsn} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() != "127.0.0.1" {
			t.Fatalf("%s qualification endpoint must use 127.0.0.1", name)
		}
	}
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
	})})
	store := &artifacts.S3{Client: client}
	runID, _ := artifacts.NewID()
	bucket := "mar-qualification-" + runID
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	openCtx, cancelOpen := context.WithTimeout(ctx, 5*time.Second)
	db, err := postgres.OpenWithResume(openCtx, dsn, nil)
	cancelOpen()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dynamo := dynamodb.New(dynamodb.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
	})})
	table := "review-progress-" + runID
	if _, err := dynamo.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: &table, BillingMode: dynamodbtypes.BillingModePayPerRequest, AttributeDefinitions: []dynamodbtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dynamodbtypes.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dynamodbtypes.ScalarAttributeTypeS}}, KeySchema: []dynamodbtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dynamodbtypes.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dynamodbtypes.KeyTypeRange}}}); err != nil {
		t.Fatal(err)
	}
	// Admission begins at epoch zero in the fixture.
	control := maintenance.Key(maintenance.Control)
	control["admission_open"] = &dynamodbtypes.AttributeValueMemberBOOL{Value: true}
	control["admission_epoch"] = maintenance.N(0)
	if _, err := dynamo.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: control}); err != nil {
		t.Fatal(err)
	}
	progress := reviewprogress.DynamoStore{API: dynamo, Table: table, LifecycleTable: table}

	providers := []string{reviewer.Codex, reviewer.Claude, reviewer.Antigravity, reviewer.Grok}
	canonicalProviders := append([]string(nil), providers...)
	for i := 0; i < duplicates; i++ {
		providers = append(providers, fmt.Sprintf("claude-%d", i))
	}
	providerFor := func(id string) string {
		if strings.HasPrefix(id, "claude-") {
			return reviewer.Claude
		}
		return id
	}
	ids := map[string]string{}
	for _, provider := range providers {
		ids[provider], _ = artifacts.NewID()
	}
	diff := []byte("diff --git a/README b/README\n")
	run := prepare.Manifest{
		SchemaVersion: prepare.RunManifestSchema, RunID: runID,
		Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 3,
		BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		SelectedReviewers: canonicalProviders, PreparedAt: "2026-09-12T03:45:00Z",
		Artifacts: []prepare.Artifact{
			{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: sumOf([]byte("x"))},
			{Path: "diff.patch", SizeBytes: int64(len(diff)), SHA256: sumOf(diff)},
		},
	}
	if duplicates > 0 {
		doc := reviewsettings.Empty()
		doc.Defaults.Instances = doc.Defaults.ReviewerInstances()

		for _, id := range providers[len(canonicalProviders):] {
			doc.Defaults.Instances = append(doc.Defaults.Instances, reviewsettings.Instance{ID: id, Label: "Repeated Opus", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
		}
		snapshot, err := doc.Resolve(1)
		if err != nil {
			t.Fatal(err)
		}
		run.Settings = &snapshot
		run.SelectedReviewers = providers
	}
	admission, err := progress.Admit(ctx, reviewprogress.Request{RepositoryID: run.Repository.ID, PullNumber: run.PullRequest, RunID: runID, Head: run.HeadCommit, Base: run.BaseCommit, Automatic: true, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	run.Admission = &admission
	run.ReviewRange = &prepare.ReviewRange{Scope: "full", BaseCommit: run.BaseCommit, Reason: "no successful review"}
	runRaw, _ := json.Marshal(run)
	runRaw = append(runRaw, '\n')
	putQualificationObject(t, ctx, store, bucket, artifacts.RunPrefix(runID)+"/"+artifacts.PrepareResultPath, testevidence.Preparation(t, runRaw, diff))
	runSize, runSHA := artifacts.HashBytes(runRaw)

	digest := "sha256:" + strings.Repeat("d", 64)
	repositoryURI := "123456789012.dkr.ecr.us-east-1.amazonaws.com/mar-images"
	taskDefinition := "arn:aws:ecs:us-east-1:123456789012:task-definition/fixture-failed:1"
	cluster := "arn:aws:ecs:us-east-1:123456789012:cluster/fixture"
	failedReviewRequest, _ := json.Marshal(map[string]any{
		"run_id": runID, "repository": "acme/widget", "pull_number": 3, "bucket": bucket,
		"provider": reviewer.Antigravity, "provider_attempt_id": ids[reviewer.Antigravity], "fixture": true, "product_outcome": "launch_failed",
	})
	cause, _ := json.Marshal(map[string]any{
		"ClusterArn": cluster, "CreatedAt": "2026-09-12T03:46:09Z", "PullStartedAt": "2026-09-12T03:46:10Z", "PullStoppedAt": "2026-09-12T03:46:41Z",
		"StopCode": "TaskFailedToStart", "StoppedAt": "2026-09-12T03:46:42Z", "StoppedReason": "CannotPullContainerError: manifest unavailable",
		"TaskArn": "arn:aws:ecs:us-east-1:123456789012:task/fixture/task-id", "TaskDefinitionArn": taskDefinition,
		"Containers": []map[string]any{{"Image": repositoryURI + "@" + digest, "LastStatus": "STOPPED", "Name": "host"}},
		"Overrides":  map[string]any{"ContainerOverrides": []map[string]any{{"Name": "host", "Environment": []map[string]string{{"Name": "MAR_CLOUD_REQUEST", "Value": string(failedReviewRequest)}}}}},
	})
	reconciler := launchreconcile.Reconciler{Store: store, ECR: qualificationECR{}}
	failedManifestKey, _ := artifacts.RunKey(runID, manifests.ReviewResultPath(reviewer.Antigravity, reviewer.Antigravity, ids[reviewer.Antigravity]))
	// A prefix sibling must not satisfy the reconciler's exact canonical
	// existence check at the real SDK/local S3 boundary.
	putQualificationObject(t, ctx, store, bucket, failedManifestKey+".stale", []byte("not the canonical manifest"))
	event := launchreconcile.Event{
		RunID: runID, Bucket: bucket, Provider: reviewer.Antigravity, ProviderAttemptID: ids[reviewer.Antigravity],
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:fixture:" + runID, Error: "States.TaskFailed", Cause: string(cause),
		ExpectedCluster: cluster, ExpectedTaskDefinition: taskDefinition, ExpectedImage: repositoryURI + "@" + digest,
		ExpectedExecutionRole: "arn:aws:iam::123456789012:role/fixture-execution",
		ImageRepository:       "mar-images", ImageRepositoryURI: repositoryURI, ImageDigest: digest, Fixture: true,
	}
	for attempt := 0; attempt < 3; attempt++ {
		event.LaunchAttempt = attempt
		result, err := reconciler.Handle(ctx, event)
		if err != nil {
			t.Fatalf("reconcile attempt %d: %v", attempt, err)
		}
		if (attempt < 2) != (result.Status == "retry") {
			t.Fatalf("attempt %d result=%+v", attempt, result)
		}
	}

	selected := make([]stage.ProviderAttemptIdentity, 0, len(providers))
	for _, reviewerID := range providers {
		provider := providerFor(reviewerID)
		if provider != reviewer.Antigravity {
			body := []byte(provider + " retained finding\n")
			if provider == reviewer.Codex {
				body = []byte("Surviving connected finding.\n")
			}
			manifest := manifests.ProviderAttempt{
				CheckoutIntegrity: "unknown",
				SchemaVersion:     manifests.ProviderAttemptSchema, RunID: runID, ProviderAttemptID: ids[reviewerID], Provider: provider,
				Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: runSHA, RunManifestSizeBytes: runSize},
				Model: "fixture", Reasoning: "deterministic", Outcome: "success", Classification: "success",
				StartedAt: "2026-09-12T03:46:00Z", CompletedAt: "2026-09-12T03:47:00Z", ElapsedMS: 60000,
				NativeOutput: &manifests.RetainedObject{SizeBytes: int64(len(body)), SHA256: sumOf(body)},
			}
			if duplicates > 0 {
				manifest.ReviewerID = reviewerID
				item, _ := run.Settings.Settings.FindInstance(reviewerID)
				manifest.Model, manifest.Reasoning, manifest.ReviewIntensity = item.Model, item.Reasoning, item.ReviewIntensity
			}
			// Run all Review commits through the real local S3 boundary.
			started, _ := time.Parse(time.RFC3339, manifest.StartedAt)
			native := reviewer.InspectNativeBytes(provider, body)
			result := stage.CommitProvider(ctx, stage.ProviderCommit{Store: store, Bucket: bucket, Manifest: manifest,
				Started: started, Now: func() time.Time { return started.Add(time.Minute) }, Inspected: &native})
			if result.Err != nil || !stage.ManifestCommitted(result) {
				t.Fatalf("Review result was not committed: %v", result.Err)
			}
			prefix := artifacts.RunPrefix(runID) + "/" + manifests.ReviewPrefix(provider, reviewerID, ids[reviewerID]) + "/"
			keys, err := testevidence.ListKeys(ctx, client, bucket, prefix)
			if err != nil || len(keys) != 1 || keys[0] != prefix+manifests.ReviewResultFile {
				t.Fatalf("local S3 Review objects: %q %v", keys, err)
			}
			t.Logf("local S3 successful Review objects: %q", keys)
		}
		selectedID := ""
		if duplicates > 0 {
			selectedID = reviewerID
		}
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: provider, AttemptID: ids[reviewerID], ReviewerID: selectedID})
	}
	normID, _ := artifacts.NewID()
	schemas, err := findings.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	stepEvidence := func(path string) (qualificationFindingsAgent, *reviewer.StepCapture) {
		id, err := artifacts.NewID()
		if err != nil {
			t.Fatal(err)
		}
		capture := &reviewer.StepCapture{Path: path, Identity: agentoutput.Invocation{Local: id}}
		key, err := artifacts.RunKey(runID, reviewer.StepCapturePath(path))
		if err != nil {
			t.Fatal(err)
		}
		return qualificationFindingsAgent{evidence: reviewer.EvidenceConfig{Store: store, Bucket: bucket, Prefix: key, Provider: reviewer.Codex, Sealed: &reviewer.SealedCaptureConfig{Step: capture}}}, capture
	}
	started := time.Date(2026, 9, 12, 3, 48, 0, 0, time.UTC)
	now := func() time.Time { return started.Add(time.Minute) }
	for _, item := range selected {
		if item.Provider == reviewer.Antigravity {
			continue
		}
		id := stage.NormalizationIdentity{RunID: runID, ReviewerID: item.ReviewerID, Provider: item.Provider, ProviderAttemptID: item.AttemptID, ConsolidationAttemptID: normID}
		work, err := stage.PrepareNormalization(ctx, store, bucket, id)
		if err != nil {
			t.Fatal(err)
		}
		n, capture := stepEvidence(manifests.NormalizeResultPath(id.ReviewerKey(), normID))
		result, runErr := findings.RunNormalize(ctx, n, findings.PipelineWork{Agent: "codex", Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir(), Schemas: schemas}, work.Source)
		committed := stage.CommitNormalization(ctx, stage.NormalizationCommit{Store: store, Now: now, Work: work, Started: started, Result: result, Capture: capture.Finish(runErr), RunErr: runErr})
		if committed.Err != nil || committed.Status != manifests.NormalizationRecorded {
			t.Fatalf("real Normalize commit failed: %+v", committed)
		}
	}
	normPath := manifests.ConsolidateResultPath(normID)
	consolidation, capture := stepEvidence(normPath)
	committed := stage.ExecuteConsolidate(ctx, stage.ConsolidateRequest{Store: store, Now: now, Bucket: bucket, RunID: runID, ConsolidationAttemptID: normID, Providers: selected, Schemas: schemas, FindingsAgent: consolidation, Capture: capture, WorkDir: t.TempDir()})
	if committed.Err != nil || committed.Manifest.Outcome != "success" {
		t.Fatalf("real Consolidate commit failed: %+v", committed)
	}
	refs := make([]ProviderAttemptRef, 0, len(selected))
	for _, item := range selected {
		attempt, err := stage.LoadProviderAttempt(ctx, store, bucket, runID, item)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ProviderAttemptRef{ReviewerID: item.ReviewerID, Provider: item.Provider,
			Attempt: manifests.ObjectIdentity{Path: attempt.ManifestPath, SizeBytes: attempt.ManifestSize, SHA256: attempt.ManifestSHA256}})
	}
	req := Request{Bucket: bucket, RunID: runID, RunManifest: manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: runSize, SHA256: runSHA}, ProviderAttempts: refs, ConsolidationAttempt: &manifests.ObjectIdentity{Path: normPath, SizeBytes: committed.ManifestSize, SHA256: committed.ManifestSHA256}}
	manifestOnly, identity, err := stage.LoadConsolidateManifest(ctx, store, bucket, runID, normID)
	if err != nil || identity != *req.ConsolidationAttempt || manifestOnly.Manifest.Outcome != "success" || manifestOnly.CallLog != nil {
		t.Fatalf("streamed result manifest: identity=%+v error=%v", identity, err)
	}
	pub := &partialPublisher{}
	first, err := Run(ctx, req, Deps{Store: store, DB: db, Publisher: pub})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Run(ctx, req, Deps{Store: store, DB: db, Publisher: pub})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created || !second.Reused || pub.creates != 1 || first.FidelityWarnings != 1 || second.FidelityWarnings != 1 {
		t.Fatalf("publication first=%+v second=%+v creates=%d", first, second, pub.creates)
	}
	unavailable := "Antigravity · gemini-4-hydrogen-low unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run."
	if len(providers) > 4 {
		unavailable = "Antigravity · gemini-4-hydrogen-low · low reasoning unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run."
	}
	if !strings.Contains(pub.body, unavailable) {
		t.Fatalf("failed provider is not visible: %s", pub.body)
	}
	if !strings.Contains(pub.body, qualificationComment("Surviving connected finding.")) {
		t.Fatalf("real normalization rewrote or dropped the flagged surviving finding: %s", pub.body)
	}
}

func putQualificationObject(t *testing.T, ctx context.Context, store artifacts.Store, bucket, key string, raw []byte) {
	t.Helper()
	size, sha := artifacts.HashBytes(raw)
	if err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sha, "application/json"); err != nil {
		t.Fatal(err)
	}
}
