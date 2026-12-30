package stage

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"io"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// accessDenied is S3's answer to a read of an absent key when the caller's
// s3:ListBucket grant is conditioned on s3:prefix.
type accessDenied struct{}

func (accessDenied) Error() string       { return "AccessDenied" }
func (accessDenied) HTTPStatusCode() int { return 403 }

// deniedMissStore answers reads of absent keys with 403 and has no exact-key
// probe, like a role without list authority.
type deniedMissStore struct{ *memStore }

func (s deniedMissStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	size, sum, err := s.memStore.GetExact(ctx, bucket, key, dest, max)
	if artifacts.IsNotFound(err) && !probeAllowed(key) {
		return 0, "", accessDenied{}
	}
	return size, sum, err
}

// conditionedListStore adds the exact-key listing probe that a conditioned
// s3:ListBucket grant allows, or denies it.
type conditionedListStore struct {
	deniedMissStore
	listDenied  bool
	deniedReads int
}

func (s *conditionedListStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	size, sum, err := s.deniedMissStore.GetExact(ctx, bucket, key, dest, max)
	if errors.As(err, new(accessDenied)) {
		s.deniedReads++
	}
	return size, sum, err
}

func (s *conditionedListStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	_, ok := s.Lookup(key)
	if !ok && s.listDenied && !probeAllowed(key) {
		return false, accessDenied{}
	}
	return ok, nil
}

// The Consolidate writer can prove absence at its own result key even
// when the test denies absence checks for its Normalize inputs.
func probeAllowed(key string) bool {
	return strings.HasSuffix(key, "/"+artifacts.PrepareResultPath) ||
		key == artifacts.RunPrefix(testRun)+"/"+manifests.ConsolidateResultPath(testNorm)
}

var absenceStores = []struct {
	name   string
	wrap   func(*memStore) artifacts.Store
	absent bool
}{
	{"exact probe proves absence", func(m *memStore) artifacts.Store { return &conditionedListStore{deniedMissStore: deniedMissStore{m}} }, true},
	{"denied probe is not absence", func(m *memStore) artifacts.Store {
		return &conditionedListStore{deniedMissStore: deniedMissStore{m}, listDenied: true}
	}, false},
	{"denied read without a probe is not absence", func(m *memStore) artifacts.Store { return deniedMissStore{m} }, false},
}

func TestConditionedListingStillIdentifiesMissingNormalization(t *testing.T) {
	for _, tc := range absenceStores {
		t.Run(tc.name, func(t *testing.T) {
			base := newMemStore()
			ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, codexReview})
			if r := normalize(t, base, ids[0], reviewAgent); r.Status != manifests.NormalizationRecorded {
				t.Fatalf("sibling Normalize: %v", r.Err)
			}
			result := group(t, tc.wrap(base), ids, reviewAgent)
			m := loadConsolidation(t, base, result)
			want := "reviewer claude: MAR could not read the Normalize result from S3"
			if tc.absent {
				want = "reviewer claude: Normalize did not save a result"
			}
			if m.Outcome != "failed" || !strings.Contains(m.Failure, want) {
				t.Fatalf("outcome=%s failure=%q want %q", m.Outcome, m.Failure, want)
			}
		})
	}
}

func TestConditionedListingStillIdentifiesMissingProviderCompletion(t *testing.T) {
	for _, tc := range absenceStores {
		t.Run(tc.name, func(t *testing.T) {
			base := newMemStore()
			ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
			delete(base.Objects, base.key(manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, ids[0].AttemptID)))
			_, err := LoadProviderAttempts(context.Background(), tc.wrap(base), testBucket, testRun, ids)
			want := "MAR could not read a reviewer's saved result"
			if tc.absent {
				want = "a reviewer's saved result is missing"
			}
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("err=%v want %q", err, want)
			}
		})
	}
}

func TestConditionedListingStillRecordsNormalizationLaunchFailure(t *testing.T) {
	for _, tc := range absenceStores {
		t.Run(tc.name, func(t *testing.T) {
			base := newMemStore()
			ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
			f := NormalizationLaunchFailure{
				Identity: NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm},
				Bucket:   testBucket, Error: "States.TaskFailed",
				ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
			}
			store := tc.wrap(base)
			r, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, f)
			if tc.absent {
				if err != nil || !NormalizationCommitted(r) || r.Manifest.RecordedBy != "orchestration" {
					t.Fatalf("absent manifest was not recorded: %+v err=%v", r, err)
				}
				// Absence is expected here: it is probed first, so no denied
				// read (and no misleading access-failure log) precedes it.
				if probe, ok := store.(*conditionedListStore); ok && probe.deniedReads != 0 {
					t.Fatalf("absent manifest was read before probing: %d denied reads", probe.deniedReads)
				}
				return
			}
			var classified *reviewer.Error
			if err == nil || !errors.As(err, &classified) || classified.Message != "Normalize result existence check failed" || reviewer.Classify(err) != ClassificationArtifactTransfer {
				t.Fatalf("unproven absence was treated as absent: %+v err=%v", r, err)
			}
			if !errors.As(err, new(accessDenied)) {
				t.Fatalf("denial cause was dropped: %v", err)
			}
			if len(base.keysUnder(path.Dir(manifests.NormalizeResultPath(reviewer.Codex, testNorm)))) != 0 {
				t.Fatal("wrote evidence without proving the canonical manifest absent")
			}
		})
	}
}

// A provider attempt that failed before resolving its snapshot and settings
// records no selection; the published availability line names the run's
// configured selection for that reviewer, never a guessed default.
func TestUnresolvedAttemptPublishesConfiguredSelection(t *testing.T) {
	d := reviewsettings.Empty()
	d.Defaults.Instances[slices.Index(reviewsettings.Providers, reviewer.Codex)].Reviewer = reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "codex-configured", Reasoning: "medium"}}
	d.Defaults.Instances[slices.Index(reviewsettings.Providers, reviewer.Claude)].Reviewer = reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "claude-configured", Reasoning: "high", ReviewIntensity: "low"}}
	snapshot, err := d.Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	store := newMemStore()
	ids := seedRunWithSettings(t, store, &snapshot, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, ""})
	started := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	early := NewProviderManifest(testRun, reviewer.Claude, ids[1].AttemptID, manifests.UnresolvedSelection, manifests.UnresolvedSelection, "", 0, started)
	early.CheckoutIntegrity = "unknown"
	early.Outcome, early.Classification, early.CompletedAt = "failed", string(reviewer.LaunchFailed), started.Format(time.RFC3339)
	raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: early, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	if !early.UnverifiedInput() {
		t.Fatal("early failure must identify unverified input")
	}
	store.put(t, manifests.ReviewResultPath(reviewer.Claude, reviewer.Claude, ids[1].AttemptID), raw)
	if r := normalize(t, store, ids[0], reviewAgent); r.Status != manifests.NormalizationRecorded {
		t.Fatalf("sibling Normalize: %v", r.Err)
	}
	result := group(t, store, ids, reviewAgent)
	loadConsolidation(t, store, result)
	if result.Review == nil {
		t.Fatalf("Consolidate did not publish: %v", result.Err)
	}
	published, err := json.Marshal(result.Review)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(published), "Claude · claude-configured · high reasoning · low review unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run.") {
		t.Fatalf("availability line lacks the configured selection: %s", published)
	}
	if strings.Contains(string(published), manifests.UnresolvedSelection) {
		t.Fatalf("published a placeholder selection: %s", published)
	}
}
