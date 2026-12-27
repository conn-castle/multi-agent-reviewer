package cloudstage

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// replayPreparation verifies a committed run and its immutable snapshot.
// Uncommitted digest-addressed snapshots can be reused by a later attempt.
func replayPreparation(ctx context.Context, store artifacts.Store, req PrepareRequest, handoff AdmissionHandoff) (bool, error) {
	loaded, err := stage.LoadPreparedRun(ctx, store, req.Bucket, req.RunID)
	if errors.Is(err, stage.ErrPreparationMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return false, err
	}
	run := loaded.Manifest
	if run.Repository.ID != handoff.RepositoryID || run.HeadCommit != handoff.Admission.Head || run.BaseCommit != handoff.Admission.Base || !reflect.DeepEqual(run.Admission, &handoff.Admission) {
		return false, failure.New("committed preparation admission mismatch")
	}
	if !strings.EqualFold(run.Repository.Owner+"/"+run.Repository.Name, owner+"/"+name) || run.PullRequest != req.PullNumber || !reflect.DeepEqual(run.Settings, req.Settings) || !reflect.DeepEqual(run.ReviewerIDs(), SelectedReviewers(req.Providers)) {
		return false, failure.New("committed preparation does not match invocation")
	}
	if err := loaded.VerifyArtifacts(ctx, store, req.Bucket); err != nil {
		return false, err
	}
	return true, nil
}
