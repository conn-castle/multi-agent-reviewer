package hosted

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const fixtureBucket = "mar-dev-bucket"

// fixtureStore serves committed objects by exact key. Absent keys return an
// authoritative S3 not-found; denied keys return AccessDenied.
type fixtureStore struct {
	objects map[string][]byte
	denied  map[string]bool
}

func (s *fixtureStore) HeadBucket(context.Context, string) error { return nil }
func (s *fixtureStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return errors.New("verification must not write")
}
func (s *fixtureStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("not used")
}
func (s *fixtureStore) GetExact(_ context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if bucket != fixtureBucket {
		return 0, "", errors.New("wrong bucket")
	}
	if s.denied[key] {
		return 0, "", &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	}
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = dest.Write(raw)
	size, sum := artifacts.HashBytes(raw)
	return size, sum, nil
}

// startFixture runs the real Start path so VerifyFixture receives exactly the
// identities and injected outcomes a fixture execution is given.
func startFixture(t *testing.T, opts StartOptions) Started {
	t.Helper()
	opts.Fixture, opts.Bucket = true, fixtureBucket
	started, err := startWithAdmission(context.Background(), opts, Clients{SFN: &fakeSFN{}}, Outputs{FixtureStateMachineArn: "arn:fixture", Bucket: fixtureBucket})
	if err != nil {
		t.Fatal(err)
	}
	return started
}

var digest = strings.Repeat("a", 64)

// commitProvider stores the attempt manifest a stage would commit for work.
// outcome/class override the fixture's injected outcome.
func commitProvider(t *testing.T, store *fixtureStore, started Started, work cloudstage.ProviderWork, outcome string, class reviewer.Classification) {
	t.Helper()
	storeProvider(t, store, started, work, providerManifest(started, work, outcome, class))
}

func providerManifest(started Started, work cloudstage.ProviderWork, outcome string, class reviewer.Classification) manifests.ProviderAttempt {
	m := manifests.ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     manifests.ProviderAttemptSchema, RunID: started.RunID, ReviewerID: work.ReviewerID, ProviderAttemptID: work.ProviderAttemptID, Provider: work.Provider,
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: digest, RunManifestSizeBytes: 10},
		Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: outcome, Classification: string(class),
		StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000,
	}
	switch {
	case outcome == "success":
		m.NativeOutput = &manifests.RetainedObject{SizeBytes: 10, SHA256: digest}
	case class == reviewer.LaunchFailed:
		m.RecordedBy = "orchestration"
		m.LaunchEvidence = &manifests.LinkedObject{Path: manifests.ReviewPrefix(work.Provider, work.ReviewerKey(), work.ProviderAttemptID) + "/" + "evidence/launch/0.json", SizeBytes: 10, SHA256: digest}
	}
	return m
}

func storeProvider(t *testing.T, store *fixtureStore, started Started, work cloudstage.ProviderWork, m manifests.ProviderAttempt) {
	t.Helper()
	var native []byte
	if m.NativeOutput != nil {
		native = []byte("Valid test review.")
		m.NativeOutput.SizeBytes, m.NativeOutput.SHA256 = artifacts.HashBytes(native)
	}
	raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, NativeOutput: native, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	key, err := artifacts.RunKey(started.RunID, manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID))
	if err != nil {
		t.Fatal(err)
	}
	store.objects[key] = raw
}

// commitInjected commits every provider's manifest as its fixture outcome
// prescribes; the uncommitted branch writes nothing.
func commitInjected(t *testing.T, store *fixtureStore, started Started) {
	t.Helper()
	for _, work := range started.Providers {
		switch work.ProductOutcome {
		case "success":
			commitProvider(t, store, started, work, "success", reviewer.Success)
		case "native_failed":
			commitProvider(t, store, started, work, "failed", reviewer.NativeFailed)
		case "launch_failed":
			commitProvider(t, store, started, work, "failed", reviewer.LaunchFailed)
		}
	}
}

