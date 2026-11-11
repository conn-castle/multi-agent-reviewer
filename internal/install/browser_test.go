package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func TestBootstrapCompletionRequiresExactOwnedInventory(t *testing.T) {
	f := &bootstrapResources{}
	stack := &cfntypes.Stack{Parameters: []cfntypes.Parameter{releaseParameter(testNew)}, Outputs: []cfntypes.Output{{OutputKey: aws.String("InstallPhase"), OutputValue: aws.String("bootstrap")}}}
	f.resources = []cfntypes.StackResourceSummary{{LogicalResourceId: aws.String("Management1234ABCD"), ResourceType: aws.String("AWS::Lambda::Function")}, {LogicalResourceId: aws.String("ManagementFunctionUrl1234ABCD"), ResourceType: aws.String("AWS::Lambda::Url")}}
	raw, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Management1234ABCD": map[string]string{"Type": "AWS::Lambda::Function"}, "ManagementFunctionUrl1234ABCD": map[string]string{"Type": "AWS::Lambda::Url"}}})
	c := &bootstrapCloud{resources: f, release: testNew, template: raw}
	if err := c.validateCompletion(context.Background(), stack, "other"); err == nil {
		t.Fatal("cross-release bootstrap completion accepted")
	}
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ReviewMachine1234ABCD"), ResourceType: aws.String("AWS::StepFunctions::StateMachine")})
	if err := c.validateCompletion(context.Background(), stack, testNew); err == nil {
		t.Fatal("unexpected workflow accepted as bootstrap")
	}
	f.resources = f.resources[:2]
	if err := c.validateCompletion(context.Background(), stack, testNew); err != nil {
		t.Fatal(err)
	}
}
func TestBrowserBootstrapAcknowledgesAssetIAMResources(t *testing.T) {
	b := testBundle()
	b.BootstrapTemplate = b.ApplicationTemplate
	b.AssetsTemplate = []byte(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Role":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}}}}}`)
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
	useFastStackPoll(t)
	for _, test := range []struct {
		name                         string
		bootstrap, creating, foreign bool
		finalPhase, wantReason       string
	}{
		{name: "bootstrap creation without outputs", bootstrap: true, creating: true, finalPhase: "bootstrap"},
		{name: "completed application"},
		{name: "application appears after inspection", wantReason: "bootstrap_baseline_missing"},
		{name: "creation ends in wrong phase", bootstrap: true, creating: true, wantReason: "bootstrap_outputs_missing"},
		{name: "another release creating", bootstrap: true, creating: true, foreign: true, finalPhase: "bootstrap", wantReason: "stack_create_other_release"},
		{name: "completed application cannot downgrade", bootstrap: true, wantReason: "bootstrap_existing_installation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := testBundle()
			b.BootstrapTemplate = b.ApplicationTemplate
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
					appReads++
					if test.name == "application appears after inspection" && appReads == 1 {
						cloud.ServeHTTP(w, r)
						return
					}
					if test.foreign {
						id = testOther
					}
					outputs = map[string]string{"ManagementUrl": "https://customer.example/", "WebhookUrl": "https://webhook.example/", "ManagementAuthTable": "auth-table", "FixtureStateMachineArn": "arn:aws:states:us-east-1:123456789012:stateMachine:fixture"}
					if test.finalPhase != "" {
						outputs["InstallPhase"] = test.finalPhase
					}
					if test.creating && appReads < 5 {
						status, outputs = "CREATE_IN_PROGRESS", nil
					}
					params = `<member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member>`
				}
				params = fmt.Sprintf(`<Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member>%s</Parameters>`, id, params)
				w.Header().Set("Content-Type", "text/xml")
				fmt.Fprintf(w, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/owned</StackId><StackStatus>%s</StackStatus><CreationTime>2026-10-16T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member><member><Key>mar:release-id</Key><Value>%s</Value></member></Tags>%s<Outputs>`, stackName, stackName, status, b.ID(), params)
				for key, value := range outputs {
					fmt.Fprintf(w, "<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>", key, value)
				}
				fmt.Fprint(w, `</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`)
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := BrowserPhase(ctx, b, Options{Account: "123456789012", Region: "us-east-1"}, test.bootstrap)
			if test.wantReason == "" {
				if err != nil {
					t.Fatal(err)
				}
				if test.creating && appReads < 5 {
					t.Fatal("claimed bootstrap before its stable outputs were available")
				}
			} else {
				var detail *Error
				if !errors.As(err, &detail) || detail.Reason != test.wantReason {
					t.Fatalf("got %v, want %s", err, test.wantReason)
				}
			}
			for _, mutation := range []string{"CreateStack", "PutObject", "GetAuthorizationToken", "CreateChangeSet", "ExecuteChangeSet"} {
				if cloud.calls[mutation] != 0 {
					t.Fatalf("joining bootstrap repeated work: %s", mutation)
				}
			}
		})
	}
}

func TestBrowserCompletionRejectsCompleteInstallationWithoutLegacyFallback(t *testing.T) {
	c := &bootstrapCloud{release: testNew}
	for _, id := range []string{"release", "another", "another-bootstrap"} {
		stack := &cfntypes.Stack{Tags: []cfntypes.Tag{{Key: aws.String("mar:release-id"), Value: aws.String(id)}}}
		if err := c.validateCompletion(context.Background(), stack, testNew); err == nil {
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

func TestBrowserCompletionJoinPreservesEndpointsAndReportsRollback(t *testing.T) {
	for _, scenario := range []string{"ManagementUrl", "WebhookUrl", "ManagementAuthTable", "rollback", "early rollback", "early drift", "output-free", "failed join", "early failed join", "stable"} {
		t.Run(scenario, func(t *testing.T) {
			useFastStackPoll(t)
			b := testBundle()
			b.BootstrapTemplate = b.ApplicationTemplate
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, createdRelease: b.ID(), applicationRelease: b.ID(), applicationTemplateURL: "https://bucket/bootstrap.json", applicationParameters: map[string]string{"ArtifactsBucket": "bucket", "ImageRepositoryName": "images"}}
			reads := 0
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.ParseForm()
				action := r.Form.Get("Action")
				if action == "DescribeChangeSet" {
					fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><ChangeSetId>native-completion</ChangeSetId><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1</StackId><Status>CREATE_COMPLETE</Status><ExecutionStatus>EXECUTE_IN_PROGRESS</ExecutionStatus><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags></DescribeChangeSetResult></DescribeChangeSetResponse>`, b.ID())
					return
				}
				if action == "DescribeStacks" && strings.Contains(r.Form.Get("StackName"), "MultiAgentReviewer") {
					reads++
					rec := httptest.NewRecorder()
					cloud.ServeHTTP(rec, r)
					text := strings.Replace(rec.Body.String(), "</Outputs>", "<member><OutputKey>ReleaseID</OutputKey><OutputValue>"+b.ID()+"</OutputValue></member></Outputs>", 1)
					if scenario == "output-free" && reads < 5 {
						a, z := strings.Index(text, "<Outputs>"), strings.Index(text, "</Outputs>")
						text = text[:a] + "<Outputs>" + text[z:]
					}
					if scenario == "early drift" && reads >= 4 {
						text = strings.ReplaceAll(text, "https://workspace.example", "https://changed.example")
					}
					if reads < 5 && !((scenario == "early rollback" || scenario == "early failed join") && reads >= func() int {
						if scenario == "early failed join" {
							return 2
						}
						return 3
					}()) {
						text = strings.Replace(text, "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>UPDATE_IN_PROGRESS</StackStatus><ChangeSetId>native-completion</ChangeSetId>", 1)
					} else if scenario == "failed join" || scenario == "early failed join" {
						text = strings.Replace(text, "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>UPDATE_ROLLBACK_FAILED</StackStatus>", 1)
					} else if scenario == "rollback" || scenario == "early rollback" {
						text = strings.Replace(text, "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>UPDATE_ROLLBACK_COMPLETE</StackStatus>", 1)
					} else {
						text = strings.Replace(text, "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>UPDATE_COMPLETE</StackStatus>", 1)
						text = strings.ReplaceAll(text, "<OutputValue>bootstrap</OutputValue>", "<OutputValue>complete</OutputValue>")
						if scenario != "stable" && scenario != "early drift" && scenario != "output-free" {
							start := strings.Index(text, "<OutputKey>"+scenario+"</OutputKey>")
							if start < 0 {
								t.Fatalf("fixture missing %s output", scenario)
							}
							at := start + strings.Index(text[start:], "<OutputValue>") + len("<OutputValue>")
							end := at + strings.Index(text[at:], "</OutputValue>")
							text = text[:at] + "changed-permanent-binding" + text[end:]
						}
					}
					w.Header().Set("Content-Type", "text/xml")
					fmt.Fprint(w, text)
					return
				}
				cloud.ServeHTTP(w, r)
			}))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := BrowserPhase(ctx, b, Options{Account: "123456789012", Region: "us-east-1"}, false)
			want := "bootstrap_endpoint_changed"
			if scenario == "rollback" || scenario == "early rollback" {
				want = "stack_rolled_back"
			}
			if scenario == "output-free" {
				want = "bootstrap_baseline_missing"
			}
			if scenario == "failed join" || scenario == "early failed join" {
				want = "stack_failed_state"
			}
			var typed *Error
			if scenario == "stable" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.As(err, &typed) || typed.Reason != want {
				t.Fatalf("join must report %s: %v", want, err)
			}
			for _, mutation := range []string{"CreateChangeSet", "ExecuteChangeSet", "PutObject", "GetAuthorizationToken"} {
				if cloud.calls[mutation] != 0 {
					t.Fatalf("join silently retried/mutated: %v", cloud.calls)
				}
			}
		})
	}
}

