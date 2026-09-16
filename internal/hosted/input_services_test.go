package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

func TestLocalS3ConcurrentDeliveriesReuseOneCompleteDescriptor(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("service qualification required")
	}
	endpoint := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatal("qualification S3 must use loopback")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
	})})
	store := &artifacts.S3{Client: client}
	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "mar-descriptor-" + id
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	second.RunID = first.RunID
	if _, found, err := ReuseStoredExecution(ctx, store, first); err != nil || found {
		t.Fatalf("new delivery existence: found=%v err=%v", found, err)
	}
	if first.Providers[0].ProviderAttemptID == second.Providers[0].ProviderAttemptID {
		t.Fatal("test requires distinct competing schedules")
	}
	type result struct {
		body []byte
		err  error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, input := range []ExecutionInput{first, second} {
		go func(input ExecutionInput) {
			<-start
			body, err := EncodeExecution(ctx, input, store)
			results <- result{body, err}
		}(input)
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil {
		t.Fatalf("concurrent encode failed: %v; %v", a.err, b.err)
	}
	if !bytes.Equal(a.body, b.body) {
		t.Fatal("same delivery produced different workflow schedules")
	}
	reused, found, err := ReuseStoredExecution(ctx, store, first)
	if err != nil || !found || !bytes.Equal(reused, a.body) {
		t.Fatalf("redelivery did not restore canonical schedule: found=%v err=%v", found, err)
	}
	var compact ExecutionInput
	if err := json.Unmarshal(a.body, &compact); err != nil || compact.StoredInput == nil {
		t.Fatalf("invalid compact descriptor: %v", err)
	}
	objects, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket})
	if err != nil || len(objects.Contents) != 1 {
		t.Fatalf("descriptor leak: objects=%v err=%v", objects, err)
	}
	var stored bytes.Buffer
	if err := store.GetVerified(ctx, bucket, aws.ToString(objects.Contents[0].Key), &stored, compact.StoredInput.SizeBytes, compact.StoredInput.SHA256); err != nil {
		t.Fatal(err)
	}
	var canonical ExecutionInput
	if err := json.Unmarshal(stored.Bytes(), &canonical); err != nil {
		t.Fatal(err)
	}
	if canonical.NormalizationAttemptID != compact.NormalizationAttemptID || canonical.Providers[0].ProviderAttemptID != compact.Providers[0].ProviderAttemptID {
		t.Fatal("workflow schedule differs from immutable winner")
	}
}