func commitConsolidation(t *testing.T, store *fixtureStore, started Started, outcome string, class reviewer.Classification) {
	t.Helper()
	_, instructionVersion, _ := findings.InstructionFor(findings.OpConsolidate)
	m := manifests.ConsolidationAttempt{Agent: "codex",
		SchemaVersion: manifests.ConsolidationAttemptSchema, RunID: started.RunID, ConsolidationAttemptID: started.ConsolidationAttemptID,
		Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: outcome, Classification: string(class),
		StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000,
	}
	if outcome == "success" {
		input := &manifests.ConsolidationInput{
			RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 10, SHA256: digest},
			Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: 10, SHA256: digest},
		}
		for _, work := range started.Providers {
			entry := manifests.ConsolidationProviderInput{
				ReviewerID: work.ReviewerID, Provider: work.Provider, ProviderAttemptID: work.ProviderAttemptID,
				AttemptManifest: manifests.LinkedObject{Path: manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID), SizeBytes: 10, SHA256: digest},
			}
			if work.ProductOutcome == "success" {
				entry.NativeOutput = &manifests.LinkedObject{Path: manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID), SizeBytes: 10, SHA256: digest}
				entry.Normalization = &manifests.LinkedObject{Path: manifests.NormalizeResultPath(work.ReviewerKey(), started.ConsolidationAttemptID), SizeBytes: 10, SHA256: digest}
			}
			input.Providers = append(input.Providers, entry)
		}
		m.Input = input
		m.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: 10, SHA256: digest, Version: instructionVersion}
		m.OutputSchema = &manifests.VersionedObject{Path: findings.SchemaObjectName, SizeBytes: 10, SHA256: digest, Version: findings.SchemaVersion}
		m.ConsolidatedOutput = &manifests.RetainedObject{Path: findings.OutputFileName, SizeBytes: 10, SHA256: digest}
		m.CallLog = &manifests.RetainedObject{Path: findings.CallLogFileName, SizeBytes: 10, SHA256: digest}
		m.Warnings = &manifests.RetainedObject{Path: manifests.ConsolidationWarningsName, SizeBytes: 10, SHA256: digest}
	}
	result := manifests.ConsolidateResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements()}
	if m.Outcome == "success" {
		result.Instruction, result.OutputSchema, result.Output, result.CallLog, result.Warnings = []byte("instruction"), []byte("{}"), []byte("{}"), []byte("[]"), []byte("[]")
		m.Instruction.SizeBytes, m.Instruction.SHA256 = artifacts.HashBytes(result.Instruction)
		m.OutputSchema.SizeBytes, m.OutputSchema.SHA256 = artifacts.HashBytes(result.OutputSchema)
		m.ConsolidatedOutput.SizeBytes, m.ConsolidatedOutput.SHA256 = artifacts.HashBytes(result.Output)
		m.CallLog.SizeBytes, m.CallLog.SHA256 = artifacts.HashBytes(result.CallLog)
		m.Warnings.SizeBytes, m.Warnings.SHA256 = artifacts.HashBytes(result.Warnings)
	}
	raw, err := manifests.EncodeConsolidateResult(result)
	if err != nil {
		t.Fatal(err)
	}
	key, err := artifacts.RunKey(started.RunID, manifests.ConsolidateResultPath(started.ConsolidationAttemptID))
	if err != nil {
		t.Fatal(err)
	}
	store.objects[key] = raw
}

func succeeded() WaitResult { return WaitResult{Status: string(types.ExecutionStatusSucceeded)} }

func unreconciled() WaitResult {
	return WaitResult{Status: string(types.ExecutionStatusFailed), Error: "provider_reconciliation_failed"}
}

func providerWork(t *testing.T, started Started, provider string) cloudstage.ProviderWork {
	t.Helper()
	for _, work := range started.Providers {
		if work.Provider == provider {
			return work
		}
	}
	t.Fatalf("%s was not started", provider)
	return cloudstage.ProviderWork{}
}

func wantVerifyFailure(t *testing.T, err error, message string) {
	t.Helper()
	if err == nil || failure.Message(err) != message || err.Error() != message {
		t.Fatalf("err=%v want %q", err, message)
	}
}

func TestVerifyFixtureAcceptsCommittedInjectedOutcomes(t *testing.T) {
	opts := StartOptions{}
	started := startFixture(t, opts)
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "success", reviewer.Success)
	if err := VerifyFixture(context.Background(), store, started, succeeded(), opts); err != nil {
		t.Fatal(err)
	}

	launch := StartOptions{Providers: []string{reviewer.Codex, reviewer.Antigravity}, LaunchFailedProvider: reviewer.Antigravity}
	started = startFixture(t, launch)
	store = &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "success", reviewer.Success)
	if err := VerifyFixture(context.Background(), store, started, succeeded(), launch); err != nil {
		t.Fatal(err)
	}
}

