package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	stypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustJSON(v any) []byte          { b, _ := json.Marshal(v); return b }
func fingerprint(v any) string       { s := sha256.Sum256(mustJSON(v)); return hex.EncodeToString(s[:]) }
func replaceMachine(s string) string { return strings.Replace(s, ":stateMachine:", ":execution:", 1) }
func fixtureCandidate() Candidate {
	params := map[string]any{}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"} {
		params[key] = map[string]string{"Type": "String"}
	}
	params["ReleaseID"] = map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}
	images := map[string]string{}
	for _, target := range install.Targets {
		images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
		parts := strings.Split(target, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		params[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
	}
	app := mustJSON(map[string]any{"Parameters": params, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Resources": map[string]any{"Function": map[string]string{"Type": "AWS::Lambda::Function"}}})
	b := install.Bundle{NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v1.2.3", Images: images, AssetsTemplate: json.RawMessage(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`), ApplicationTemplate: app}
	for _, p := range install.NativeTargets {
		b.PreparedImages[p] = "sha256:" + strings.Repeat("a", 64)
	}
	p := Compatibility{Protocol: Protocol, BundleID: b.ID(), ReleaseSHA: fingerprint(b), WorkerSHA: strings.Repeat("b", 64), ControllerDigest: "sha256:" + strings.Repeat("a", 64), Sources: []string{strings.Repeat("c", 64)}, SourceSchema: "schema1", TargetSchema: "schema1", AdditiveOnly: true}
	for _, component := range []string{"aurora", "dynamodb", "efs", "s3", "configuration"} {
		p.Restore = append(p.Restore, RestoreQualification{Component: component, Protocol: Protocol, Schema: "schema1", EvidenceSHA: strings.Repeat("d", 64), EvidenceURL: "https://example.test/test-evidence", QualifiedAt: time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), RealAWS: true, AllVersions: true, FixtureReads: true})
	}
	return Candidate{Bundle: b, Compatibility: p, ReleaseBytes: mustJSON(b), EvidenceVerified: true}
}
func localStore(t *testing.T) (Store, *dynamodb.Client) {
	t.Helper()
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("lifecycle test endpoint must be loopback")
	}
	api := dynamodb.NewFromConfig(aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(endpoint) })
	table := fmt.Sprintf("mar-lifecycle-test-%d", time.Now().UnixNano())
	ctx := context.Background()
	_, e := api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dtypes.BillingModePayPerRequest, KeySchema: []dtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dtypes.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dtypes.KeyTypeRange}}, AttributeDefinitions: []dtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dtypes.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dtypes.ScalarAttributeTypeS}}})
	if e != nil {
		t.Fatal(e)
	}
	// Only this uniquely created disposable fixture is retired; no service,
	// persistent history, volume or preexisting table is touched.
	t.Cleanup(func() {
		_, e := api.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(table)})
		if e != nil {
			t.Errorf("retire owned fixture %s: %v", table, e)
		}
	})
	s := Store{API: api, Table: table}
	b := Binding{OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", OwnerID: 1, AppID: 2, InstallationID: 3, AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: "schema1"}
	if e = s.Initialize(ctx, b); e != nil {
		t.Fatal(e)
	}
	return s, api
}

type nativeExecutions struct {
	mu         sync.Mutex
	executions map[string]*sfn.DescribeExecutionOutput
	lost       bool
	starts     int
}

func (n *nativeExecutions) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	v := n.executions[aws.ToString(in.ExecutionArn)]
	if v == nil {
		return nil, &stypes.ExecutionDoesNotExist{}
	}
	copy := *v
	return &copy, nil
}
func (n *nativeExecutions) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.starts++
	arn := replaceMachine(aws.ToString(in.StateMachineArn)) + ":" + aws.ToString(in.Name)
	n.executions[arn] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(arn), Input: in.Input, Status: stypes.ExecutionStatusRunning}
	if n.lost {
		n.lost = false
		return nil, errors.New("lost native response")
	}
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String(arn)}, nil
}
