package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"golang.org/x/sync/errgroup"
)

const (
	retentionTerm = 90 * 24 * time.Hour
	// Start one daily tick ahead of the 30-day margin to absorb schedule alignment.
	renewalLead     = (30 + 1) * 24 * time.Hour
	deadlineReserve = 20 * time.Second
	returnReserve   = 2 * time.Second
	parallelPuts    = 32
)

type ObjectAPI interface {
	ListObjectVersions(context.Context, *s3.ListObjectVersionsInput, ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error)
	PutObjectRetention(context.Context, *s3.PutObjectRetentionInput, ...func(*s3.Options)) (*s3.PutObjectRetentionOutput, error)
	GetObjectRetention(context.Context, *s3.GetObjectRetentionInput, ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error)
}

type CheckpointStore interface {
	Acquire(context.Context, time.Time) (Checkpoint, string, error)
	Save(context.Context, Checkpoint, string) error
	Release(context.Context, string) error
}

type Worker struct {
	Objects            ObjectAPI
	Checkpoints        CheckpointStore
	ArchiveCheckpoints CheckpointStore
	Bucket, Owner      string
	Cutoff             time.Time
	Now                func() time.Time
}

func (w Worker) Run(ctx context.Context) error {
	work := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancelWork, cancelCheckpoint context.CancelFunc
		work, cancelWork = context.WithDeadline(ctx, deadline.Add(-deadlineReserve))
		defer cancelWork()
		ctx, cancelCheckpoint = context.WithDeadline(ctx, deadline.Add(-returnReserve))
		defer cancelCheckpoint()
	}
	if work.Err() != nil {
		return work.Err()
	}
	now := w.Now().UTC()
	if w.Cutoff.IsZero() || now.Before(w.Cutoff) {
		return errors.New("review retention cutoff is missing or in the future")
	}
	if w.ArchiveCheckpoints == nil {
		return w.run(ctx, work, now, historyScan, w.Checkpoints)
	}
	// Give both scans the full invocation budget. An error or a backlog in
	// either scan must still let the other make progress.
	var scans sync.WaitGroup
	var archiveErr error
	scans.Go(func() {
		if err := w.run(ctx, work, now, archiveScan, w.ArchiveCheckpoints); err != nil {
			archiveErr = fmt.Errorf("renew review archive: %w", err)
		}
	})
	historyErr := w.run(ctx, work, now, historyScan, w.Checkpoints)
	scans.Wait()
	return errors.Join(historyErr, archiveErr)
}

func (w Worker) run(ctx, work context.Context, now time.Time, scan retentionScan, store CheckpointStore) (runErr error) {
	cp, token, err := store.Acquire(ctx, now)
	if token != "" {
		defer func() {
			runErr = errors.Join(runErr, store.Release(ctx, token))
		}()
	}
	if err != nil {
		return err
	}
	if token == "" || (cp.CycleStarted.IsZero() && now.Before(cp.ProtectedUntil.Add(-renewalLead))) {
		return nil
	}
	// An abandoned date is no longer accepted by S3. Restart its scan with
	// a live date while preserving the overdue and failure information.
	if cp.CycleStarted.IsZero() || !now.Before(cp.CycleStarted.Add(retentionTerm)) {
		cp = Checkpoint{CycleStarted: now.Truncate(time.Second), LastCompleted: cp.LastCompleted, ProtectedUntil: cp.ProtectedUntil, Failures: cp.Failures}
		if err := store.Save(ctx, cp, token); err != nil {
			return err
		}
	}
	pages := 0
	for work.Err() == nil {
		next, count, err := w.page(work, cp, scan.prefixes)
		if err != nil {
			if work.Err() != nil && errors.Is(err, work.Err()) && pages > 0 {
				break
			}
			cp.Failures++
			return errors.Join(err, store.Save(ctx, cp, token))
		}
		if err := store.Save(ctx, next, token); err != nil {
			return err
		}
		pages++
		slog.InfoContext(ctx, "review_retention_page", "prefix", scan.prefixes[cp.Prefix], "versions_covered", count)
		cp = next
		if cp.CycleStarted.IsZero() {
			slog.InfoContext(ctx, "review_retention_complete", "checkpoint", scan.key, "completed_at", cp.LastCompleted)
			return nil
		}
	}
	slog.InfoContext(ctx, "review_retention_paused", "checkpoint", scan.key, "pages_completed", pages, "cycle_started", cp.CycleStarted)
	return nil
}