// A successful execution is not a verdict: consolidation commits a failed aggregate
// and finalize still exits 0 when normalization or consolidation breaks.
func TestVerifyFixtureRejectsSucceededExecutionWithFailedConsolidation(t *testing.T) {
	started := startFixture(t, StartOptions{})
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "failed", reviewer.InvalidOutput)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{}), "fixture consolidation failed")

	store = &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{}), "fixture consolidation manifest is missing")
}

func TestVerifyFixtureRejectsProviderOutcomeMismatch(t *testing.T) {
	started := startFixture(t, StartOptions{})
	for _, test := range []struct {
		name, provider, outcome string
		class                   reviewer.Classification
	}{
		{"claude expected native failure", reviewer.Claude, "success", reviewer.Success},
		{"codex expected success", reviewer.Codex, "failed", reviewer.NativeFailed},
		{"wrong failure class", reviewer.Claude, "failed", reviewer.TimedOut},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fixtureStore{objects: map[string][]byte{}}
			commitInjected(t, store, started)
			commitConsolidation(t, store, started, "success", reviewer.Success)
			commitProvider(t, store, started, providerWork(t, started, test.provider), test.outcome, test.class)
			wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{}), "fixture provider outcome mismatch: "+test.provider)
		})
	}
}

// A launch_failed fixture proves the pre-start path only when the reconciler
// recorded it; a container-recorded launch failure never reached that path.
func TestVerifyFixtureRequiresOrchestrationRecordedLaunchFailure(t *testing.T) {
	opts := StartOptions{Providers: []string{reviewer.Codex, reviewer.Antigravity}, LaunchFailedProvider: reviewer.Antigravity}
	started := startFixture(t, opts)
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "success", reviewer.Success)
	work := providerWork(t, started, reviewer.Antigravity)
	container := providerManifest(started, work, "failed", reviewer.LaunchFailed)
	container.RecordedBy, container.LaunchEvidence = "", nil
	storeProvider(t, store, started, work, container)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), opts), "fixture provider outcome mismatch: antigravity")
}

func TestVerifyFixtureDistinguishesMissingFromUnreadableManifest(t *testing.T) {
	started := startFixture(t, StartOptions{})
	codex := providerWork(t, started, reviewer.Codex)
	key, err := artifacts.RunKey(started.RunID, manifests.ReviewResultPath(codex.Provider, codex.ReviewerKey(), codex.ProviderAttemptID))
	if err != nil {
		t.Fatal(err)
	}
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "success", reviewer.Success)
	delete(store.objects, key)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{}), "fixture provider manifest is missing: codex")

	commitInjected(t, store, started)
	store.denied = map[string]bool{key: true}
	err = VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{})
	wantVerifyFailure(t, err, "fixture provider manifest could not be read: codex")
	if strings.Contains(err.Error(), "denied") {
		t.Fatalf("storage error text leaked: %v", err)
	}

	store.denied = nil
	store.objects[key] = []byte(`{"schema_version":"provider-attempt-manifest.v3"}`)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{}), "fixture provider manifest is invalid: codex")
}

func TestVerifyFixtureRequiresSucceededExecution(t *testing.T) {
	started := startFixture(t, StartOptions{})
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitConsolidation(t, store, started, "success", reviewer.Success)
	for _, result := range []WaitResult{
		{Status: string(types.ExecutionStatusFailed), Error: "finalizer_failed"},
		unreconciled(),
		{Status: string(types.ExecutionStatusTimedOut)},
	} {
		wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, result, StartOptions{}), "fixture execution did not succeed")
	}
}

func TestVerifyFixtureAllNativeFailuresNeedNoConsolidation(t *testing.T) {
	started := startFixture(t, StartOptions{Providers: []string{reviewer.Claude}})
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	if err := VerifyFixture(context.Background(), store, started, succeeded(), StartOptions{Providers: []string{reviewer.Claude}}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyFixtureUnreconciledFailureProof(t *testing.T) {
	opts := StartOptions{ExpectUnreconciledFailure: true}
	started := startFixture(t, opts)
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	if err := VerifyFixture(context.Background(), store, started, unreconciled(), opts); err != nil {
		t.Fatal(err)
	}
	// A Publish failure, success, and a Cause-only match do not prove reconciliation failed.
	for _, result := range []WaitResult{
		{Status: string(types.ExecutionStatusFailed), Error: "finalizer_failed"},
		{Status: string(types.ExecutionStatusFailed), Error: "States.TaskFailed", Cause: "provider_reconciliation_failed"},
		succeeded(),
	} {
		wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, result, opts), "fixture unreconciled failure was not proved")
	}
	// Siblings of the uncommitted branch must still have committed manifests.
	codex := providerWork(t, started, reviewer.Codex)
	key, err := artifacts.RunKey(started.RunID, manifests.ReviewResultPath(codex.Provider, codex.ReviewerKey(), codex.ProviderAttemptID))
	if err != nil {
		t.Fatal(err)
	}
	delete(store.objects, key)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, unreconciled(), opts), "fixture provider manifest is missing: codex")
}

