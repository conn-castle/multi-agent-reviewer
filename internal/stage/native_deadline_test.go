package stage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// noAgent fails the test if consolidation starts native work.
type noAgent struct{ t *testing.T }

func (a noAgent) Run(context.Context, findings.Request) error {
	a.t.Error("Consolidate started native work after the native-work deadline")
	return errors.New("unexpected native work")
}

// The native-work deadline bounds only native work: consolidation that needs no
// agent publishes as it would without the deadline.
func TestConsolidationWithoutFindingsIgnoresPassedNativeDeadline(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Claude, claudeProse})
	if r := normalize(t, store, ids[0], reviewAgent); r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("zero-finding Normalize: findings=%d err=%v", len(r.Findings), r.Err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := findings.LoadOperationSchemas(root)
	if err != nil {
		t.Fatal(err)
	}
	// The reserve's bound as the stage creates it, already fired.
	bounded, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	passed := logctx.WithDeadlineStopReason(bounded, context.Background(), reviewer.ReserveStopReason)
	if !reviewer.ReserveEnded(passed) {
		t.Fatal("test bound does not carry the reserve's stop reason")
	}
	result := ExecuteConsolidate(context.Background(), ConsolidateRequest{
		Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, ConsolidationAttemptID: testNorm,
		Providers: ids, Schemas: schemas, FindingsAgent: noAgent{t}, NativeWork: passed, WorkDir: t.TempDir(),
	})
	if result.Err != nil || result.Review == nil {
		t.Fatalf("Consolidate without findings failed after the native-work deadline: %v", result.Err)
	}
	if m := loadConsolidation(t, store, result); m.Outcome != "success" {
		t.Fatalf("normalization outcome = %s, want success", m.Outcome)
	}
}
