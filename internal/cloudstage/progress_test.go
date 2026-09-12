package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

type captureProgress struct {
	reviewprogress.Store
	completed map[string]reviewprogress.Coverage
	err       error
}

func (s *captureProgress) Complete(_ context.Context, _ int64, _ int, _ reviewprogress.Admission, c map[string]reviewprogress.Coverage) error {
	s.completed = c
	return s.err
}

func TestSuccessfulCoverageExcludesFailedProvidersAndSurfacesStorageFailure(t *testing.T) {
	for _, success := range []bool{false, true} {
		var capture captureProgress
		store, run, req := failedProviderFinalize(t)
		if success {
			store, run, req = normalizationFinalize(t, "success")
		}
		if err := json.Unmarshal(testRunBody(), &run); err != nil {
			t.Fatal(err)
		}
		run.Admission = &reviewprogress.Admission{RunID: run.RunID, Ordinal: 1, Head: run.HeadCommit, Base: run.BaseCommit}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		req.RunManifest.SizeBytes, req.RunManifest.SHA256 = artifacts.HashBytes(raw)
		put(store, "runs/"+run.RunID+"/run-manifest.json", raw)
		if err = completeCoverage(context.Background(), Host{Progress: &capture}, store, req); err != nil {
			t.Fatal(err)
		}
		if success && len(capture.completed) != 1 || !success && len(capture.completed) != 0 {
			t.Fatalf("success %v coverage %+v", success, capture.completed)
		}
		capture.err = errors.New("storage unavailable")
		if err = completeCoverage(context.Background(), Host{Progress: &capture}, store, req); !errors.Is(err, capture.err) {
			t.Fatalf("coverage failure hidden: %v", err)
		}
	}
}
