package artifacts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// PutVerified is for immutable artifacts whose intended bytes are already
// known, NOT ownership/claim writes. PutImmutable retains its conflict semantics.
// Each attempt is conditional; recovery reads and hashes the existing object.
// Every failure it authors names the key and keeps the cause (service metadata,
// ErrIntegrity for different bytes) reachable through errors.Is/As.
func PutVerified(ctx context.Context, store Store, bucket, key string, body io.ReadSeeker, size int64, sum, contentType string) error {
	return putVerified(ctx, store, bucket, key, body, size, sum, contentType, 0)
}

// PutVerifiedWithAttemptTimeout is PutVerified with a separate deadline for each
// write and reconciliation. ctx bounds the entire operation, including retries.
// It is for small timing records, not ownership writes or large artifacts.
func PutVerifiedWithAttemptTimeout(ctx context.Context, store Store, bucket, key string, body io.ReadSeeker, size int64, sum, contentType string, attemptTimeout time.Duration) error {
	if attemptTimeout <= 0 {
		return failure.New("artifact upload attempt timeout must be positive")
	}
	return putVerified(ctx, store, bucket, key, body, size, sum, contentType, attemptTimeout)
}

var errAttemptDeadline = errors.New("S3 upload or reconciliation attempt deadline exceeded")

// An expired child deadline is retryable only while the caller's budget lives.
// Keep the original error (including service metadata) and never turn a denial
// or integrity error into a timeout just because the clock expired afterward.
func boundedUploadOperation(ctx context.Context, limit time.Duration, run func(context.Context) error) error {
	if limit == 0 {
		return run(ctx)
	}
	attemptCtx, cancel := context.WithTimeoutCause(ctx, limit, errAttemptDeadline)
	defer cancel()
	err := run(attemptCtx)
	if err != nil && ctx.Err() == nil && context.Cause(attemptCtx) == errAttemptDeadline && errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(err, errAttemptDeadline)
	}
	return err
}

func putVerified(ctx context.Context, store Store, bucket, key string, body io.ReadSeeker, size int64, sum, contentType string, attemptTimeout time.Duration) error {
	start, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return failure.New(fmt.Sprintf("artifact %s cannot be replayed", key))
	}
	unreconciled := fmt.Sprintf("artifact %s upload could not be reconciled", key)
	attempt := 0
	return retried(ctx, "s3_upload", key, func(ctx context.Context) (retErr error) {
		// retry logs Error(), so retain only authored text even for alternate stores
		// and joined timeout causes. The original error remains inspectable.
		defer func() {
			if retErr == nil {
				return
			}
			message := failure.Message(retErr)
			if message == "" {
				message, _ = ServiceMessage(retErr)
			}
			if message == "" {
				message = unreconciled
			}
			retErr = failure.Wrap(message, retErr)
		}()
		attempt++
		ctx = context.WithValue(ctx, uploadAttemptKey{}, attempt)
		if _, err := body.Seek(start, io.SeekStart); err != nil {
			return failure.New(fmt.Sprintf("artifact %s cannot be replayed", key))
		}
		err := boundedUploadOperation(ctx, attemptTimeout, func(writeCtx context.Context) error {
			return store.PutImmutable(writeCtx, bucket, key, body, size, sum, contentType)
		})
		if err == nil {
			return nil
		}
		recoverable := errors.Is(err, ErrAlreadyExists) || transientStorageFailure(err)
		if ctx.Err() != nil {
			// The caller's budget, not the service, ended a recoverable upload.
			// Keep the service diagnosis while deadline classification still works.
			if recoverable && !errors.Is(err, ctx.Err()) {
				cause := context.Cause(ctx)
				if cause == ctx.Err() {
					cause = nil
				}
				err = errors.Join(err, ctx.Err(), cause)
			}
			return err
		}
		if !recoverable {
			return err
		}
		return boundedUploadOperation(ctx, attemptTimeout, func(ctx context.Context) error {
			if !errors.Is(err, ErrAlreadyExists) {
				// The upload's outcome is unknown. Probe before reading: under a
				// prefix-conditioned ListBucket grant a read of an absent key is a
				// 403, which would log an ERROR during normal recovery.
				found, probed, probeErr := ProbeExists(ctx, store, bucket, key)
				if probeErr != nil {
					return failure.Wrap(unreconciled, probeErr)
				}
				if probed && !found {
					return err
				}
			}
			readErr := store.GetVerified(ctx, bucket, key, io.Discard, size, sum)
			if readErr == nil {
				slog.DebugContext(ctx, "artifact_upload_reconciled", "key", key, "size_bytes", size, "sha256", sum)
				return nil
			}
			absent, probeErr := Absent(ctx, store, bucket, key, readErr)
			if probeErr != nil {
				return failure.Wrap(unreconciled, probeErr)
			}
			if absent {
				return err
			}
			return failure.Wrap(unreconciled, readErr)
		})
	}, transientStorageFailure)
}

func transientStorageFailure(err error) bool {
	if errors.Is(err, errAttemptDeadline) || errors.Is(err, ErrConditionalConflict) {
		return true
	}
	// An SDK request has already spent its retry allowance. Do not multiply it.
	var exhausted *awsretry.MaxAttemptsError
	if errors.As(err, &exhausted) {
		return false
	}
	return awsretry.NewStandard().IsErrorRetryable(err) || errors.Is(err, io.ErrUnexpectedEOF)
}

// ReadVerified retries interrupted response bodies into a rewindable destination.
// The caller owns the fresh file and must discard it on final failure. SDK-level
// request retries remain with the SDK; bad hashes and local writes are permanent.
func ReadVerified(ctx context.Context, store Store, bucket, key string, dest interface {
	io.WriteSeeker
	Truncate(int64) error
}, size int64, sum string) error {
	start, err := dest.Seek(0, io.SeekCurrent)
	if err != nil {
		return failure.New(fmt.Sprintf("artifact %s destination cannot be replayed", key))
	}
	return retried(ctx, "s3_download", key, func(ctx context.Context) error {
		if _, err := dest.Seek(start, io.SeekStart); err != nil {
			return failure.New(fmt.Sprintf("artifact %s destination cannot be replayed", key))
		}
		if err := dest.Truncate(start); err != nil {
			return failure.New(fmt.Sprintf("artifact %s destination cannot be truncated", key))
		}
		return store.GetVerified(ctx, bucket, key, dest, size, sum)
	}, func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.Operation == "ReadObject" && transientStorageFailure(err)
	})
}
