package githubonboarding

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestBrowserBuildReentryThroughConfiguredNativeSDK(t *testing.T) {
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to loopback Dynamo")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("loopback required")
	}
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			ctx := context.Background()
			cfg := aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1}
			api := dynamodb.NewFromConfig(cfg)
			table := fmt.Sprintf("mar-browser-build-reentry-%d", time.Now().UnixNano())
			_, e := api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dt.BillingModePayPerRequest, KeySchema: []dt.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dt.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dt.KeyTypeRange}}, AttributeDefinitions: []dt.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dt.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dt.ScalarAttributeTypeS}}})
			if e != nil {
				t.Fatal(e)
			}
			defer func() {
				_, e := api.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(table)})
				if e != nil {
					t.Error(e)
				}
			}()
			store := lifecycle.Store{API: api, Table: table}
			if e = store.Initialize(ctx, lifecycle.Binding{OwnerID: 1, AppID: 2, InstallationID: 3, Account: "111122223333", Region: "us-east-1", AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("a", 64)}); e != nil {
				t.Fatal(e)
			}
			var starts atomic.Int32
			parsed, _ := url.Parse(endpoint)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := r.Header.Get("X-Amz-Target")
				if strings.HasPrefix(target, "DynamoDB_") {
					forward := r.Clone(r.Context())
					forward.RequestURI = ""
					forward.URL.Scheme, forward.URL.Host = parsed.Scheme, parsed.Host
					response, e := http.DefaultClient.Do(forward)
					if e != nil {
						t.Error(e)
						w.WriteHeader(500)
						return
					}
					defer response.Body.Close()
					for k, v := range response.Header {
						w.Header()[k] = v
					}
					w.WriteHeader(response.StatusCode)
					_, _ = io.Copy(w, response.Body)
					return
				}
				if strings.HasSuffix(target, "DescribeExecution") {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
					return
				}
				if !strings.HasSuffix(target, "StartExecution") {
					t.Errorf("unexpected native call %s", target)
					w.WriteHeader(400)
					return
				}
				var in map[string]string
				_ = json.NewDecoder(r.Body).Decode(&in)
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
			defer server.Close()
			cfg.BaseEndpoint = aws.String(server.URL)
			client := sfn.NewFromConfig(maintenance.Configure(cfg, table))
			records := &buildStore{records: map[string]management.Record{}}
			raw, _ := json.Marshal(testInstallMachine)
			parameters := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
			release := strings.Repeat("a", 64)
			e = StartBrowserBuild(ctx, client, parameters, records, release, "github")
			if (e != nil) != lost {
				t.Fatalf("first browser start %v", e)
			}
			saved := records.records[buildKey(release)+"/github"].InstallationBuild.ID
			if e = StartBrowserBuild(ctx, client, parameters, records, release, "github"); e != nil {
				t.Fatalf("browser retry could not join exact native launch: %v", e)
			}
			if records.records[buildKey(release)+"/github"].InstallationBuild.ID != saved {
				t.Fatal("browser retry minted a new execution")
			}
			want := int32(1)
			if lost {
				want = 2
			}
			if starts.Load() != want {
				t.Fatalf("native submissions=%d want=%d", starts.Load(), want)
			}
		})
	}
}
