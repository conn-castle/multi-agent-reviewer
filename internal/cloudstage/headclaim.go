package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

var errDuplicateHead = errors.New("pull request head already claimed")

// claimHead is permanent: a failed review does not allow a second run to review
// the same head. The original run may retry preparation without losing its claim.
func claimHead(ctx context.Context, store artifacts.Store, bucket, runID string, repoID int64, pr int, head string) error {
	if repoID <= 0 || pr <= 0 || len(head) != 40 {
		return errors.New("review head identity is invalid")
	}
	for _, c := range head {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return errors.New("review head SHA is invalid")
		}
	}
	key := fmt.Sprintf("review-heads/%d/%d/%s.json", repoID, pr, head)
	body, err := json.Marshal(struct {
		RunID string `json:"run_id"`
	}{runID})
	if err != nil {
		return err
	}
	size, sum := artifacts.HashBytes(body)
	err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrConditionalConflict) {
		// S3 documents retrying a 409 conditional conflict. Repeat the exact
		// conditional create, never an unconditional overwrite or model run.
		err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	}
	if err == nil {
		return nil
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return fmt.Errorf("review head claim failed: %w", err)
	}
	var existing bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &existing, 1024); err != nil {
		return fmt.Errorf("existing review head claim could not be read: %w", err)
	}
	if bytes.Equal(existing.Bytes(), body) {
		return nil
	}
	var prior struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(existing.Bytes(), &prior); err != nil || !artifacts.ValidID(prior.RunID) {
		return errors.New("existing review head claim is invalid")
	}
	return errDuplicateHead
}
