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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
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

// S3 is the production Store. It never retries PutObject, so a precondition
// failure cannot become an overwrite.
type S3 struct {
	Client Client
}

var putRetryer = aws.NopRetryer{}

// LoadDefault constructs an S3 store from the standard AWS configuration chain.
// A non-empty Region is required.
func LoadDefault(ctx context.Context) (*S3, string, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("AWS credentials or configuration are not available")
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return nil, "", fmt.Errorf("AWS Region is not configured")
	}
	return &S3{Client: s3.NewFromConfig(cfg)}, cfg.Region, nil
}

func (s *S3) HeadBucket(ctx context.Context, bucket string) error {
	if !ValidBucket(bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
	}
	if s == nil || s.Client == nil {
		return fmt.Errorf("S3 bucket %q is not accessible", bucket)
	}
	_, err := s.Client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return storageFailure("HeadBucket", bucket, err)
	}
	return nil
}

func (s *S3) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	if err := validatePut(bucket, key, size, sha256hex, contentType); err != nil {
		return err
	}
	if s == nil || s.Client == nil {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	raw, err := hex.DecodeString(sha256hex)
	if err != nil || len(raw) != sha256.Size {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	_, err = s.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:               aws.String(bucket),
		Key:                  aws.String(key),
		Body:                 body,
		ContentLength:        aws.Int64(size),
		ContentType:          aws.String(contentType),
		ChecksumSHA256:       aws.String(base64.StdEncoding.EncodeToString(raw)),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
		IfNoneMatch:          aws.String("*"),
	}, func(o *s3.Options) {
		o.Retryer = putRetryer
	})
	if err != nil {
		if ctx.Err() == nil && isPreconditionFailure(err) {
			return fmt.Errorf("S3 object %s already exists: %w", key, ErrAlreadyExists)
		}
		var apiErr smithy.APIError
		if ctx.Err() == nil && errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict" {
			return fmt.Errorf("S3 object %s: %w", key, ErrConditionalConflict)
		}
		return storageFailure("PutObject", key, err)
	}
	return nil
}

func (s *S3) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || size < 0 || !validSHA256Hex(sha256hex) {
		return fmt.Errorf("S3 download of %s failed", key)
	}
	if s == nil || s.Client == nil {
		return fmt.Errorf("S3 download of %s failed", key)
	}
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return storageFailure("GetObject", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(dest, hasher), io.LimitReader(out.Body, size+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return storageFailure("ReadObject", key, err)
	}
	if written != size || hex.EncodeToString(hasher.Sum(nil)) != sha256hex {
		return fmt.Errorf("S3 object %s failed checksum or size verification", key)
	}
	return nil
}

func (s *S3) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil || maxBytes < 1 {
		return 0, "", fmt.Errorf("S3 download of %s failed", key)
	}
	if s == nil || s.Client == nil {
		return 0, "", fmt.Errorf("S3 download of %s failed", key)
	}
	var buf bytes.Buffer
	var written int64
	err := retry.Do(ctx, "s3_read_exact", func() error {
		buf.Reset()
		out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return storageFailure("GetObject", key, err)
		}
		defer out.Body.Close()
		written, err = io.Copy(&buf, io.LimitReader(out.Body, maxBytes+1))
		if err != nil {
			return storageFailure("ReadObject", key, err)
		}
		return nil
	}, func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.Operation == "ReadObject" && transientStorageFailure(err)
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", err
	}
	if written > maxBytes {
		return 0, "", fmt.Errorf("S3 object %s exceeded the download limit", key)
	}
	if _, err := dest.Write(buf.Bytes()); err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", fmt.Errorf("S3 download of %s failed", key)
	}
	sum := sha256.Sum256(buf.Bytes())
	return written, hex.EncodeToString(sum[:]), nil
}

// ExactObjectExists uses the bucket-level ListBucket permission to distinguish
// an absent exact key from a denied GetObject. Prefix matches are never treated
// as the requested canonical object.
func (s *S3) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if !ValidBucket(bucket) || validObjectKey(key) != nil {
		return false, fmt.Errorf("S3 existence check of %s failed", key)
	}
	if s == nil {
		return false, fmt.Errorf("S3 existence check of %s failed", key)
	}
	client, ok := s.Client.(listClient)
	if !ok {
		return false, fmt.Errorf("S3 existence check of %s failed", key)
	}
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		Prefix:  aws.String(key),
		MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return false, storageFailure("ListObjectsV2", key, err)
	}
	if out == nil {
		return false, fmt.Errorf("S3 existence check of %s returned an invalid response", key)
	}
	return len(out.Contents) == 1 && aws.ToString(out.Contents[0].Key) == key, nil
}

func validatePut(bucket, key string, size int64, sha256hex, contentType string) error {
	if !ValidBucket(bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
	}
	if err := validObjectKey(key); err != nil {
		return err
	}
	if size < 0 || !validSHA256Hex(sha256hex) || strings.TrimSpace(contentType) == "" {
		return fmt.Errorf("S3 upload of %s failed", key)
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
