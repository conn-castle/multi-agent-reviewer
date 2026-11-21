package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// Client is the narrow AWS SDK v2 surface used by the store.
type Client interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// listClient is kept separate from Client so exact existence checks do not
// widen the Store contract or the SDK surface required by unrelated callers.
type listClient interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// S3 is the production Store. PutImmutable makes one conditional request;
// replay-safe callers can opt into verified recovery with PutVerified.
type S3 struct {
	Client Client
}

var putRetryer = aws.NopRetryer{}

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
	ctx, observe := observeS3(ctx)
	_, err = s.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:               aws.String(bucket),
		Key:                  aws.String(key),
		Body:                 body,
		ContentLength:        aws.Int64(size),
		ContentType:          aws.String(contentType),
		ChecksumSHA256:       aws.String(base64.StdEncoding.EncodeToString(raw)),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
		IfNoneMatch:          aws.String("*"),
	}, observe, func(o *s3.Options) {
		o.Retryer = putRetryer
	})
	if err != nil {
		if ctx.Err() == nil && isPreconditionFailure(err) {
			return failure.Wrap(fmt.Sprintf("S3 object %s already exists", key), ErrAlreadyExists)
		}
		var apiErr smithy.APIError
		if ctx.Err() == nil && errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict" {
			// A normal race outcome, so not logged here; it keeps its service
			// metadata so callers can classify and diagnose the retryable 409.
			return newServiceFailure("S3", "PutObject", key, fmt.Errorf("%w: %w", ErrConditionalConflict, err))
		}
		return storageFailure(ctx, "PutObject", key, err)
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

func (s *S3) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || maxBytes < 1 {
		return 0, "", failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	if s == nil || s.Client == nil {
		return 0, "", failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	var buf bytes.Buffer
	var written int64
	err := retried(ctx, "s3_read_exact", key, func(ctx context.Context) error {
		buf.Reset()
		ctx, observe := observeS3(ctx)
		out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, observe)
		if err != nil {
			return storageFailure(ctx, "GetObject", key, err)
		}
		defer out.Body.Close()
		written, err = io.Copy(&buf, io.LimitReader(out.Body, maxBytes+1))
		if err != nil {
			return storageFailure(ctx, "ReadObject", key, err)
		}
		return nil
	}, func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.Operation == "ReadObject" && transientStorageFailure(err)
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", contextFailure(ctx, "GetObject", key, err)
		}
		return 0, "", err
	}
	if written > maxBytes {
		return 0, "", failure.Wrap(fmt.Sprintf("S3 object %s exceeded the download limit", key), ErrSizeLimit)
	}
	if _, err := dest.Write(buf.Bytes()); err != nil {
		if ctx.Err() != nil {
			return 0, "", contextFailure(ctx, "GetObject", key, nil)
		}
		return 0, "", failure.New(fmt.Sprintf("S3 download of %s failed", key))
	}
	sum := sha256.Sum256(buf.Bytes())
	return written, hex.EncodeToString(sum[:]), nil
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
	client, ok := s.Client.(listClient)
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
