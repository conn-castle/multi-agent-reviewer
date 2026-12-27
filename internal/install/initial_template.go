package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"io"
)

type initialTemplateCache interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// The lifecycle template exceeds CFN's inline-body limit. Its immutable initial
// template belongs in the already approved setup cache, outside live artifacts.
func retainInitialTemplate(ctx context.Context, cache initialTemplateCache, bucket, account, region, release string, raw []byte) (string, error) {
	if bucket == "" || len(raw) == 0 {
		return "", fail("lifecycle_template_cache_missing", "the S3 bucket for setup templates is not configured", nil)
	}
	hash := sha256.Sum256(raw)
	key := "lifecycle/" + release + "/template.json"
	_, e := cache.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(account), Key: aws.String(key), Body: bytes.NewReader(raw), IfNoneMatch: aws.String("*"), ContentType: aws.String("application/json"), Metadata: map[string]string{"sha256": fmt.Sprintf("%x", hash)}})
	if e != nil {
		out, read := cache.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(account), Key: aws.String(key)})
		if read != nil || out == nil || out.Body == nil {
			return "", fail("lifecycle_template_cache_unconfirmed", "MAR could not confirm that the update template was saved to S3; retry setup", e)
		}
		got, read := io.ReadAll(io.LimitReader(out.Body, int64(len(raw))+1))
		out.Body.Close()
		if read != nil || !bytes.Equal(got, raw) {
			return "", fail("lifecycle_template_cache_conflict", "the update template saved in S3 does not match this MAR release; keep the saved setup records and check the original installation", read)
		}
	}
	return fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", bucket, region, key), nil
}
