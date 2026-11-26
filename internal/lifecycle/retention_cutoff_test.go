package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/retention"
)

func TestReviewRetentionCutoffKeepsEarlierHistoryWhenCutoverIsAmbiguous(t *testing.T) {
	floor := time.Date(2026, 11, 25, 4, 34, 0, 0, time.UTC)
	now := floor.Add(30 * 24 * time.Hour)
	transition := floor.Add(12 * time.Hour)
	proven := Operation{Target: Candidate{Version: "v0.1.0-alpha.52"}, Created: transition.Add(-time.Hour), Updated: transition,
		Phase: "complete", Step: "resume", Quiesced: true}
	failed := proven
	failed.Created, failed.Updated, failed.Phase = floor, transition.Add(-2*time.Hour), "failed"
	unproven := proven
	unproven.Quiesced = false
	predates := proven
	predates.Created, predates.Updated = floor.Add(-2*time.Hour), floor.Add(-time.Hour)
	for _, row := range []struct {
		name       string
		operations []Operation
		cutoff     time.Time
	}{
		{"operator update without history", nil, floor},
		{"quiesced alpha.52", []Operation{proven}, transition},
		{"unproven local alpha.52", []Operation{unproven}, floor},
		{"failed earlier alpha.52 then retry", []Operation{proven, failed}, floor},
		{"record predating first deployment", []Operation{predates}, floor},
		{"Assets committed before saved progress", []Operation{{
			Target: Candidate{Version: "v0.1.0-alpha.54"}, Created: now.Add(-48 * time.Hour),
			Updated: now.Add(-24 * time.Hour), Phase: "failed", Step: "apply", Quiesced: true,
			Changes: []StackChange{{Stack: "MarAssets", State: "executing"}},
		}}, floor},
		{"first activation on later release", []Operation{{
			Target: Candidate{Version: "v0.1.0-alpha.55"}, Created: now.Add(-48 * time.Hour),
			Updated: now.Add(-24 * time.Hour), Phase: "failed", Step: "apply", Quiesced: true,
			Changes: []StackChange{{Stack: "MarAssets", State: "updated"}},
		}}, floor},
	} {
		t.Run(row.name, func(t *testing.T) {
			if cutoff := reviewRetentionCutoff(now, row.operations); !cutoff.Equal(row.cutoff) {
				t.Fatalf("cutoff %v, want %v", cutoff, row.cutoff)
			}
		})
	}
}

