package browserinstall

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type cacheUploadBoundary struct {
	t              *testing.T
	count, aborted int
	total          int64
	complete       bool
	failure        string
}

func (f *cacheUploadBoundary) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.t.Fatal("large archive used single PUT")
	return nil, nil
}
func (f *cacheUploadBoundary) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	if aws.ToString(in.ExpectedBucketOwner) != "123456789012" || aws.ToString(in.Bucket) != "control-cache" || aws.ToString(in.Key) != "pinned/archive" || string(in.ChecksumAlgorithm) != "SHA256" {
		f.t.Fatal("multipart upload escaped pinned storage")
	}
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("synthetic-upload")}, nil
}
func (f *cacheUploadBoundary) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	f.count++
	length := aws.ToInt64(in.ContentLength)
	if aws.ToInt32(in.PartNumber) != int32(f.count) || length <= 0 || length > 64<<20 || aws.ToString(in.UploadId) != "synthetic-upload" || aws.ToString(in.ExpectedBucketOwner) != "123456789012" {
		f.t.Fatal("invalid bounded part request")
	}
	section, ok := in.Body.(*io.SectionReader)
	if !ok || section.Size() != length {
		f.t.Fatal("part body was not a bounded file section")
	}
	var first [1]byte
	if _, err := section.ReadAt(first[:], 0); err != nil || first[0] != byte(f.count) {
		f.t.Fatal("part did not preserve the archive byte range")
	}
	f.total += length
	if f.failure == "part" && f.count == 2 {
		return nil, fmt.Errorf("synthetic service failure")
	}
	return &s3.UploadPartOutput{ETag: aws.String(fmt.Sprint(f.count)), ChecksumSHA256: aws.String("synthetic-checksum")}, nil
}
func (f *cacheUploadBoundary) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.complete = true
	if len(in.MultipartUpload.Parts) != f.count {
		f.t.Fatal("missing part receipt")
	}
	for i, p := range in.MultipartUpload.Parts {
		if aws.ToInt32(p.PartNumber) != int32(i+1) || aws.ToString(p.ChecksumSHA256) != "synthetic-checksum" {
			f.t.Fatal("completion lost checksum/order")
		}
	}
	if f.failure == "complete" {
		return nil, fmt.Errorf("synthetic lost completion")
	}
	return &s3.CompleteMultipartUploadOutput{ETag: aws.String("verified")}, nil
}
func (f *cacheUploadBoundary) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.aborted++
	if aws.ToString(in.UploadId) != "synthetic-upload" || aws.ToString(in.Key) != "pinned/archive" {
		f.t.Fatal("aborted unrelated upload")
	}
	return &s3.AbortMultipartUploadOutput{}, nil
}
func TestLargeVerifiedArchiveUsesBoundedMultipartAndAbortsOnlyItsFailedUpload(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "large-archive"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const size int64 = 5<<30 + 1
	if err = file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for offset, part := int64(0), byte(1); offset < size; offset, part = offset+(64<<20), part+1 {
		if _, err = file.WriteAt([]byte{part}, offset); err != nil {
			t.Fatal(err)
		}
	}
	for _, failure := range []string{"", "part", "complete"} {
		t.Run(failure, func(t *testing.T) {
			boundary := &cacheUploadBoundary{t: t, failure: failure}
			err := cacheArchive(context.Background(), boundary, "control-cache", "pinned/archive", "123456789012", file)
			if failure == "" {
				if err != nil || boundary.total != size || !boundary.complete || boundary.aborted != 0 {
					t.Fatalf("large archive failed: %+v %v", boundary, err)
				}
			} else if err == nil || boundary.aborted != 1 {
				t.Fatalf("failed upload not aborted exactly once: %+v %v", boundary, err)
			}
		})
	}
}

// Exercise the real SDK checksum and multipart HTTP protocol against the same
// disposable loopback service used by repository qualification, never AWS.
func TestCacheArchiveMultipartHTTPRoundTrip(t *testing.T) {
	endpoint := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("requires disposable loopback S3 service")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("cache qualification requires loopback storage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client := s3.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "synthetic", SecretAccessKey: "synthetic"}, nil
	}), HTTPClient: &http.Client{Timeout: 30 * time.Second}}, func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint); o.UsePathStyle = true })
	bucket := fmt.Sprintf("mar-install-cache-%d", time.Now().UnixNano())
	if _, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, err := client.DeleteObject(cleanup, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("verified-archive")}); err != nil {
			t.Error(err)
		}
		if _, err := client.DeleteBucket(cleanup, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
			t.Error(err)
		}
	}()
	file, err := os.Create(filepath.Join(t.TempDir(), "archive"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err = file.Truncate(65 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteAt([]byte("first-part"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteAt([]byte("last-part"), 64<<20); err != nil {
		t.Fatal(err)
	}
	if err = cacheArchive(ctx, client, bucket, "verified-archive", "000000000000", file); err != nil {
		t.Fatal(err)
	}
	got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("verified-archive")})
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	actual := sha256.New()
	n, err := io.Copy(actual, got.Body)
	if err != nil || n != 65<<20 {
		t.Fatalf("cached archive transfer failed: %d %v", n, err)
	}
	expected := sha256.New()
	if _, err = io.Copy(expected, io.NewSectionReader(file, 0, 65<<20)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", actual.Sum(nil)) != fmt.Sprintf("%x", expected.Sum(nil)) {
		t.Fatal("multipart cache changed archive content")
	}
}
