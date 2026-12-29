package lifecycle_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

func TestFreshDashboardOAuthStillWritesEphemeralStateDuringClosedMaintenance(t *testing.T) {
	store, _ := lifecycle.LocalStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	t.Setenv("MAR_AUTH_TABLE", store.Table)
	cfg := aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", BaseEndpoint: aws.String(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	auth := management.DynamoStore{API: dynamodb.NewFromConfig(maintenance.Configure(cfg, store.Table)), Table: store.Table}
	config := managementconfig.Config{Origin: "https://dashboard.test", ClientID: "synthetic-client", ClientSecret: "synthetic-secret", Owner: managementconfig.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	h := management.Handler{Store: auth, GitHub: management.NewGitHub(), Config: func(context.Context) (managementconfig.Config, error) { return config, nil }}
	handler := maintenance.Wrap(management.FunctionURL(h), cfg, store.Table)
	request := events.LambdaFunctionURLRequest{RawPath: "/auth/login", Headers: map[string]string{"origin": config.Origin, "content-type": "application/x-www-form-urlencoded"}, RequestContext: events.LambdaFunctionURLRequestContext{DomainName: "dashboard.test", HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST", Path: "/auth/login", SourceIP: "127.0.0.1"}}}
	raw, _ := json.Marshal(request)
	invoke := lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: "fresh-login-maintenance"})
	result, e := handler.Invoke(invoke, raw)
	if e != nil {
		t.Fatal(e)
	}
	var response events.LambdaFunctionURLResponse
	if json.Unmarshal(result, &response) != nil || response.StatusCode != 303 {
		t.Fatalf("fresh login blocked during maintenance: status=%d", response.StatusCode)
	}
	if len(response.Cookies) == 0 {
		t.Fatal("fresh OAuth browser state was not retained")
	}
	denied := maintenance.Wrap(func(ctx context.Context) error {
		return auth.Create(ctx, "grants:durable", "9", management.Record{Grant: "unapproved"})
	}, cfg, store.Table)
	if _, e = denied.Invoke(invoke, []byte(`{}`)); e == nil {
		t.Fatal("ephemeral exemption allowed durable grant mutation while quiesced")
	}
}
