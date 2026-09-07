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
)

// Client is the narrow AWS SDK v2 surface used by the store.
type Client interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("S3 bucket %q is not accessible", bucket)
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isPreconditionFailure(err) {
			return fmt.Errorf("S3 object %s already exists: %w", key, ErrAlreadyExists)
		}
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict" {
			return fmt.Errorf("S3 object %s: %w", key, ErrConditionalConflict)
		}
		return fmt.Errorf("S3 upload of %s failed", key)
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("S3 object %s is missing or unreadable", key)
	}
	defer func() { _ = out.Body.Close() }()
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(dest, hasher), io.LimitReader(out.Body, size+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("S3 download of %s failed", key)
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
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", fmt.Errorf("S3 object %s is missing or unreadable", key)
	}
	defer func() { _ = out.Body.Close() }()
	var buf bytes.Buffer
	written, err := io.Copy(&buf, io.LimitReader(out.Body, maxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", fmt.Errorf("S3 download of %s failed", key)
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