// probedFixtureStore adds the exact-key listing probe. Its reads of absent keys
// are denied, as S3 answers them when ListBucket is scoped to a prefix.
type probedFixtureStore struct {
	*fixtureStore
	listDenied bool
}

func (s *probedFixtureStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if _, ok := s.objects[key]; !ok && strings.Contains(key, "/review/grok/") {
		return 0, "", deniedFixtureGet{}
	}
	return s.fixtureStore.GetExact(ctx, bucket, key, dest, max)
}

type deniedFixtureGet struct{}

func (deniedFixtureGet) Error() string       { return "denied" }
func (deniedFixtureGet) HTTPStatusCode() int { return 403 }

func (s *probedFixtureStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if s.listDenied && strings.Contains(key, "/review/grok/") {
		return false, &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	}
	_, ok := s.objects[key]
	return ok, nil
}

// The proof must show which branch went unreconciled: the injected provider's
// manifest must be confirmed absent, and a denied check is never absence.
func TestVerifyFixtureUnreconciledFailureRequiresInjectedBranchAbsent(t *testing.T) {
	opts := StartOptions{ExpectUnreconciledFailure: true}
	started := startFixture(t, opts)
	grok := providerWork(t, started, reviewer.Grok)
	key, err := artifacts.RunKey(started.RunID, manifests.ReviewResultPath(grok.Provider, grok.ReviewerKey(), grok.ProviderAttemptID))
	if err != nil {
		t.Fatal(err)
	}

	// A regressed injection commits the branch it should have left unreconciled.
	store := &fixtureStore{objects: map[string][]byte{}}
	commitInjected(t, store, started)
	commitProvider(t, store, started, grok, "success", reviewer.Success)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, unreconciled(), opts), "fixture uncommitted provider committed a manifest: grok")

	// A denied read is not evidence that the manifest is absent.
	store = &fixtureStore{objects: map[string][]byte{}, denied: map[string]bool{key: true}}
	commitInjected(t, store, started)
	err = VerifyFixture(context.Background(), store, started, unreconciled(), opts)
	wantVerifyFailure(t, err, "fixture uncommitted provider manifest could not be checked: grok")
	if strings.Contains(err.Error(), "denied") {
		t.Fatalf("storage error text leaked: %v", err)
	}

	// With the exact-key probe, a listed-absent key proves absence even though
	// the read itself is denied; a denied listing does not.
	probed := &probedFixtureStore{fixtureStore: &fixtureStore{objects: map[string][]byte{}}}
	commitInjected(t, probed.fixtureStore, started)
	if err := VerifyFixture(context.Background(), probed, started, unreconciled(), opts); err != nil {
		t.Fatal(err)
	}
	commitProvider(t, probed.fixtureStore, started, grok, "success", reviewer.Success)
	wantVerifyFailure(t, VerifyFixture(context.Background(), probed, started, unreconciled(), opts), "fixture uncommitted provider committed a manifest: grok")
	delete(probed.objects, key)
	probed.listDenied = true
	wantVerifyFailure(t, VerifyFixture(context.Background(), probed, started, unreconciled(), opts), "fixture uncommitted provider manifest could not be checked: grok")
}