func TestReviewRetentionCutoffProvisionsFromRetainedDeploymentRecords(t *testing.T) {
	store, client := localStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	alpha52 := alpha52FirstDeployment.Add(time.Minute)
	if err := store.Record(ctx, "operation/retention-fixture", Operation{
		Target: Candidate{Version: "v0.1.0-alpha.52"}, Quiesced: true, Phase: "complete", Step: "resume",
		Created: alpha52.Add(-time.Hour), Updated: alpha52,
	}, nil); err != nil {
		t.Fatal(err)
	}
	a := &AWS{Store: store}
	event := cfn.Event{RequestType: cfn.RequestCreate, ResourceType: retentionCutoffResource, StackID: "app"}
	id, attrs, err := a.SchemaProvision(ctx, event)
	if err != nil || attrs["Cutoff"] != alpha52.Format(time.RFC3339) || attrs["Activated"] == attrs["Cutoff"] {
		t.Fatalf("provisioned attributes %v, ID %q, error %v", attrs, id, err)
	}
	event.RequestType, event.PhysicalResourceID = cfn.RequestUpdate, id
	updated, next, err := a.SchemaProvision(ctx, event)
	if err != nil || updated != id || next["Cutoff"] != attrs["Cutoff"] || next["Activated"] != attrs["Activated"] {
		t.Fatalf("update changed the cutoff: attributes %v, ID %q, error %v", next, updated, err)
	}
	checkpoint := retention.Store{API: client, Table: store.Table}
	if cp, err := checkpoint.Read(ctx); err != nil || !cp.CycleStarted.IsZero() {
		t.Fatalf("initial checkpoint = %+v, error %v", cp, err)
	}
	_, token, err := checkpoint.Acquire(ctx, now)
	if err != nil || token == "" {
		t.Fatalf("initial lease: %q, %v", token, err)
	}
	want := retention.Checkpoint{CycleStarted: now.Truncate(time.Second), KeyMarker: "runs/fixture", VersionMarker: "fixture-v1", Failures: 2}
	if err := checkpoint.Save(ctx, want, token); err != nil {
		t.Fatal(err)
	}
	if got, err := checkpoint.Read(ctx); err != nil || !equalRetentionCheckpoints(got, want) {
		t.Fatalf("saved checkpoint = %+v, want %+v, error %v", got, want, err)
	}
	// The first invocation owns the item. A concurrent invocation must return
	// before calling S3, even though this checkpoint is inside an active scan.
	worker := retention.Worker{Checkpoints: checkpoint, Cutoff: alpha52, Now: func() time.Time { return now }}
	if err := worker.Run(ctx); err != nil {
		t.Fatalf("overlapping renewal: %v", err)
	}
	if got, err := checkpoint.Read(ctx); err != nil || !equalRetentionCheckpoints(got, want) {
		t.Fatalf("overlap changed checkpoint: %+v, error %v", got, err)
	}
	later := now.Add(16 * time.Minute)
	got, takeover, err := checkpoint.Acquire(ctx, later)
	if err != nil || takeover == "" || takeover == token || !equalRetentionCheckpoints(got, want) {
		t.Fatalf("expired lease takeover = %q, checkpoint %+v, error %v", takeover, got, err)
	}
	if err := checkpoint.Save(ctx, retention.Checkpoint{}, token); err == nil {
		t.Fatal("expired holder overwrote checkpoint progress")
	}
	if err := checkpoint.Release(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, other, err := checkpoint.Acquire(ctx, later); err != nil || other != "" {
		t.Fatalf("expired holder unlocked the new lease: %q, %v", other, err)
	}
	if err := checkpoint.Release(ctx, takeover); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(ctx); err != nil {
		t.Fatalf("checkpoint replaced lifecycle control: %v", err)
	}
}

func TestReviewRetentionResumesSavedPageAndRenewsNewVersionNextCycle(t *testing.T) {
	store, client := localStore(t)
	checkpoints := retention.Store{API: client, Table: store.Table}
	ctx := t.Context()
	start := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	now := start
	first := types.ObjectVersion{
		Key: aws.String("runs/a/manifest.json"), VersionId: aws.String("v1"), LastModified: aws.Time(start.Add(-time.Minute)),
	}
	fresh := types.ObjectVersion{
		Key: aws.String("runs/b/manifest.json"), VersionId: aws.String("v2"), LastModified: aws.Time(start.Add(time.Second)),
	}
	freshDefaultExpiry := fresh.LastModified.Add(retention.RetentionTerm)
	pageFailure := errors.New("version listing temporarily unavailable")
	runsLists := 0
	type renewal struct {
		Key, Version string
		Mode         types.ObjectLockRetentionMode
		Until        time.Time
	}
	var renewalsMu sync.Mutex
	renewals := make(map[renewal]int)
	assertRenewals := func(want ...renewal) {
		t.Helper()
		expected := make(map[renewal]int, len(want))
		for _, lock := range want {
			expected[lock]++
		}
		renewalsMu.Lock()
		defer renewalsMu.Unlock()
		if !maps.Equal(renewals, expected) {
			t.Fatalf("renewals = %+v, want %+v", renewals, expected)
		}
		clear(renewals)
	}
	objects := retentionTestObjects{
		list: func(in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			if aws.ToString(in.Prefix) != "runs/" {
				return &s3.ListObjectVersionsOutput{}, nil
			}
			runsLists++
			keyMarker, versionMarker := "", ""
			if runsLists == 2 || runsLists == 3 {
				keyMarker, versionMarker = *first.Key, *first.VersionId
			}
			if aws.ToString(in.KeyMarker) != keyMarker || aws.ToString(in.VersionIdMarker) != versionMarker {
				return nil, fmt.Errorf("runs listing %d used cursor %q/%q, want %q/%q",
					runsLists, aws.ToString(in.KeyMarker), aws.ToString(in.VersionIdMarker), keyMarker, versionMarker)
			}
			switch runsLists {
			case 1:
				return &s3.ListObjectVersionsOutput{
					IsTruncated: aws.Bool(true), NextKeyMarker: first.Key, NextVersionIdMarker: first.VersionId,
					Versions: []types.ObjectVersion{first},
				}, nil
			case 2:
				return nil, pageFailure
			case 3:
				return &s3.ListObjectVersionsOutput{Versions: []types.ObjectVersion{fresh}}, nil
			case 4:
				return &s3.ListObjectVersionsOutput{Versions: []types.ObjectVersion{first, fresh}}, nil
			default:
				return nil, fmt.Errorf("unexpected runs listing %d", runsLists)
			}
		},
		put: func(in *s3.PutObjectRetentionInput) error {
			if in.Retention == nil {
				return errors.New("retention request is missing the lock")
			}
			lock := renewal{
				Key: aws.ToString(in.Key), Version: aws.ToString(in.VersionId),
				Mode: in.Retention.Mode, Until: aws.ToTime(in.Retention.RetainUntilDate).UTC(),
			}
			if lock.Key == *fresh.Key && lock.Version == *fresh.VersionId && !lock.Until.After(freshDefaultExpiry) {
				return fmt.Errorf("requested lock expiry %s does not extend the default expiry %s", lock.Until, freshDefaultExpiry)
			}
			renewalsMu.Lock()
			defer renewalsMu.Unlock()
			renewals[lock]++
			return nil
		},
	}
	worker := retention.Worker{
		Objects: objects, Checkpoints: checkpoints, Cutoff: start.Add(-time.Hour),
		Now: func() time.Time { return now },
	}
	if err := worker.Run(ctx); !errors.Is(err, pageFailure) {
		t.Fatalf("first invocation error = %v, want %v", err, pageFailure)
	}
	firstRenewal := renewal{
		Key: *first.Key, Version: *first.VersionId, Mode: types.ObjectLockRetentionModeCompliance,
		Until: start.Add(retention.RetentionTerm),
	}
	assertRenewals(firstRenewal)
	// The persisted cycle start is in UTC. Expect the same instant in another zone.
	paused := retention.Checkpoint{
		CycleStarted: start.In(time.FixedZone("fixture", -5*60*60)), KeyMarker: *first.Key,
		VersionMarker: *first.VersionId, Failures: 1,
	}
	if got, err := checkpoints.Read(ctx); err != nil || !equalRetentionCheckpoints(got, paused) {
		t.Fatalf("saved checkpoint = %+v, want %+v, error %v", got, paused, err)
	}

	now = start.Add(24 * time.Hour)
	if err := worker.Run(ctx); err != nil {
		t.Fatalf("resume saved checkpoint: %v", err)
	}
	completed := retention.Checkpoint{LastCompleted: now, ProtectedUntil: start.Add(retention.RetentionTerm)}
	if got, err := checkpoints.Read(ctx); err != nil || !equalRetentionCheckpoints(got, completed) {
		t.Fatalf("completed checkpoint = %+v, want %+v, error %v", got, completed, err)
	}
	if runsLists != 3 {
		t.Fatalf("resumed cycle made %d runs listings, want 3", runsLists)
	}
	assertRenewals()

	now = completed.ProtectedUntil.Add(-retention.RenewalLead - time.Second)
	if err := worker.Run(ctx); err != nil || runsLists != 3 {
		t.Fatalf("before the next cycle: runs listings %d, error %v", runsLists, err)
	}
	if got, err := checkpoints.Read(ctx); err != nil || !equalRetentionCheckpoints(got, completed) {
		t.Fatalf("checkpoint before the next cycle = %+v, want unchanged %+v, error %v", got, completed, err)
	}
	assertRenewals()

	// A daily invocation can arrive just under a day after the cycle is due.
	now = now.Add(24 * time.Hour)
	if err := worker.Run(ctx); err != nil {
		t.Fatalf("next renewal cycle: %v", err)
	}
	nextUntil := now.Add(retention.RetentionTerm)
	firstRenewal.Until = nextUntil
	assertRenewals(firstRenewal, renewal{
		Key: *fresh.Key, Version: *fresh.VersionId, Mode: types.ObjectLockRetentionModeCompliance, Until: nextUntil,
	})
	nextCompleted := retention.Checkpoint{LastCompleted: now, ProtectedUntil: nextUntil}
	if got, err := checkpoints.Read(ctx); err != nil || !equalRetentionCheckpoints(got, nextCompleted) {
		t.Fatalf("next completed checkpoint = %+v, want %+v, error %v", got, nextCompleted, err)
	}
}

func equalRetentionCheckpoints(got, want retention.Checkpoint) bool {
	return got.CycleStarted.Equal(want.CycleStarted) &&
		got.LastCompleted.Equal(want.LastCompleted) &&
		got.ProtectedUntil.Equal(want.ProtectedUntil) &&
		got.Prefix == want.Prefix &&
		got.KeyMarker == want.KeyMarker &&
		got.VersionMarker == want.VersionMarker &&
		got.Failures == want.Failures
}

type retentionTestObjects struct {
	list func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error)
	put  func(*s3.PutObjectRetentionInput) error
}

func (o retentionTestObjects) ListObjectVersions(_ context.Context, in *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	return o.list(in)
}

func (o retentionTestObjects) PutObjectRetention(_ context.Context, in *s3.PutObjectRetentionInput, _ ...func(*s3.Options)) (*s3.PutObjectRetentionOutput, error) {
	if err := o.put(in); err != nil {
		return nil, err
	}
	return &s3.PutObjectRetentionOutput{}, nil
}

func (o retentionTestObjects) GetObjectRetention(_ context.Context, in *s3.GetObjectRetentionInput, _ ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error) {
	return nil, fmt.Errorf("unexpected retention read for %s version %s", aws.ToString(in.Key), aws.ToString(in.VersionId))
}
