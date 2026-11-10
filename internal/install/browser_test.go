package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func TestBootstrapCompletionRequiresExactOwnedInventory(t *testing.T) {
	f := &bootstrapResources{}
	stack := &cfntypes.Stack{Tags: []cfntypes.Tag{{Key: aws.String("mar:release-id"), Value: aws.String("release-bootstrap")}}}
	f.resources = []cfntypes.StackResourceSummary{{LogicalResourceId: aws.String("Management1234ABCD"), ResourceType: aws.String("AWS::Lambda::Function")}, {LogicalResourceId: aws.String("ManagementFunctionUrl1234ABCD"), ResourceType: aws.String("AWS::Lambda::Url")}}
	raw, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Management1234ABCD": map[string]string{"Type": "AWS::Lambda::Function"}, "ManagementFunctionUrl1234ABCD": map[string]string{"Type": "AWS::Lambda::Url"}}})
	c := &bootstrapCloud{resources: f, release: "release", template: raw}
	if err := c.validateCompletion(context.Background(), stack, "other"); err == nil {
		t.Fatal("cross-release bootstrap completion accepted")
	}
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ReviewMachine1234ABCD"), ResourceType: aws.String("AWS::StepFunctions::StateMachine")})
	if err := c.validateCompletion(context.Background(), stack, "release"); err == nil {
		t.Fatal("unexpected workflow accepted as bootstrap")
	}
	f.resources = f.resources[:2]
	if err := c.validateCompletion(context.Background(), stack, "release"); err != nil {
		t.Fatal(err)
	}
}
func TestBrowserBootstrapAcknowledgesAssetIAMResources(t *testing.T) {
	b := testBundle()
	b.BootstrapTemplate = b.ApplicationTemplate
	b.AssetsTemplate = []byte(`{"Resources":{"Role":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}}}}}`)
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets}
	var capabilities []string
	useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse AWS request: %v", err)
		}
		if r.Form.Get("Action") == "CreateStack" && r.Form.Get("StackName") == "MarAssets" {
			if r.Form.Get("TemplateBody") != string(b.AssetsTemplate) {
				t.Error("asset creation did not submit the release template")
			}
			capabilities = r.Form["Capabilities.member.1"]
		}
		cloud.ServeHTTP(w, r)
	}))
	stop := errors.New("stop before image preparation")
	err := BrowserPhase(context.Background(), b, Options{
		Account: "123456789012", Region: "us-east-1",
		NativeProgress: func(string) error { return stop },
	}, true)
	if !errors.Is(err, stop) || cloud.calls["CreateStack"] != 1 {
		t.Fatalf("bootstrap did not create assets before image preparation: calls=%v err=%v", cloud.calls, err)
	}
	// CloudFormation requires IAM acknowledgement for templates containing roles.
	if len(capabilities) != 1 || capabilities[0] != "CAPABILITY_IAM" {
		t.Fatalf("MarAssets CreateStack must acknowledge IAM resources, got %v", capabilities)
	}
}

func TestBrowserSetupResumesExactReleaseWithoutCreatingResources(t *testing.T) {
	for _, bootstrap := range []bool{true, false} {
		t.Run(fmt.Sprintf("bootstrap=%t", bootstrap), func(t *testing.T) {
			b := testBundle()
			b.BootstrapTemplate = []byte(`{"Resources":{"Management":{"Type":"AWS::Lambda::Function"}}}`)
			cloud := &fakeAWS{t: t, calls: map[string]int{}}
			appReads := 0
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.ParseForm()
				if r.Form.Get("Action") != "DescribeStacks" {
					cloud.ServeHTTP(w, r)
					return
				}
				name := r.Form.Get("StackName")
				asset := name == "MarAssets" || strings.Contains(name, "stack/MarAssets/")
				stackName, id, status := "MarAssets", b.ID(), "CREATE_COMPLETE"
				outputs := map[string]string{"Bucket": "bucket", "RepositoryName": "images", "RepositoryUri": ecrHost + "/images"}
				params := ""
				if !asset {
					stackName = "MultiAgentReviewer"
					if bootstrap {
						id += "-bootstrap"
					}
					appReads++
					if bootstrap && appReads < 4 {
						status = "CREATE_IN_PROGRESS"
					}
					outputs = map[string]string{"ManagementUrl": "https://customer.example/", "WebhookUrl": "https://webhook.example/", "InstallPhase": "bootstrap", "FixtureStateMachineArn": "arn:aws:states:us-east-1:123456789012:stateMachine:fixture"}
					params = `<Parameters><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member></Parameters>`
				}
				w.Header().Set("Content-Type", "text/xml")
				fmt.Fprintf(w, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/owned</StackId><StackStatus>%s</StackStatus><CreationTime>2026-10-16T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member><member><Key>mar:release-id</Key><Value>%s</Value></member></Tags>%s<Outputs>`, stackName, stackName, status, id, params)
				for key, value := range outputs {
					fmt.Fprintf(w, "<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>", key, value)
				}
				fmt.Fprint(w, `</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`)
			}))
			if err := BrowserPhase(context.Background(), b, Options{Account: "123456789012", Region: "us-east-1"}, bootstrap); err != nil {
				t.Fatal(err)
			}
			for _, mutation := range []string{"CreateStack", "PutObject", "GetAuthorizationToken"} {
				if cloud.calls[mutation] != 0 {
					t.Fatalf("joining bootstrap repeated work: %s", mutation)
				}
			}
		})
	}
}

func TestBrowserCompletionRejectsCompleteInstallationWithoutLegacyFallback(t *testing.T) {
	c := &bootstrapCloud{release: "release"}
	for _, id := range []string{"release", "another", "another-bootstrap"} {
		stack := &cfntypes.Stack{Tags: []cfntypes.Tag{{Key: aws.String("mar:release-id"), Value: aws.String(id)}}}
		if err := c.validateCompletion(context.Background(), stack, "release"); err == nil {
			t.Fatalf("non-bootstrap release %s accepted as setup completion", id)
		}
	}
}

type bootstrapResources struct {
	resources []cfntypes.StackResourceSummary
	inspect   func(context.Context) error
}

func (f *bootstrapResources) ListStackResources(ctx context.Context, _ *cloudformation.ListStackResourcesInput, _ ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error) {
	if f.inspect != nil {
		if err := f.inspect(ctx); err != nil {
			return nil, err
		}
	}
	return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: f.resources}, nil
}
