package lifecycle

import (
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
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
