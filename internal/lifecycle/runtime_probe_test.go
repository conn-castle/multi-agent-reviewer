package lifecycle_test

import (
	"context"
	"encoding/json"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycleruntime"
	"os"
	"strings"
	"testing"
)

func TestPublishedRuntimeProbeRequiresHeldOperationAndRejectsHTTPEnvelope(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	st, _ := store.Read(ctx)
	next := st
	id := strings.Repeat("e", 64)
	next.Operation = &Operation{ID: id, Phase: "apply", ApplyStarted: true, Hold: true}
	next.AdmissionOpen = false
	next.WritersOpen = false
	if e := store.Save(ctx, st, next); e != nil {
		t.Fatal(e)
	}
	h, e := lifecycleruntime.Handler("lifecycle-worker", aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT"))}, func(key string) string {
		if key == "MAR_LIFECYCLE_TABLE" {
			return store.Table
		}
		return ""
	})
	if e != nil {
		t.Fatal(e)
	}
	native := h.(lambda.Handler)
	for _, input := range []map[string]any{{"operation": "controller-probe", "id": "wrong"}, {"operation": "controller-probe", "id": id, "requestContext": map[string]any{"http": true}}} {
		if _, e = native.Invoke(ctx, mustJSON(input)); e == nil {
			t.Fatal("unowned or public-envelope probe accepted")
		}
	}
	raw, e := native.Invoke(ctx, mustJSON(map[string]string{"operation": "controller-probe", "id": id}))
	if e != nil {
		t.Fatal(e)
	}
	var proof map[string]string
	if json.Unmarshal(raw, &proof) != nil || proof["protocol"] != Protocol || proof["operation"] != id || proof["mode"] != "lifecycle-worker" {
		t.Fatalf("invalid runtime probe %s", raw)
	}
}
