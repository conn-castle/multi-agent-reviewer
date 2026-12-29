package browserinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamotypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

// PR #180 review: an AWS failure behind an authored installer failure keeps
// its service, operation, code and request ID for browser_install_failed, while
// the logged explanation stays MAR's own text.
func TestInstallFailureKeepsTheAWSCauseFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		switch {
		case strings.HasSuffix(target, ".GetParameter"):
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
			return
		case strings.HasSuffix(target, ".PutParameter"):
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			fmt.Fprint(w, `{"Version":1}`)
			return
		}
		r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		if r.Form.Get("Action") == "DescribeStacks" {
			w.Header().Set("X-Amzn-Requestid", "req-123")
			w.WriteHeader(403)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>PRIVATE_AWS_RESPONSE</Message></Error><RequestId>req-123</RequestId></ErrorResponse>`)
			return
		}
		fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	}))
	defer server.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("MAR_INSTALL_EXECUTION", "")
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: strings.Repeat("a", 64),
		Installation: "c39b4041-1eb8-4811-9654-23ebd3e24a43", Token: strings.Repeat("d", 43), Phase: "bootstrap", CacheBucket: "control-cache"})
	cause := logctx.CauseOf(err)
	if !strings.HasPrefix(cause.Detail, "existing application could not be inspected") || cause.AWSService != "CloudFormation" ||
		cause.AWSOperation != "DescribeStacks" || cause.ErrorCode != "AccessDenied" || cause.ServiceRequestID != "req-123" ||
		cause.HTTPStatus != 403 || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("installer failure lost its AWS cause or copied AWS text: %v %+v", err, cause)
	}
}

// PR #180: a failure that is not an authored installer failure is explained
// by lifecycle.SafeDiagnostic, the rendering main used for lifecycle failures,
// plus the typed cause fields.
func TestRunFailuresAreExplainedBySafeDiagnostic(t *testing.T) {
	remote := &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "GetItem", Err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "PRIVATE_AWS_RESPONSE"}}
	credentialCode := &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "GetItem", Err: &smithy.GenericAPIError{Code: "ghp_" + strings.Repeat("a", 36)}}
	for _, tc := range []struct {
		name, detail, code string
		err                error
	}{
		{"AWS error", "AWS AccessDeniedException", "AccessDeniedException", fmt.Errorf("PRIVATE wrapper: %w", remote)},
		{"credential-shaped AWS code", "AWS error", "", fmt.Errorf("PRIVATE wrapper: %w", credentialCode)},
		{"MAR sentinel", "record not found", "", fmt.Errorf("PRIVATE wrapper: %w", managementconfig.ErrMissing)},
		{"MAR sentence", "lifecycle source does not match this setup release", "", errors.New("lifecycle source does not match this setup release")},
		{"wrapped text", "unexpected error (*fmt.wrapError)", "", fmt.Errorf("PRIVATE download from %s failed: %w", "host.invalid", io.EOF)},
		{"operating system error", "unexpected error (*fs.PathError)", "", &os.PathError{Op: "open", Path: "/PRIVATE/path", Err: syscall.EACCES}},
		{"authored", "cached release unavailable", "AccessDeniedException", failure.Wrap("cached release unavailable", remote)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, line := installFailureRecord(t, tc.err)
			if record["detail"] != tc.detail || (tc.code == "") != (record["error_code"] == nil) || (tc.code != "" && record["error_code"] != tc.code) || strings.Contains(line, "PRIVATE") || strings.Contains(line, "ghp_") {
				t.Fatalf("line %s for %v", line, tc.err)
			}
		})
	}
	if authoredFailure(nil) != nil {
		t.Fatal("success became a failure")
	}
}

// installFailureRecord writes browser_install_failed for err as the installer
// command does and returns the decoded record and its raw line.
func installFailureRecord(t *testing.T, err error) (map[string]any, string) {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "browser-install"))
	defer slog.SetDefault(previous)
	LogFailure(context.Background(), authoredFailure(err))
	var record map[string]any
	if e := json.Unmarshal(buf.Bytes(), &record); e != nil || record["msg"] != "browser_install_failed" {
		t.Fatalf("browser_install_failed was not written: %v %s", e, buf.String())
	}
	return record, buf.String()
}

// PR #180 review: the MAR account service's own message never reaches
// browser_install_failed. Every code the service returns has MAR's fixed
// explanation; an unrecognized code gets a fixed sentence without the code.
func TestInstallFailureExplainsAccountServiceCodesInMARWords(t *testing.T) {
	for _, tc := range []struct{ code, detail string }{
		{"installation_region_mismatch", "the dashboard address does not match this installation's AWS region"},
		{"installation_disconnected", "the MAR account service reports that this installation is disconnected"},
		{"link_expired", "the account connection link expired"},
		{"unrecognized_code", "the MAR account service returned an error MAR does not recognize"},
		{"ghp_" + strings.Repeat("a", 36), "the MAR account service returned an error MAR does not recognize"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := fmt.Errorf("connect: %w", &licensing.Error{Status: 409, Code: tc.code, Message: "PRIVATE customer note", RequestID: "PRIVATE request"})
			record, line := installFailureRecord(t, err)
			if record["detail"] != tc.detail || strings.Contains(line, "PRIVATE") || strings.Contains(line, "ghp_") || strings.Contains(line, "unrecognized_code") {
				t.Fatalf("detail = %v; line %s", record["detail"], line)
			}
		})
	}
}

type lifecycleRecords struct {
	maintenance.API
	item map[string]dynamotypes.AttributeValue
	err  error
}

func (f lifecycleRecords) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &dynamodb.GetItemOutput{Item: f.item}, nil
}

// truncatedObject is a recovery cache object whose body ends early.
type truncatedObject struct{ lifecycle.RecoveryObjects }

func (truncatedObject) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
}

type stackWithoutInventory struct{ install.GuardedAPI }

func (stackWithoutInventory) DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	return &cloudformation.DescribeStacksOutput{Stacks: []cftypes.Stack{{
		StackId: aws.String("stack-id"), StackName: aws.String("MultiAgentReviewer"), StackStatus: cftypes.StackStatusUpdateComplete,
		Tags:       []cftypes.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}},
		Parameters: []cftypes.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(strings.Repeat("a", 64))}},
	}}}, nil
}

func (stackWithoutInventory) ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error) {
	return nil, nil
}

// PR #180 review: the lifecycle store's and stack inventory's errors are
// unchanged from main; browser_install_failed explains them with
// lifecycle.SafeDiagnostic, keeping their sentences, plus the cause fields.
func TestInstallFailureKeepsLifecycleExplanations(t *testing.T) {
	read := func(item map[string]dynamotypes.AttributeValue) error {
		_, err := lifecycle.Store{API: lifecycleRecords{item: item}, Table: "control"}.Read(context.Background())
		return err
	}
	_, awsErr := lifecycle.Store{API: lifecycleRecords{err: &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "GetItem", Err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE"}}}, Table: "control"}.Read(context.Background())
	_, truncated := lifecycle.Cache{API: truncatedObject{}, Bucket: "cache", Account: "123456789012", KeyARN: "key"}.Read(context.Background(), "receipt", 1024)
	_, inventoryErr := install.InspectIdentity(context.Background(), stackWithoutInventory{}, "stack-id")
	for _, tc := range []struct {
		name, detail string
		err          error
	}{
		{"invalid record data", "invalid lifecycle record data", read(map[string]dynamotypes.AttributeValue{"data": &dynamotypes.AttributeValueMemberS{Value: "{"}})},
		{"invalid record", "invalid lifecycle record", read(map[string]dynamotypes.AttributeValue{"data": &dynamotypes.AttributeValueMemberN{Value: "1"}})},
		{"missing record", "lifecycle record is missing", read(nil)},
		{"stale state", "update state changed; reload the review before continuing", lifecycle.ErrStale},
		{"empty stack inventory", "AWS returned an empty list of stacks; retry shortly", inventoryErr},
		{"AWS read failure", "AWS ThrottlingException", awsErr},
		{"truncated recovery object", "could not read the update file from S3 because the download ended early; try again, and check the MAR logs if this repeats", truncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("the dependency did not fail")
			}
			record, line := installFailureRecord(t, tc.err)
			if record["detail"] != tc.detail || strings.Contains(line, "PRIVATE") {
				t.Fatalf("detail = %v; line %s", record["detail"], line)
			}
		})
	}
}
