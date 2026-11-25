package cloudstage

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// ReplayPreparation verifies a committed run and its immutable snapshot.
// Uncommitted digest-addressed snapshots can be reused by a later attempt.
func ReplayPreparation(ctx context.Context, raw []byte, host Host) (bool, error) {
	req, err := DecodePrepare(raw)
	if err != nil {
		return false, err
	}
	host = host.defaults()
	store, err := host.loadStore(ctx)
	if err != nil {
		return false, err
	}
	fromStoredInput := req.StoredInput != nil
	if err = req.hydrate(ctx, store); err != nil {
		return false, err
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	var handoff *AdmissionHandoff
	if req.Admission != nil {
		h, err := loadAdmission(ctx, store, req)
		if err != nil {
			return false, err
		}
		handoff = &h
	}
	return replayPreparation(ctx, store, req, handoff)
}

func replayPreparation(ctx context.Context, store artifacts.Store, req PrepareRequest, handoff *AdmissionHandoff) (bool, error) {
	loaded, err := stage.LoadPreparedRun(ctx, store, req.Bucket, req.RunID)
	if errors.Is(err, stage.ErrPreparationMissing) {
		_, partials, keyErr := preparationKeys(req.RunID)
		if keyErr != nil {
			return false, keyErr
		}
		for _, key := range partials {
			present, probed, err := artifacts.ProbeExists(ctx, store, req.Bucket, key)
			if err != nil {
				return false, err
			}
			if !probed {
				return false, failure.New("preparation replay requires authoritative object probes")
			}
			if present {
				return false, failure.New(fmt.Sprintf("partial preparation upload at %s requires investigation", key))
			}
		}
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
	if handoff != nil && (run.Repository.ID != handoff.RepositoryID || run.HeadCommit != handoff.Admission.Head || run.BaseCommit != handoff.Admission.Base || !reflect.DeepEqual(run.Admission, &handoff.Admission)) {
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

func ClassifyPreparationCapacity(ctx context.Context, raw []byte, host Host, path string, err error) error {
	req, e := DecodePrepare(raw)
	if e != nil {
		return err
	}
	host = host.defaults()
	store, e := host.loadStore(ctx)
	if e != nil {
		return err
	}
	return preparationCapacity(ctx, host, store, req, path, err)
}
