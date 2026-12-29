package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// Client is the narrow AWS SDK v2 surface used by the store.
type Client interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// ListClient is the optional Client extension that ExactObjectExists requires.
// It is separate so existence checks do not widen the SDK surface required by
// unrelated callers.
type ListClient interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// S3 is the production Store. PutImmutable makes one conditional request;
// replay-safe callers can opt into PutImmutableWithRetry or PutVerified.
type S3 struct {
	Client Client
}

// LoadDefault constructs an S3 store from the standard AWS configuration chain.
// A non-empty Region is required.
func LoadDefault(ctx context.Context) (*S3, string, error) {
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return nil, "", failure.Wrap("AWS credentials or configuration are not available", err)
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return nil, "", failure.New("AWS Region is not configured")
	}
	return &S3{Client: s3.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE")))}, cfg.Region, nil
}

func (s *S3) HeadBucket(ctx context.Context, bucket string) error {
	if !ValidBucket(bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if s == nil || s.Client == nil {
		return failure.New(fmt.Sprintf("S3 bucket %q is not accessible", bucket))
	}
	ctx, observe := observeS3(ctx)
	_, err := s.Client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}, observe)
	if err != nil {
		return storageFailure(ctx, "HeadBucket", bucket, err)
	}
	return nil
}

func (s *S3) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	return s.putImmutable(ctx, bucket, key, body, size, sha256hex, contentType, nil)
}

// PutImmutableWithRetry uses the S3 client's retry policy and also retries
// conditional conflicts, all within ctx. The caller must be able to reconcile
// ErrAlreadyExists because an earlier attempt may have created the object.
// When ctx ends the retries, the failure keeps the last S3 response.
func (s *S3) PutImmutableWithRetry(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64, sha256hex, contentType string) error {
	return s.putImmutable(ctx, bucket, key, body, size, sha256hex, contentType, &lastResponse{})
}

// lastResponse runs below the SDK retry loop and keeps the last attempt
// failure that carried an S3 response. When ctx ends during the backoff or a
// later attempt, the SDK returns only the cancellation.
type lastResponse struct{ err error }

func (l *lastResponse) configure(o *s3.Options) {
	o.Retryer = retry.AddWithErrorCodes(o.Retryer, "ConditionalRequestConflict")
	o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
		return stack.Finalize.Insert(l, "Retry", middleware.After)
	})
}

func (*lastResponse) ID() string { return "MARLastResponse" }

func (l *lastResponse) HandleFinalize(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
	out, metadata, err := next.HandleFinalize(ctx, in)
	if hasResponse(err) {
		l.err = err
	}
	return out, metadata, err
}

// hasResponse reports a real HTTP status. The SDK reports a request that got
// no response with status 0.
func hasResponse(err error) bool {
	var response interface{ HTTPStatusCode() int }
	return errors.As(err, &response) && response.HTTPStatusCode() >= 100 && response.HTTPStatusCode() <= 599
}

// putImmutable makes one conditional request, or uses the client's retry
// policy when last is set.
func (s *S3) putImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string, last *lastResponse) error {
	if err := validatePut(bucket, key, size, sha256hex, contentType); err != nil {
		return err
	}
	if s == nil || s.Client == nil {
		return failure.New(fmt.Sprintf("S3 upload of %s failed", key))
	}
	raw, err := hex.DecodeString(sha256hex)
	if err != nil || len(raw) != sha256.Size {
		return failure.New(fmt.Sprintf("S3 upload of %s failed", key))
	}
	configure := func(o *s3.Options) { o.Retryer = aws.NopRetryer{} }
	if last != nil {
		configure = last.configure
	}
	ctx, observe := observeS3(ctx)
	input := &s3.PutObjectInput{
		Bucket:               aws.String(bucket),
		Key:                  aws.String(key),
		Body:                 body,
		ContentLength:        aws.Int64(size),
		ContentType:          aws.String(contentType),
		ChecksumAlgorithm:    types.ChecksumAlgorithmSha256,
		ChecksumSHA256:       aws.String(base64.StdEncoding.EncodeToString(raw)),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
		IfNoneMatch:          aws.String("*"),
	}
	_, err = s.Client.PutObject(ctx, input, observe, configure)
	if err != nil {
		if ctx.Err() == nil && isPreconditionFailure(err) {
			return failure.Wrap(fmt.Sprintf("S3 object %s already exists", key), ErrAlreadyExists)
		}
		if last != nil && last.err != nil && ctx.Err() != nil && !hasResponse(err) {
			err = errors.Join(&smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: last.err}, err)
		}
		var apiErr smithy.APIError
		if ctx.Err() == nil && errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict" {
			// A normal race outcome, so not logged here; it keeps its service
			// metadata so callers can classify and diagnose the retryable 409.
			conflict := newServiceFailure("S3", "PutObject", key, fmt.Errorf("%w: %w", ErrConditionalConflict, err))
			conflict.summary = transportSummary(ctx)
			return conflict
		}
		return storageFailure(ctx, "PutObject", key, err)
	}
	return nil
}

