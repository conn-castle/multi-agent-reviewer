package artifacts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

// PutVerified is for immutable artifacts whose intended bytes are already
// known, NOT ownership/claim writes. PutImmutable retains its conflict semantics.
// Each attempt is conditional; recovery reads and hashes the existing object.
func PutVerified(ctx context.Context, store Store, bucket, key string, body io.ReadSeeker, size int64, sum, contentType string) error {
	start, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("artifact %s cannot be replayed", key)
	}
	return retry.Do(ctx, "s3_upload", func() error {
		if _, err := body.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("artifact %s cannot be replayed", key)
		}
		err := store.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, ErrAlreadyExists) && !transientStorageFailure(err) {
			return err
		}
		readErr := store.GetVerified(ctx, bucket, key, io.Discard, size, sum)
		if readErr == nil {
			slog.InfoContext(ctx, "artifact_upload_reconciled", "key", key, "size_bytes", size, "sha256", sum)
			return nil
		}
		if IsNotFound(readErr) {
			return err
		}
		return fmt.Errorf("artifact %s upload could not be reconciled: %w", key, readErr)
	}, transientStorageFailure)
}

func transientStorageFailure(err error) bool {
	if errors.Is(err, ErrConditionalConflict) {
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
		return fmt.Errorf("artifact %s destination cannot be replayed", key)
	}
	return retry.Do(ctx, "s3_download", func() error {
		if _, err := dest.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("artifact %s destination cannot be replayed", key)
		}
		if err := dest.Truncate(start); err != nil {
			return fmt.Errorf("artifact %s destination cannot be truncated", key)
		}
		return store.GetVerified(ctx, bucket, key, dest, size, sum)
	}, func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.Operation == "ReadObject" && transientStorageFailure(err)
	})
}