func TestBrowserAttachmentTargetsMustBeNewApplicationSecrets(t *testing.T) {
	for _, tc := range []struct {
		name, bootstrapType, bootstrapWriter         string
		binding                                      any
		allowed, noBootstrap, noAttachment, rotation bool
	}{
		{name: "direct Ref to new secret", binding: map[string]any{"Ref": "NewSecret"}, allowed: true},
		{name: "no bootstrap external attachment", binding: "external-secret", noBootstrap: true},
		{name: "no bootstrap local new secret", binding: map[string]any{"Ref": "NewSecret"}, noBootstrap: true, allowed: true},
		{name: "bootstrap external attachment only", bootstrapWriter: "AWS::SecretsManager::SecretTargetAttachment", noAttachment: true},
		{name: "bootstrap rotation only", bootstrapWriter: "AWS::SecretsManager::RotationSchedule", noAttachment: true},
		{name: "application rotation with bootstrap", rotation: true, noAttachment: true},
		{name: "application rotation without bootstrap", rotation: true, noAttachment: true, noBootstrap: true},
		{name: "external secret name", binding: "external-secret"},
		{name: "parameter Ref", binding: map[string]any{"Ref": "GitHubAppId"}},
		{name: "non-secret resource", binding: map[string]any{"Ref": "Task"}},
		{name: "unproven intrinsic", binding: map[string]any{"Fn::GetAtt": []string{"NewSecret", "Arn"}}},
		{name: "extra Ref keys", binding: map[string]any{"Ref": "NewSecret", "extra": "key"}},
		{name: "missing SecretId"},
		{name: "existing bootstrap secret", binding: map[string]any{"Ref": "NewSecret"}, bootstrapType: "AWS::SecretsManager::Secret"},
		{name: "existing bootstrap logical ID", binding: map[string]any{"Ref": "NewSecret"}, bootstrapType: "AWS::S3::Bucket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := testBundle()
			var app, boot map[string]any
			if err := json.Unmarshal(b.ApplicationTemplate, &app); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(applicationTemplate(releaseParameters), &boot); err != nil {
				t.Fatal(err)
			}
			resources := app["Resources"].(map[string]any)
			resources["NewSecret"] = map[string]any{"Type": "AWS::SecretsManager::Secret"}
			properties := map[string]any{}
			if tc.binding != nil {
				properties["SecretId"] = tc.binding
			}
			if !tc.noAttachment {
				resources["NewAttachment"] = map[string]any{"Type": "AWS::SecretsManager::SecretTargetAttachment", "Properties": properties}
			}
			if tc.rotation {
				resources["Rotation"] = map[string]any{"Type": "AWS::SecretsManager::RotationSchedule", "Properties": map[string]any{"SecretId": "external-secret"}}
			}
			if tc.bootstrapWriter != "" {
				boot["Resources"].(map[string]any)["Writer"] = map[string]any{"Type": tc.bootstrapWriter, "Properties": map[string]any{"SecretId": "external-secret"}}
			}
			if tc.bootstrapType != "" {
				boot["Resources"].(map[string]any)["NewSecret"] = map[string]any{"Type": tc.bootstrapType}
			}
			b.ApplicationTemplate, _ = json.Marshal(app)
			if !tc.noBootstrap {
				b.BootstrapTemplate, _ = json.Marshal(boot)
			}
			if tc.bootstrapType != "" {
				// This inventory is legitimate; only the attachment target proof fails.
				f := newUpdateCloud()
				setup := f.bootstrap()
				setup.template = b.BootstrapTemplate
				setup.resources = &bootstrapResources{resources: []cfntypes.StackResourceSummary{
					{LogicalResourceId: aws.String("Task"), ResourceType: aws.String("AWS::ECS::TaskDefinition")},
					{LogicalResourceId: aws.String("NewSecret"), ResourceType: aws.String(tc.bootstrapType)},
				}}
				if err := setup.validateCompletion(context.Background(), f.stack, testNew); err != nil {
					t.Fatalf("declared bootstrap inventory rejected: %v", err)
				}
			}
			raw, _ := json.Marshal(b)
			_, decodeErr := DecodeBundle(raw)
			requests := 0
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				http.Error(w, "stop at first local AWS request", http.StatusBadRequest)
			}))
			err := BrowserPhase(context.Background(), b, Options{Account: "123456789012", Region: "us-east-1"}, tc.bootstrapWriter != "")
			var typed *Error
			if tc.allowed {
				if decodeErr != nil || requests == 0 || errors.As(err, &typed) && typed.Reason == "release_invalid" {
					t.Fatalf("valid attachment rejected before AWS boundary: decode=%v browser=%v requests=%d", decodeErr, err, requests)
				}
			} else if !errors.As(decodeErr, &typed) || typed.Reason != "release_invalid" || !errors.As(err, &typed) || typed.Reason != "release_invalid" || requests != 0 {
				t.Fatalf("unproven attachment reached AWS: decode=%v browser=%v requests=%d", decodeErr, err, requests)
			}
		})
	}
}
