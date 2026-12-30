package lifecycletest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// NativeClient routes the configured SDK through a loopback server. The
// caller initializes the test-owned lifecycle table with its binding.
func NativeClient(t *testing.T, lost, running bool, respond ...http.HandlerFunc) (*sfn.Client, *lifecycle.AWS, *atomic.Int32) {
	t.Helper()
	if len(respond) > 1 || (len(respond) == 1 && respond[0] == nil) {
		t.Fatal("NativeClient accepts at most one non-nil response handler")
	}
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to loopback Dynamo")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.Port() == "" {
		t.Fatal("loopback required")
	}
	cfg := aws.Config{
		APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo},
		Region:     "us-east-1", BaseEndpoint: aws.String(endpoint),
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		RetryMaxAttempts: 1,
	}
	api := dynamodb.NewFromConfig(cfg)
	table := fmt.Sprintf("mar-native-callers-%d", time.Now().UnixNano())
	ctx := context.Background()
	_, err = api.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: aws.String(table), BillingMode: dt.BillingModePayPerRequest,
		KeySchema: []dt.KeySchemaElement{
			{AttributeName: aws.String("pk"), KeyType: dt.KeyTypeHash},
			{AttributeName: aws.String("sk"), KeyType: dt.KeyTypeRange},
		},
		AttributeDefinitions: []dt.AttributeDefinition{
			{AttributeName: aws.String("pk"), AttributeType: dt.ScalarAttributeTypeS},
			{AttributeName: aws.String("sk"), AttributeType: dt.ScalarAttributeTypeS},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, e := api.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(table)})
		if e != nil {
			t.Error(e)
		}
	})
	store := lifecycle.Store{API: api, Table: table}

	proxy := httputil.NewSingleHostReverseProxy(parsed)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		t.Error(err)
		w.WriteHeader(500)
	}
	var starts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if strings.HasPrefix(target, "DynamoDB_") {
			proxy.ServeHTTP(w, r)
			return
		}
		// Frozen-review confirmation needs full authoritative metadata and
		// failure responses, through the same configured SDK/transaction fence.
		if len(respond) == 1 {
			if strings.HasSuffix(target, "StartExecution") {
				starts.Add(1)
			}
			respond[0](w, r)
			return
		}
		var in map[string]string
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if strings.HasSuffix(target, "DescribeExecution") {
			if running {
				fmt.Fprintf(w, `{"executionArn":%q,"status":"RUNNING","startDate":1}`, in["executionArn"])
			} else {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
			}
			return
		}
		if !strings.HasSuffix(target, "StartExecution") {
			t.Errorf("unexpected call %s", target)
			w.WriteHeader(400)
			return
		}
		if starts.Add(1) == 1 && lost {
			connection, _, e := w.(http.Hijacker).Hijack()
			if e != nil {
				t.Error(e)
				return
			}
			_ = connection.Close()
			return
		}
		execution := strings.Replace(in["stateMachineArn"], ":stateMachine:", ":execution:", 1) + ":" + in["name"]
		fmt.Fprintf(w, `{"executionArn":%q,"startDate":1}`, execution)
	}))
	t.Cleanup(server.Close)
	cfg.BaseEndpoint = aws.String(server.URL)
	return sfn.NewFromConfig(maintenance.Configure(cfg, table)), &lifecycle.AWS{Store: store, Dynamo: api}, &starts
}