// PutObject overwrites the license status, the only mutable artifact.
func (s *S3) PutObject(ctx context.Context, bucket, key string, body []byte, contentType string) error {
	size, sum := HashBytes(body)
	if err := validatePut(bucket, key, size, sum, contentType); err != nil {
		return err
	}
	runID := strings.TrimSuffix(strings.TrimPrefix(key, RunPrefix("")), "/"+LicenseStatusPath)
	if want, err := RunKey(runID, LicenseStatusPath); err != nil || key != want {
		return failure.New(fmt.Sprintf("S3 object %s is immutable", key))
	}
	if s == nil || s.Client == nil {
		return failure.New(fmt.Sprintf("S3 upload of %s failed", key))
	}
	_, err := s.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:               aws.String(bucket),
		Key:                  aws.String(key),
		Body:                 bytes.NewReader(body),
		ContentLength:        aws.Int64(size),
		ContentType:          aws.String(contentType),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
	})
	if err != nil {
		return ServiceFailure(ctx, "S3", "PutObject", key, err)
	}
	return nil
}

func (s *S3) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || size < 0 || !validSHA256Hex(sha256hex) {
		return failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	if s == nil || s.Client == nil {
		return failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	ctx, observe := observeS3(ctx)
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}, observe)
	if err != nil {
		return storageFailure(ctx, "GetObject", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(dest, hasher), io.LimitReader(out.Body, size+1))
	if err != nil {
		if ctx.Err() != nil {
			return contextFailure(ctx, "ReadObject", key, err)
		}
		return storageFailure(ctx, "ReadObject", key, err)
	}
	if written != size || hex.EncodeToString(hasher.Sum(nil)) != sha256hex {
		// The key passed validObjectKey and is MAR-constructed, so the
		// message is MAR-authored.
		return failure.Wrap(fmt.Sprintf("S3 object %s failed checksum or size verification", key), ErrIntegrity)
	}
	return nil
}

// OpenObject opens a streaming download. The caller closes the body, which may
// be closed early when the caller only needs a bounded prefix of the object.
func (s *S3) OpenObject(ctx context.Context, bucket, key string, maxBytes int64) (io.ReadCloser, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || maxBytes < 1 || s == nil || s.Client == nil {
		return nil, failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	ctx, observe := observeS3(ctx)
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, observe)
	if err != nil {
		return nil, storageFailure(ctx, "GetObject", key, err)
	}
	if out.ContentLength == nil || *out.ContentLength < 0 {
		_ = out.Body.Close()
		return nil, failure.New(fmt.Sprintf("S3 object %s has no valid content length", key))
	}
	if *out.ContentLength > maxBytes {
		_ = out.Body.Close()
		return nil, failure.Wrap(fmt.Sprintf("S3 object %s exceeded the download limit", key), ErrSizeLimit)
	}
	return out.Body, nil
}

func (s *S3) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	var buf bytes.Buffer
	size, sum, err := s.ReadExact(ctx, bucket, key, maxBytes, func(body io.Reader) {
		buf.Reset()
		_, _ = buf.ReadFrom(body)
	})
	if err != nil {
		return 0, "", err
	}
	if _, err := dest.Write(buf.Bytes()); err != nil {
		if ctx.Err() != nil {
			return 0, "", contextFailure(ctx, "GetObject", key, nil)
		}
		return 0, "", failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	return size, sum, nil
}

