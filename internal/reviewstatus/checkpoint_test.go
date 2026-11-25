package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type checkpointStore struct {
	reviewprogress.Store
	calls int
	err   error
}

func (s *checkpointStore) Complete(_ context.Context, repo int64, pr int, a reviewprogress.Admission) error {
	s.calls++
	if repo != 1 || pr != 7 || a.RunID != runID || a.Head != strings.Repeat("a", 40) {
		return errors.New("wrong checkpoint identity")
	}
	return s.err
}

func TestReporterRecordsAnySuccessWithoutConsolidationOrGitHub(t *testing.T) {
	for _, scenario := range []string{"success_with_missing_sibling", "success_while_running", "success_with_failed_sibling", "success_with_unreadable_sibling", "all_failed", "wrong_input", "checkpoint_failure"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			var run prepare.Manifest
			if err := json.Unmarshal(h.objects["run-manifest.json"], &run); err != nil {
				t.Fatal(err)
			}
			run.Admission = &reviewprogress.Admission{RunID: runID, Ordinal: 1, Head: run.HeadCommit, Base: run.BaseCommit}
			run.ReviewRange = &prepare.ReviewRange{Scope: "full", BaseCommit: run.BaseCommit, Reason: "no successful review"}
			h.put("run-manifest.json", run)
			h.provider(0, "success")
			path := manifests.ProviderAttemptPath("codex", h.input.Providers[0].ProviderAttemptID)
			var provider manifests.ProviderAttempt
			if err := json.Unmarshal(h.objects[path], &provider); err != nil {
				t.Fatal(err)
			}
			provider.Input.RunManifestSizeBytes, provider.Input.RunManifestSHA256 = artifacts.HashBytes(h.objects["run-manifest.json"])
			if scenario == "all_failed" {
				provider.Outcome = "failed"
				provider.Classification = "usage_limit"
				provider.NativeOutput = nil
			}
			if scenario == "wrong_input" {
				provider.Input.RunManifestSHA256 = strings.Repeat("f", 64)
			}
			h.put(path, provider)
			if scenario == "all_failed" || scenario == "success_with_failed_sibling" {
				h.provider(1, "native_failed")
			}
			read := h.r.ReadProviderManifest
			reads := map[string]int{}
			h.r.ReadProviderManifest = func(ctx context.Context, run string, id stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
				reads["runs/"+run+"/"+manifests.ProviderAttemptPath(id.Provider, id.AttemptID)]++
				if scenario == "success_with_unreadable_sibling" && id.Provider == "claude" {
					return stage.LoadedProviderAttempt{}, errors.New("sibling storage unavailable")
				}
				return read(ctx, run, id)
			}
			progress := &checkpointStore{}
			if scenario == "checkpoint_failure" {
				progress.err = errors.New("progress unavailable")
			}
			h.r.Progress = progress
			h.execution.description.Status = types.ExecutionStatusFailed
			if scenario == "success_while_running" {
				h.execution.description.Status = types.ExecutionStatusRunning
			}
			githubCalls := 0
			h.r.GitHub = func(context.Context, string) (GitHub, error) {
				githubCalls++
				return GitHub{}, errors.New("GitHub unavailable")
			}
			err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN, Failed: scenario != "success_while_running"})
			if err == nil {
				t.Fatal("failures must stay visible")
			}
			want := 1
			if scenario == "all_failed" || scenario == "wrong_input" {
				want = 0
			}
			if progress.calls != want {
				t.Fatalf("checkpoint calls=%d want %d", progress.calls, want)
			}
			if githubCalls != 1 {
				t.Fatal("checkpoint failure suppressed GitHub reporting")
			}
			if reads["runs/"+runID+"/"+path] != 1 {
				t.Fatal("checkpoint required a second artifact scan")
			}
			if scenario == "wrong_input" || scenario == "checkpoint_failure" {
				// Retry with a reachable GitHub boundary: retain the error but
				// publish the failed Check instead of suppressing all status.
				live := newHarness(t)
				h.r.GitHub = live.r.GitHub
				err = h.r.Report(context.Background(), Event{ExecutionARN: executionARN, Failed: true})
				if err == nil || len(live.checks) != 1 || live.checks[0].Conclusion != "failure" {
					t.Fatalf("checkpoint failure not reported: %v, %+v", err, live.checks)
				}
				if scenario == "checkpoint_failure" && !strings.Contains(live.checks[0].Output.Summary, "Reviewed-commit checkpoint") {
					t.Fatal("checkpoint persistence failure missing from Check")
				}
			}
		})
	}
}
