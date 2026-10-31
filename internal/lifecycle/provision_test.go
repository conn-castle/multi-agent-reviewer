package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
)

func TestNativeReconciliationPreservesSuccessfulSchemaHelperReceipt(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	task := provisionTask{Stack: "app", Request: "create-request", Token: strings.Repeat("a", 64), ARN: "arn:aws:ecs:us-east-1:111122223333:task/cluster/task", Task: SQLTask{Cluster: "cluster", Definition: "schema:1"}}
	key := "provision/" + fingerprint(task.Stack+task.Request)
	if err := store.Record(ctx, key, task, nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []map[string]any{{"taskArn": task.ARN, "lastStatus": "STOPPED", "containers": []map[string]any{{"name": "host", "exitCode": 0}}}}})
	}))
	defer server.Close()
	native := &AWS{Store: store, ECS: ecs.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(server.URL)})}
	operation := &Operation{Source: Binding{AppStack: "app"}, Native: map[string]string{}}
	if done, err := native.Reconcile(ctx, operation); err != nil || !done {
		t.Fatalf("native schema reconciliation failed: done=%v error=%v", done, err)
	}
	var saved provisionTask
	if err := store.get(ctx, key, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Terminated || !saved.Succeeded || saved.ARN != task.ARN {
		rows, queryErr := store.query(ctx, "provision/")
		t.Fatalf("successful native schema receipt was lost: %+v; native_calls=%d current_provision_rows=%d query_error_type=%T fixture_table=%s", saved, calls, len(rows), queryErr, store.Table)
	}
	if done, err := native.Reconcile(ctx, operation); err != nil || !done || calls != 1 {
		t.Fatalf("confirmed termination depended on expired native history: %v %v calls=%d", done, err, calls)
	}
}