func (s *S3) ReadExact(ctx context.Context, bucket, key string, maxBytes int64, consume func(io.Reader)) (int64, string, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || maxBytes < 1 || s == nil || s.Client == nil {
		return 0, "", failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	var size int64
	digest := sha256.New()
	err := retried(ctx, "s3_read_exact", key, func(ctx context.Context) error {
		digest.Reset()
		ctx, observe := observeS3(ctx)
		out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, observe)
		if err != nil {
			return storageFailure(ctx, "GetObject", key, err)
		}
		defer out.Body.Close()
		limit := &io.LimitedReader{R: out.Body, N: maxBytes + 1}
		body := &exactBody{Reader: io.TeeReader(limit, digest)}
		consume(body)
		_, err = io.Copy(io.Discard, body)
		if err != nil {
			return storageFailure(ctx, "ReadObject", key, err)
		}
		size = maxBytes + 1 - limit.N
		return nil
	}, retryReadObject)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", contextFailure(ctx, "GetObject", key, err)
		}
		return 0, "", err
	}
	if size > maxBytes {
		return 0, "", failure.Wrap(fmt.Sprintf("S3 object %s exceeded the download limit", key), ErrSizeLimit)
	}
	return size, hex.EncodeToString(digest.Sum(nil)), nil
}

func retryReadObject(err error) bool {
	d, ok := ServiceDetails(err)
	return ok && d.Operation == "ReadObject" && transientStorageFailure(err)
}

// Keep read failures observable even when the consumer stopped on the error.
type exactBody struct {
	io.Reader
	err error
}

func (b *exactBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.Reader.Read(p)
	b.err = err
	return n, err
}

// ExactObjectExists uses the bucket-level ListBucket permission to distinguish
// an absent exact key from a denied GetObject. Prefix matches are never treated
// as the requested canonical object.
func (s *S3) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil {
		return false, failure.New(fmt.Sprintf("S3 existence check of %s failed", key))
	}
	if s == nil {
		return false, failure.New(fmt.Sprintf("S3 existence check of %s failed", key))
	}
	client, ok := s.Client.(ListClient)
	if !ok {
		return false, failure.New(fmt.Sprintf("S3 existence check of %s failed", key))
	}
	ctx, observe := observeS3(ctx)
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		Prefix:  aws.String(key),
		MaxKeys: aws.Int32(1),
	}, observe)
	if err != nil {
		return false, storageFailure(ctx, "ListObjectsV2", key, err)
	}
	if out == nil {
		return false, failure.New(fmt.Sprintf("S3 existence check of %s returned an invalid response", key))
	}
	return len(out.Contents) == 1 && aws.ToString(out.Contents[0].Key) == key, nil
}

func validatePut(bucket, key string, size int64, sha256hex, contentType string) error {
	if !ValidBucket(bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if err := validObjectKey(key); err != nil {
		return err
	}
	if size < 0 || !validSHA256Hex(sha256hex) || strings.TrimSpace(contentType) == "" {
		return failure.New(fmt.Sprintf("S3 upload of %s failed", key))
	}
	return nil
}

func isPreconditionFailure(err error) bool {
	if err == nil {
		return false
	}
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "PreconditionFailed" {
		return true
	}
	return false
}

// HashBytes returns size and lowercase SHA-256 for a complete object.
func HashBytes(body []byte) (int64, string) {
	sum := sha256.Sum256(body)
	return int64(len(body)), hex.EncodeToString(sum[:])
}

// ReadObjectPrefix lets a parser stop before the rest of an immutable object.
// The full-object checksum furnished by S3 identifies the commit without
// reading through its payload. Full readers verify the actual bytes.
// The parser may run again after a body read failure and must replace its state.
func (s *S3) ReadObjectPrefix(ctx context.Context, bucket, key string, maxBytes int64, read func(io.Reader) error) (int64, string, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || maxBytes < 1 || s == nil || s.Client == nil {
		return 0, "", failure.New("invalid S3 prefix read")
	}
	var size int64
	var sum string
	err := retried(ctx, "s3_read_prefix", key, func(ctx context.Context) error {
		ctx, observe := observeS3(ctx)
		out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(bucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled,
		}, observe)
		if err != nil {
			return storageFailure(ctx, "GetObject", key, err)
		}
		defer out.Body.Close()
		size = aws.ToInt64(out.ContentLength)
		if size < 1 || size > maxBytes {
			return failure.Wrap("S3 result size is invalid", ErrSizeLimit)
		}
		digest, err := base64.StdEncoding.DecodeString(aws.ToString(out.ChecksumSHA256))
		if err != nil || len(digest) != sha256.Size {
			return failure.Wrap("S3 result checksum is missing or invalid", ErrIntegrity)
		}
		sum = hex.EncodeToString(digest)
		body := &exactBody{Reader: out.Body}
		err = read(body)
		if body.err != nil && body.err != io.EOF {
			return storageFailure(ctx, "ReadObject", key, body.err)
		}
		return err
	}, retryReadObject)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", contextFailure(ctx, "GetObject", key, err)
		}
		return 0, "", err
	}
	return size, sum, nil
}
