package lifecycle

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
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
	if got, err := checkpoint.Read(ctx); err != nil || got != want {
		t.Fatalf("saved checkpoint = %+v, want %+v, error %v", got, want, err)
	}
	// The first invocation owns the item. A concurrent invocation must return
	// before calling S3, even though this checkpoint is inside an active scan.
	worker := retention.Worker{Checkpoints: checkpoint, Cutoff: alpha52, Now: func() time.Time { return now }}
	if err := worker.Run(ctx); err != nil {
		t.Fatalf("overlapping renewal: %v", err)
	}
	if got, err := checkpoint.Read(ctx); err != nil || got != want {
		t.Fatalf("overlap changed checkpoint: %+v, error %v", got, err)
	}
	later := now.Add(16 * time.Minute)
	got, takeover, err := checkpoint.Acquire(ctx, later)
	if err != nil || takeover == "" || takeover == token || got != want {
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

func TestArchiveRenewalResumesIndependentlyWithRollbackSafeCheckpoint(t *testing.T) {
	store, client := localStore(t)
	ctx := t.Context()
	history := retention.Store{API: client, Table: store.Table}
	archive := history.Archive()
	start := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	now := start
	// Seed the completed record exactly as alpha.54 would have saved it.
	legacyKey := map[string]dtypes.AttributeValue{
		"pk": maintenance.S("review-retention"), "sk": maintenance.S("review-retention"),
	}
	legacy := map[string]dtypes.AttributeValue{
		"pk": legacyKey["pk"], "sk": legacyKey["sk"],
		"data": maintenance.S(`{"lastCompleted":"2026-11-25T12:00:00Z","protectedUntil":"2027-02-23T12:00:00Z"}`),
	}
	if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(store.Table), Item: legacy}); err != nil {
		t.Fatal(err)
	}

	first := stypes.ObjectVersion{Key: aws.String("review-archive/a/manifest.json"), VersionId: aws.String("v1"), LastModified: aws.Time(start.Add(-30 * time.Minute))}
	fresh := stypes.ObjectVersion{Key: aws.String("review-archive/b/manifest.json"), VersionId: aws.String("v2"), LastModified: aws.Time(start.Add(time.Second))}
	pageFailure := errors.New("temporarily unavailable archive page")
	archiveLists := 0
	var putsMu sync.Mutex
	var puts []s3.PutObjectRetentionInput
	objects := archiveRenewalObjects{
		list: func(in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			if aws.ToString(in.Prefix) != "review-archive/" {
				if now.Equal(start) {
					t.Errorf("legacy scan was supposed to be sleeping, listed %q", aws.ToString(in.Prefix))
				}
				return &s3.ListObjectVersionsOutput{}, nil
			}
			archiveLists++
			switch archiveLists {
			case 1:
				if in.KeyMarker != nil || in.VersionIdMarker != nil {
					t.Errorf("initial archive list used a cursor: %+v", in)
				}
				return &s3.ListObjectVersionsOutput{
					IsTruncated: aws.Bool(true), NextKeyMarker: first.Key, NextVersionIdMarker: first.VersionId,
					Versions: []stypes.ObjectVersion{first},
				}, nil
			case 2, 3:
				if aws.ToString(in.KeyMarker) != *first.Key || aws.ToString(in.VersionIdMarker) != *first.VersionId {
					t.Errorf("archive list did not resume at the saved cursor: %+v", in)
				}
				if archiveLists == 2 {
					return nil, pageFailure
				}
				return &s3.ListObjectVersionsOutput{Versions: []stypes.ObjectVersion{fresh}}, nil
			default:
				if in.KeyMarker != nil || in.VersionIdMarker != nil {
					t.Errorf("next archive cycle used an old cursor: %+v", in)
				}
				return &s3.ListObjectVersionsOutput{Versions: []stypes.ObjectVersion{first, fresh}}, nil
			}
		},
		put: func(in *s3.PutObjectRetentionInput) {
			putsMu.Lock()
			defer putsMu.Unlock()
			puts = append(puts, *in)
		},
	}
	worker := retention.Worker{
		Objects: objects, Checkpoints: history, ArchiveCheckpoints: archive,
		Cutoff: start.Add(-time.Hour), Now: func() time.Time { return now },
	}
	if err := worker.Run(ctx); !errors.Is(err, pageFailure) {
		t.Fatalf("first invocation returned %v, want %v", err, pageFailure)
	}
	saved, err := client.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: legacyKey, ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved.Item, legacy) {
		t.Fatalf("paused archive changed the alpha.54 record: %v", saved.Item)
	}
	if cp, err := archive.Read(ctx); err != nil || cp.Prefix != 0 || cp.KeyMarker != *first.Key ||
		cp.VersionMarker != *first.VersionId || !cp.CycleStarted.Equal(start) || cp.Failures != 1 {
		t.Fatalf("archive checkpoint = %+v, error %v", cp, err)
	}

	now = start.Add(24 * time.Hour)
	if err := worker.Run(ctx); err != nil {
		t.Fatal(err)
	}
	lockTerm := 90 * 24 * time.Hour
	if cp, err := archive.Read(ctx); err != nil || !cp.CycleStarted.IsZero() ||
		!cp.ProtectedUntil.Equal(start.Add(lockTerm)) || cp.Failures != 0 {
		t.Fatalf("completed archive checkpoint = %+v, error %v", cp, err)
	}
	now = start.Add(59*24*time.Hour - time.Second)
	if err := worker.Run(ctx); err != nil || archiveLists != 3 || len(puts) != 1 ||
		aws.ToString(puts[0].VersionId) != *first.VersionId {
		t.Fatalf("before next cycle: archive listings %d, writes %v, error %v", archiveLists, puts, err)
	}
	// The next daily tick can be just under a day after the cycle becomes due.
	now = now.Add(24 * time.Hour)
	if err := worker.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, put := range puts[1:] {
		if aws.ToString(put.VersionId) == *fresh.VersionId &&
			put.Retention.Mode == stypes.ObjectLockRetentionModeCompliance &&
			now.Before(fresh.LastModified.Add(lockTerm)) &&
			aws.ToTime(put.Retention.RetainUntilDate).Equal(now.Add(lockTerm)) {
			return
		}
	}
	t.Fatalf("archive version written during the first cycle was not renewed before its default lock expired: %v", puts)
}

type archiveRenewalObjects struct {
	retention.ObjectAPI
	list func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error)
	put  func(*s3.PutObjectRetentionInput)
}

func (o archiveRenewalObjects) ListObjectVersions(_ context.Context, in *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	return o.list(in)
}

func (o archiveRenewalObjects) PutObjectRetention(_ context.Context, in *s3.PutObjectRetentionInput, _ ...func(*s3.Options)) (*s3.PutObjectRetentionOutput, error) {
	o.put(in)
	return &s3.PutObjectRetentionOutput{}, nil
}
