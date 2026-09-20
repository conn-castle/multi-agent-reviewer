package artifacts

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type loseUploadResponse struct{ calls atomic.Int32 }

func (t *loseUploadResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && req.Method == "PUT" && req.URL.Query().Get("x-id") == "PutObject" && t.calls.Add(1) == 1 {
		if res.StatusCode/100 != 2 {
			return res, nil
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return nil, fmt.Errorf("response interrupted: %w", io.ErrUnexpectedEOF)
	}
	return res, err
}

// Real loopback S3 + real SDK. Fault only the transport response AFTER S3 has
// accepted the conditional upload; successful recovery must read back its bytes.
func TestLocalS3LostUploadResponse(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("service qualification test")
	}
	endpoint := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		t.Fatal("loopback S3 required")
	}
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "mar-upload-recovery-" + id
	transport := &loseUploadResponse{}
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), HTTPClient: &http.Client{Transport: transport}})
	if _, err = client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	body := []byte("retained prepared snapshot")
	size, sum := HashBytes(body)
	key := "runs/abcdefghijklmnop/diff.patch"
	store := &S3{Client: client}
	if err := PutVerified(context.Background(), store, bucket, key, bytes.NewReader(body), size, sum, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("expected reconciled upload without another put, got %d", transport.calls.Load())
	}
	var got bytes.Buffer
	if err := store.GetVerified(context.Background(), bucket, key, &got, size, sum); err != nil || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("readback: %v", err)
	}
}