func TestVerifyFixtureRejectsInvalidInput(t *testing.T) {
	started := startFixture(t, StartOptions{})
	store := &fixtureStore{objects: map[string][]byte{}}
	live := started
	live.Fixture = false
	for _, input := range []Started{live, {Fixture: true, Bucket: fixtureBucket, Providers: started.Providers}} {
		wantVerifyFailure(t, VerifyFixture(context.Background(), store, input, succeeded(), StartOptions{}), "fixture verification input is invalid")
	}
	wantVerifyFailure(t, VerifyFixture(context.Background(), nil, started, succeeded(), StartOptions{}), "fixture verification input is invalid")

	// The verdict mode must match what Start injected: an unreconciled-failure
	// verdict for a run without the uncommitted branch (whose committed
	// siblings would all pass) or a success verdict for one with it is refused.
	commitInjected(t, store, started)
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, started, unreconciled(), StartOptions{ExpectUnreconciledFailure: true}), "fixture verification input is invalid")
	injected := startFixture(t, StartOptions{ExpectUnreconciledFailure: true})
	wantVerifyFailure(t, VerifyFixture(context.Background(), store, injected, succeeded(), StartOptions{}), "fixture verification input is invalid")
}

// liveStarted is a live execution's identity: no fixture outcomes are injected.
func liveStarted() Started {
	return Started{ARN: "arn:live", RunID: "abcdefghijklmnop", Bucket: fixtureBucket, ConsolidationAttemptID: "normattempt00001",
		Providers: []cloudstage.ProviderWork{
			{Provider: reviewer.Codex, ReviewerID: reviewer.Codex, ProviderAttemptID: "codexattempt0001"},
			{Provider: reviewer.Claude, ReviewerID: "claude-low", ProviderAttemptID: "claudeattempt001"},
		}}
}

// PR 31 runs SUCCEEDED while the Codex review and consolidation committed
// usage_limit failures and no review was published.
func TestVerifyReviewReportsCommittedFailuresOfASucceededExecution(t *testing.T) {
	started := liveStarted()
	store := &fixtureStore{objects: map[string][]byte{}}
	codex := providerManifest(started, started.Providers[0], "failed", reviewer.UsageLimit)
	codex.Failure = "codex exec-review: usage_limit: subscription usage limit was reached (exit code 1)"
	storeProvider(t, store, started, started.Providers[0], codex)
	commitProvider(t, store, started, started.Providers[1], "success", reviewer.Success)
	commitConsolidation(t, store, started, "failed", reviewer.UsageLimit)
	outcomes, err := VerifyReview(context.Background(), store, started)
	if err != nil {
		t.Fatal(err)
	}
	want := []ReviewOutcome{{"codex", "usage_limit", codex.Failure}, {"claude-low", "success", ""}, {"consolidate", "usage_limit", ""}}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes=%+v", outcomes)
	}
	for i := range want {
		if outcomes[i] != want[i] {
			t.Fatalf("outcome %d = %+v, want %+v", i, outcomes[i], want[i])
		}
	}
}

func TestVerifyReviewRequiresCommittedRecords(t *testing.T) {
	started := liveStarted()
	// Consolidation is skipped when no reviewer succeeded; there is nothing to read.
	store := &fixtureStore{objects: map[string][]byte{}}
	for _, work := range started.Providers {
		commitProvider(t, store, started, work, "failed", reviewer.NativeFailed)
	}
	if outcomes, err := VerifyReview(context.Background(), store, started); err != nil || len(outcomes) != 2 || outcomes[0].Classification != "native_failed" {
		t.Fatalf("outcomes=%+v err=%v", outcomes, err)
	}
	// A successful reviewer requires a committed consolidation record.
	commitProvider(t, store, started, started.Providers[1], "success", reviewer.Success)
	_, err := VerifyReview(context.Background(), store, started)
	wantVerifyFailure(t, err, "consolidation manifest is missing")
	// A denied read is not reported as absence.
	key, _ := artifacts.RunKey(started.RunID, manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, "codexattempt0001"))
	store.denied = map[string]bool{key: true}
	_, err = VerifyReview(context.Background(), store, started)
	wantVerifyFailure(t, err, "reviewer manifest could not be read: codex")
}

func TestVerifyReviewReportsACompleteReview(t *testing.T) {
	started := liveStarted()
	store := &fixtureStore{objects: map[string][]byte{}}
	for i := range started.Providers {
		started.Providers[i].ProductOutcome = "success" // links each normalization in the committed consolidation input
		commitProvider(t, store, started, started.Providers[i], "success", reviewer.Success)
	}
	commitConsolidation(t, store, started, "success", reviewer.Success)
	outcomes, err := VerifyReview(context.Background(), store, started)
	if err != nil || len(outcomes) != 3 || outcomes[2] != (ReviewOutcome{Component: "consolidate", Classification: "success"}) {
		t.Fatalf("outcomes=%+v err=%v", outcomes, err)
	}
}