func (w Worker) page(ctx context.Context, cp Checkpoint, prefixes []string) (Checkpoint, int, error) {
	prefix := prefixes[cp.Prefix]
	input := &s3.ListObjectVersionsInput{
		Bucket: aws.String(w.Bucket), ExpectedBucketOwner: aws.String(w.Owner), Prefix: aws.String(prefix),
	}
	if cp.KeyMarker != "" {
		input.KeyMarker = aws.String(cp.KeyMarker)
	}
	if cp.VersionMarker != "" {
		input.VersionIdMarker = aws.String(cp.VersionMarker)
	}
	out, err := w.Objects.ListObjectVersions(ctx, input)
	if err != nil {
		return cp, 0, fmt.Errorf("list review versions under %s: %w", prefix, err)
	}
	if out == nil {
		return cp, 0, fmt.Errorf("empty version listing under %s", prefix)
	}
	next := cp
	if aws.ToBool(out.IsTruncated) {
		next.KeyMarker, next.VersionMarker = aws.ToString(out.NextKeyMarker), aws.ToString(out.NextVersionIdMarker)
		if !strings.HasPrefix(next.KeyMarker, prefix) || (next.KeyMarker == cp.KeyMarker && next.VersionMarker == cp.VersionMarker) {
			return cp, 0, fmt.Errorf("version listing under %s returned an invalid continuation", prefix)
		}
	} else {
		next.Prefix++
		next.KeyMarker, next.VersionMarker = "", ""
	}
	var due []types.ObjectVersion
	// Delete markers are returned separately. A version written during the
	// cycle already has a later default lock than the cycle can set.
	for _, v := range out.Versions {
		if !strings.HasPrefix(aws.ToString(v.Key), prefix) || v.LastModified == nil || v.LastModified.IsZero() {
			return cp, 0, fmt.Errorf("invalid object version under %s", prefix)
		}
		if v.LastModified.Before(w.Cutoff) || !v.LastModified.Before(cp.CycleStarted) {
			continue
		}
		if aws.ToString(v.VersionId) == "" {
			return cp, 0, fmt.Errorf("eligible object under %s is missing its version ID", prefix)
		}
		due = append(due, v)
	}
	group, requests := errgroup.WithContext(ctx)
	workers := min(parallelPuts, len(due))
	for i := range workers {
		group.Go(func() error {
			for j := i; j < len(due); j += workers {
				if err := requests.Err(); err != nil {
					return err
				}
				if err := w.renewVersion(requests, due[j], cp.CycleStarted.Add(retentionTerm)); err != nil {
					return fmt.Errorf("renew review version %s under %s: %w", aws.ToString(due[j].VersionId), prefix, err)
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return cp, 0, err
	}
	if next.Prefix == len(prefixes) {
		next = Checkpoint{LastCompleted: w.Now().UTC(), ProtectedUntil: cp.CycleStarted.Add(retentionTerm)}
	}
	return next, len(due), nil
}

func (w Worker) renewVersion(ctx context.Context, v types.ObjectVersion, until time.Time) error {
	_, err := w.Objects.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{
		Bucket: aws.String(w.Bucket), ExpectedBucketOwner: aws.String(w.Owner),
		Key: v.Key, VersionId: v.VersionId, ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
		Retention: &types.ObjectLockRetention{
			Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(until),
		},
	})
	var api smithy.APIError
	if !errors.As(err, &api) || (api.ErrorCode() != "AccessDenied" && api.ErrorCode() != "InvalidRequest") {
		return err
	}
	// S3 can reject a replay or a request that would shorten an existing lock.
	// Read only on rejection and accept only verified COMPLIANCE coverage.
	out, readErr := w.Objects.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{
		Bucket: aws.String(w.Bucket), ExpectedBucketOwner: aws.String(w.Owner),
		Key: v.Key, VersionId: v.VersionId,
	})
	if readErr != nil {
		return errors.Join(err, fmt.Errorf("verify existing review retention: %w", readErr))
	}
	if out != nil && out.Retention != nil && out.Retention.Mode == types.ObjectLockRetentionModeCompliance &&
		out.Retention.RetainUntilDate != nil && !out.Retention.RetainUntilDate.Before(until) {
		return nil
	}
	return err
}
