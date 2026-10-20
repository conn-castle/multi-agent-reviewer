package browserinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type cacheObjects interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(context.Context, *s3.UploadPartInput, ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// Release archives can exceed S3's single-PUT bound. Sequential, seekable parts
// keep memory bounded and let the SDK calculate each SHA-256 transport checksum.
// The cache record is published only after every object is confirmed uploaded.
func cacheArchive(ctx context.Context, storage cacheObjects, bucket, key, account string, file *os.File) (result error) {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size <= 0 || size > maxBundleBytes {
		return fmt.Errorf("verified cache archive exceeds its size bound")
	}
	const partBytes int64 = 64 << 20
	if size <= partBytes {
		_, err = storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), Body: file})
		return err
	}
	created, err := storage.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), ChecksumAlgorithm: types.ChecksumAlgorithmSha256})
	if err != nil {
		return fmt.Errorf("cache multipart creation unconfirmed (%T)", err)
	}
	if created == nil || aws.ToString(created.UploadId) == "" {
		return fmt.Errorf("cache multipart identity was not confirmed")
	}
	complete := false
	defer func() {
		if !complete {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer cancel()
			_, e := storage.AbortMultipartUpload(cleanup, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), UploadId: created.UploadId})
			if e != nil {
				result = errors.Join(result, fmt.Errorf("partial cache upload cleanup failed (%T); inspect incomplete multipart uploads in the retained control bucket", e))
			}
		}
	}()
	parts := []types.CompletedPart{}
	for offset := int64(0); offset < size; offset += partBytes {
		number := int32(len(parts) + 1)
		length := min(partBytes, size-offset)
		uploaded, e := storage.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), UploadId: created.UploadId, PartNumber: aws.Int32(number), ContentLength: aws.Int64(length), Body: io.NewSectionReader(file, offset, length), ChecksumAlgorithm: types.ChecksumAlgorithmSha256})
		if e != nil {
			return fmt.Errorf("cache archive part upload failed (%T)", e)
		}
		if uploaded == nil || aws.ToString(uploaded.ETag) == "" || aws.ToString(uploaded.ChecksumSHA256) == "" {
			return fmt.Errorf("cache archive part receipt is invalid")
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(number), ETag: uploaded.ETag, ChecksumSHA256: uploaded.ChecksumSHA256})
	}
	finished, err := storage.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), UploadId: created.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		return fmt.Errorf("cache archive completion unconfirmed (%T)", err)
	}
	if finished == nil || aws.ToString(finished.ETag) == "" {
		return fmt.Errorf("cache archive completion receipt is invalid")
	}
	complete = true
	return nil
}
