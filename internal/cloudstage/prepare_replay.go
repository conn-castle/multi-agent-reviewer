package cloudstage

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// ReplayPreparation verifies an existing immutable snapshot; an ambiguous or
// partial upload never becomes permission to rerun preparation or use fallback.
func ReplayPreparation(ctx context.Context, raw []byte, host Host) (bool, error) {
	req, err := DecodePrepare(raw)
	if err != nil {
		return false, err
	}
	fromStoredInput := req.StoredInput != nil
	host = host.defaults()
	store, err := host.loadStore(ctx)
	if err != nil {
		return false, err
	}
	found := false
	for _, path := range preparedRunObjects {
		key, err := artifacts.RunKey(req.RunID, path)
		if err != nil {
			return false, err
		}
		present, probed, err := artifacts.ProbeExists(ctx, store, req.Bucket, key)
		if err != nil {
			return false, err
		}
		if !probed {
			return false, errors.New("preparation replay requires authoritative commit probe")
		}
		if path == "run-manifest.json" {
			found = present
		} else if present && !found {
			return false, errors.New("partial preparation upload requires investigation")
		}
	}
	if !found {
		return false, nil
	}
	if err = req.hydrate(ctx, store); err != nil {
		return false, err
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	loaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return false, err
	}
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return false, err
	}
	run := loaded.Manifest
	if req.Admission != nil {
		handoff, err := loadAdmission(ctx, store, req)
		if err != nil {
			return false, err
		}
		if run.Repository.ID != handoff.RepositoryID || run.HeadCommit != handoff.Admission.Head || run.BaseCommit != handoff.Admission.Base || !reflect.DeepEqual(run.Admission, &handoff.Admission) {
			return false, errors.New("committed preparation admission mismatch")
		}
	}
	if !strings.EqualFold(run.Repository.Owner+"/"+run.Repository.Name, owner+"/"+name) || run.PullRequest != req.PullNumber || !reflect.DeepEqual(run.Settings, req.Settings) || !reflect.DeepEqual(run.ReviewerIDs(), SelectedReviewers(req.Providers)) {
		return false, errors.New("committed preparation does not match invocation")
	}
	for _, a := range run.Artifacts {
		key, err := artifacts.RunKey(req.RunID, a.Path)
		if err != nil {
			return false, err
		}
		if err = store.GetVerified(ctx, req.Bucket, key, io.Discard, a.SizeBytes, a.SHA256); err != nil {
			return false, err
		}
	}
	if req.Admission != nil {
		if err := host.checkAlive(ctx); err != nil {
			return false, err
		}
		if err := writePreparationResult(ctx, store, req, false); err != nil {
			return false, err
		}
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
