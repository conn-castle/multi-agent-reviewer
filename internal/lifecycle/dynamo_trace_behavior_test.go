package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestLoopbackDynamoDiagnosticsPreserveResponsesAndRetries(t *testing.T) {
	var requests atomic.Int64
	var truncated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if truncated.Load() {
			w.Header().Set("Content-Length", "100")
			w.Header().Set("x-amzn-RequestId", "truncated-response")
			fmt.Fprint(w, `{"Item":`)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.Header().Set("x-amzn-RequestId", fmt.Sprintf("fixture-request-%d", n))
		if n <= 2 {
			fmt.Fprint(w, `{"Item":{"data":{"S":"private-response-body"}}}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"__type":"InternalServerError","message":"private-error-message"}`)
	}))
	defer server.Close()
	trace := newDynamoTrace(t, "diagnostic-contract-fixture")
	client := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "private-signing-secret", "")}, func(o *dynamodb.Options) {
		o.BaseEndpoint = aws.String(server.URL)
		o.APIOptions = append(o.APIOptions, trace.install)
	})
	before := client.Options()
	if _, ok := before.HTTPClient.(*awshttp.BuildableClient); !ok {
		t.Fatalf("resolved client hidden: %T", before.HTTPClient)
	}
	input := &dynamodb.GetItemInput{TableName: aws.String("diagnostic-contract-fixture"), Key: map[string]dtypes.AttributeValue{"pk": &dtypes.AttributeValueMemberS{Value: "private-request-body"}}}
	for range 2 {
		out, err := client.GetItem(context.Background(), input)
		if err != nil || out == nil || out.Item["data"].(*dtypes.AttributeValueMemberS).Value != "private-response-body" {
			t.Fatalf("successful response changed: %v", err)
		}
	}
	_, err := client.GetItem(context.Background(), input)
	if err == nil || !strings.Contains(err.Error(), "private-error-message") {
		t.Fatalf("dependency error lost: %v", err)
	}
	if requests.Load() != 2+int64(before.Retryer.MaxAttempts()) {
		t.Fatalf("retry budget changed: requests=%d", requests.Load())
	}
	if client.Options().HTTPClient != before.HTTPClient {
		t.Fatal("resolved HTTP client/pool replaced")
	}

	// Exercise the observed failure boundary: HTTP 200 headers followed by a
	// truncated body. Compare with the uninstrumented SDK, without changing its
	// retry policy, to prove the recorder preserves the error and attempt count.
	truncated.Store(true)
	plain := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(server.URL) })
	plainHTTP := plain.Options().HTTPClient.(*awshttp.BuildableClient)
	tracedHTTP := before.HTTPClient.(*awshttp.BuildableClient)
	plainRead, plainSet := plainHTTP.GetReadTimeout()
	tracedRead, tracedSet := tracedHTTP.GetReadTimeout()
	if plainRead != tracedRead || plainSet != tracedSet || plainHTTP.GetTimeout() != tracedHTTP.GetTimeout() {
		t.Fatal("resolved SDK timeout defaults changed")
	}
	first := requests.Load()
	_, plainErr := plain.GetItem(context.Background(), input)
	plainAttempts := requests.Load() - first
	first = requests.Load()
	_, tracedErr := client.GetItem(context.Background(), input)
	if !errors.Is(plainErr, io.ErrUnexpectedEOF) || !errors.Is(tracedErr, io.ErrUnexpectedEOF) || requests.Load()-first != plainAttempts {
		t.Fatalf("body failure changed: plain=%v traced=%v attempts=%d/%d", plainErr, tracedErr, plainAttempts, requests.Load()-first)
	}
	log := strings.Join(trace.snapshot(), "\n")
	for _, want := range []string{"op=GetItem attempt=3", "reused=true", "first_byte", "status=200", "status=500", "fixture-request-5", "body_close bytes=", "*types.InternalServerError", "deadline_set=false", "truncated-response", "body_read bytes=8", "canceled=false", "sentinels=unexpected_eof", "early_body_close bytes=8 expected=100 stack=github.com/aws/smithy-go/transport/http.CloseResponseBody"} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing diagnostic %q", want)
		}
	}
	for _, secret := range []string{"private-request-body", "private-response-body", "private-error-message", "private-signing-secret", "Authorization", "X-Amz-Security-Token"} {
		if strings.Contains(log, secret) {
			t.Fatalf("unsafe diagnostic %q", secret)
		}
	}
}
