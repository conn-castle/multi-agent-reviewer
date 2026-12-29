package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/cfnstack"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// releaseParameters are the application-template parameter names declared in
// infrastructure/lib/release.ts (releaseParameter for each image and Lambda package).
var releaseParameters = []string{"ReleaseID", "ArtifactsBucket", "ImageRepositoryName", "TrustedDigest", "CodexDigest", "ClaudeDigest", "AntigravityDigest", "GrokDigest", "MuseDigest", "ManagementCode", "WebhookCode", "ReviewStatusCode", "ReviewRecorderCode", "GitHubAppId", "GitHubInstallationId"}

func applicationTemplate(parameters []string) json.RawMessage {
	declared := map[string]any{}
	for _, name := range parameters {
		declared[name] = map[string]string{"Type": "String"}
	}
	declared["ReleaseID"] = map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}
	if _, ok := declared["CatalogURL"]; ok {
		declared["CatalogURL"] = map[string]string{"Type": "String", "Default": "https://multiagentreviewer.com/api/releases"}
	}
	raw, _ := json.Marshal(map[string]any{"Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Parameters": declared, "Resources": map[string]any{"Task": map[string]string{"Type": "AWS::ECS::TaskDefinition"}}})
	return raw
}

// testArchives stand in for the Lambda packages the release worker carries.
var testArchives = LambdaArchives{"management": []byte("management zip"), "webhook": []byte("webhook zip"), "review-status": []byte("status zip"), "review-recorder": []byte("recorder zip")}

func testBundle() Bundle {
	b := Bundle{LambdaCode: map[string]CodeIdentity{}, Schema: strings.Repeat("a", 64), NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: EmbeddedNativeRecipe(), NativeRecipe: EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v0.1.0-test", Images: map[string]string{}, AssetsTemplate: json.RawMessage(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`), ApplicationTemplate: applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL"))}
	b.BootstrapTemplate = b.ApplicationTemplate
	b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL"})
	for _, target := range Targets {
		b.Images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
	}
	for _, target := range NativeTargets {
		b.PreparedImages[target] = "sha256:" + strings.Repeat("a", 64)
	}
	for name, raw := range testArchives {
		b.LambdaCode[name] = IdentifyCode(raw)
	}
	return b
}

// An installed release decodes and re-marshals the incoming bundle before
// checking its ID during an update. Keep the field order and JSON tags of the
// first release with Lambda packages in this test; installations of earlier
// releases need the operator migration instead.
func TestBundleIDMatchesFirstZipRelease(t *testing.T) {
	type firstZipBundle struct {
		NativeWorkerSHA string            `json:"native_worker_sha256"`
		NativeTools     NativeRecipe      `json:"native_tools"`
		NativeRecipe    string            `json:"native_recipe"`
		PreparedImages  map[string]string `json:"prepared_images"`
		Version         string            `json:"version"`
		Images          map[string]string `json:"images"`
		LambdaCode      map[string]struct {
			SHA256 string `json:"sha256"`
			Bytes  int64  `json:"bytes"`
		} `json:"lambda_code"`
		AssetsTemplate      json.RawMessage `json:"assets_template"`
		ApplicationTemplate json.RawMessage `json:"application_template"`
		BootstrapTemplate   json.RawMessage `json:"bootstrap_template"`
		LifecycleTemplate   json.RawMessage `json:"lifecycle_template"`
		Schema              string          `json:"schema"`
	}
	b := testBundle()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBundle(raw); err != nil {
		t.Fatalf("invalid release fixture: %v", err)
	}
	var previous firstZipBundle
	if err := json.Unmarshal(raw, &previous); err != nil {
		t.Fatalf("the first ZIP release cannot decode the bundle: %v", err)
	}
	raw, err = json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprintf("%x", sha256.Sum256(raw)), b.ID(); got != want {
		t.Fatalf("the first ZIP release computes bundle ID %s, current release computes %s", got, want)
	}
}

func TestBundleRejectsIncompleteOrMutableRelease(t *testing.T) {
	cases := map[string]func(*Bundle){
		"missing image":          func(b *Bundle) { delete(b.Images, "grok") },
		"missing Lambda package": func(b *Bundle) { delete(b.LambdaCode, "webhook") },
		"unknown Lambda package": func(b *Bundle) { b.LambdaCode["other"] = b.LambdaCode["webhook"] },
		"Lambda package digest":  func(b *Bundle) { b.LambdaCode["webhook"] = CodeIdentity{SHA256: "abc", Bytes: 1} },
		"Lambda package size":    func(b *Bundle) { b.LambdaCode["webhook"] = CodeIdentity{SHA256: strings.Repeat("a", 64)} },
		"undeclared Lambda package parameter": func(b *Bundle) {
			b.ApplicationTemplate = applicationTemplate(slices.DeleteFunc(append(slices.Clone(releaseParameters), "CatalogURL"), func(name string) bool { return name == "WebhookCode" }))
		},
		"extra image": func(b *Bundle) { b.Images["other"] = b.Images["grok"] },
		"tag and digest": func(b *Bundle) {
			b.Images["grok"] = "public.ecr.aws/example/mar/grok:v1@sha256:" + strings.Repeat("a", 64)
		},
		"mixed alias":      func(b *Bundle) { b.Images["grok"] = "public.ecr.aws/other/mar/grok@sha256:" + strings.Repeat("a", 64) },
		"wrong repository": func(b *Bundle) { b.Images["grok"] = b.Images["codex"] },
		"uppercase alias": func(b *Bundle) {
			b.Images["grok"] = "public.ecr.aws/Example/mar/grok@sha256:" + strings.Repeat("a", 64)
		},
		"old registry":                func(b *Bundle) { b.Images["grok"] = "ghcr.io/example/mar/grok@sha256:" + strings.Repeat("a", 64) },
		"mutable tag":                 func(b *Bundle) { b.Images["grok"] = "ghcr.io/example/grok:latest" },
		"other registry":              func(b *Bundle) { b.Images["grok"] = "evil.example/grok@sha256:" + strings.Repeat("a", 64) },
		"missing lifecycle":           func(b *Bundle) { b.LifecycleTemplate = nil },
		"missing bootstrap":           func(b *Bundle) { b.BootstrapTemplate = nil },
		"missing catalog":             func(b *Bundle) { b.LifecycleTemplate = applicationTemplate(nil) },
		"missing application catalog": func(b *Bundle) { b.ApplicationTemplate = applicationTemplate(releaseParameters) },
		"missing bootstrap catalog":   func(b *Bundle) { b.BootstrapTemplate = applicationTemplate(releaseParameters) },
		"empty template":              func(b *Bundle) { b.ApplicationTemplate = json.RawMessage(`{}`) },
		"invalid bootstrap":           func(b *Bundle) { b.BootstrapTemplate = json.RawMessage(`{}`) },
		"unversioned":                 func(b *Bundle) { b.Version = "latest" },
		"undeclared digest parameter": func(b *Bundle) {
			b.ApplicationTemplate = applicationTemplate(slices.DeleteFunc(append(slices.Clone(releaseParameters), "CatalogURL"), func(name string) bool { return name == "GrokDigest" }))
		},
		"undeclared bootstrap digest parameter": func(b *Bundle) {
			b.BootstrapTemplate = applicationTemplate(slices.DeleteFunc(append(slices.Clone(releaseParameters), "CatalogURL"), func(name string) bool { return name == "GrokDigest" }))
		},
	}
	for label, change := range cases {
		t.Run(label, func(t *testing.T) {
			b := testBundle()
			change(&b)
			raw, _ := json.Marshal(b)
			var typed *Error
			if _, err := DecodeBundle(raw); !errors.As(err, &typed) || typed.Reason != "release_invalid" {
				t.Fatalf("invalid release accepted or unclassified: %v", err)
			}
			if label == "missing application catalog" || label == "missing bootstrap catalog" {
				template := strings.Fields(label)[1]
				if want := "release " + template + " template does not declare CatalogURL"; typed.Message != want {
					t.Fatalf("missing CatalogURL rejection: %q, want %q", typed.Message, want)
				}
			}
		})
	}
	b := testBundle()
	raw, _ := json.Marshal(b)
	got, err := DecodeBundle(raw)
	if err != nil || got.ID() != b.ID() {
		t.Fatalf("valid release: %v", err)
	}
	b.Version = "v0.1.1"
	if b.ID() == got.ID() {
		t.Fatal("different release reused identity")
	}
}

func TestStackLookup(t *testing.T) {
	stack := types.Stack{
		Tags:       []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}},
		Outputs:    []types.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("assets")}},
		Parameters: []types.Parameter{releaseParameter(testNew)},
	}
	for _, stacks := range [][]types.Stack{{}, {stack}, {stack, stack}} {
		got, err := cfnstack.Describe(t.Context(), &fakeCFN{describeStacks: stacks}, "MarAssets")
		if err != nil || (got != nil) != (len(stacks) == 1) {
			t.Fatalf("%d stacks: %v, %v", len(stacks), got, err)
		}
		if got == nil {
			if cfnstack.Managed(got) || len(cfnstack.Outputs(got)) != 0 || len(cfnstack.Parameters(got)) != 0 {
				t.Fatal("missing stack supplied installation data")
			}
		} else if !cfnstack.Managed(got) || cfnstack.Outputs(got)["Bucket"] != "assets" || cfnstack.Parameters(got)["ReleaseID"] != testNew {
			t.Fatal("lost stack data")
		}
	}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Stack does not exist"}
	if got, err := cfnstack.Describe(t.Context(), &fakeCFN{describeError: denied}, "MarAssets"); got != nil || err != denied || cfnstack.Missing(err) {
		t.Fatalf("access denial lost: %v, %v", got, err)
	}
}

type fakeCFN struct {
	describeStacks []types.Stack
	stack          *types.Stack
	creates        int
	describeError  error
	createError    error
}

func (f *fakeCFN) DescribeStacks(_ context.Context, _ *cloudformation.DescribeStacksInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	if f.describeStacks != nil {
		return &cloudformation.DescribeStacksOutput{Stacks: f.describeStacks}, nil
	}
	if f.describeError != nil {
		return nil, f.describeError
	}
	if f.stack == nil {
		return nil, &smithy.GenericAPIError{Code: "ValidationError", Message: "Stack does not exist"}
	}
	return &cloudformation.DescribeStacksOutput{Stacks: []types.Stack{*f.stack}}, nil
}
func (f *fakeCFN) CreateStack(_ context.Context, in *cloudformation.CreateStackInput, _ ...func(*cloudformation.Options)) (*cloudformation.CreateStackOutput, error) {
	f.creates++
	if f.createError != nil {
		return nil, f.createError
	}
	f.stack = &types.Stack{StackName: in.StackName, Tags: in.Tags, Parameters: in.Parameters, StackStatus: types.StackStatusCreateComplete, Outputs: []types.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("created-bucket")}}}
	return &cloudformation.CreateStackOutput{}, nil
}
func (f *fakeCFN) DescribeStackEvents(context.Context, *cloudformation.DescribeStackEventsInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStackEventsOutput, error) {
	return &cloudformation.DescribeStackEventsOutput{}, nil
}

func TestStackCreationAndRepeat(t *testing.T) {
	f := &fakeCFN{}
	in := &cloudformation.CreateStackInput{StackName: aws.String("MarAssets"), TemplateBody: aws.String("template")}
	for range 2 {
		outputs, err := ensureStack(context.Background(), f, in, testOld, false)
		if err != nil || outputs["Bucket"] != "created-bucket" {
			t.Fatalf("install: %v %+v", err, outputs)
		}
	}
	if f.creates != 1 {
		t.Fatalf("repeat created %d stacks", f.creates)
	}
}

func TestStackRefusesAdoptionAndFailedDeployment(t *testing.T) {
	for _, scenario := range []string{"unowned", "failed", "describe denied"} {
		t.Run(scenario, func(t *testing.T) {
			f := &fakeCFN{stack: &types.Stack{StackName: aws.String("MarAssets"), Parameters: []types.Parameter{releaseParameter(testOld)}, StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}}}
			switch scenario {
			case "unowned":
				f.stack.Tags = nil
			case "failed":
				f.stack.StackStatus = types.StackStatusRollbackComplete
			case "describe denied":
				f.describeError = &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
			}
			if _, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, testOld, false); err == nil {
				t.Fatal("unsafe stack accepted")
			}
			if f.creates != 0 {
				t.Fatal("created resources after failed inspection")
			}
		})
	}
}

func TestStackCreateFailureIsReturned(t *testing.T) {
	denied := errors.New("IAM permission missing")
	f := &fakeCFN{createError: denied}
	_, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, testOld, false)
	if !errors.Is(err, denied) {
		t.Fatalf("lost create failure: %v", err)
	}
}

func TestImageCopyPreservesDigestAndRefusesOverwrite(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // No Docker or credential-helper executables.
	src := httptest.NewServer(registry.New())
	defer src.Close()
	dst := httptest.NewServer(registry.New())
	defer dst.Close()
	base, err := random.Image(1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := base.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Architecture, cfg.OS = "amd64", "linux"
	image, err := mutate.ConfigFile(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := name.NewTag(strings.TrimPrefix(src.URL, "http://") + "/mar/test:source")
	if err = remote.Write(source, image); err != nil {
		t.Fatal(err)
	}
	digest, _ := image.Digest()
	loaded, err := readImage(context.Background(), source.Context().Digest(digest.String()).Name(), authn.Anonymous)
	if err != nil {
		t.Fatal(err)
	}
	destination := strings.TrimPrefix(dst.URL, "http://") + "/mar/test:v0.1.0"
	for range 2 {
		if err = copyImage(context.Background(), loaded, destination, authn.Anonymous); err != nil {
			t.Fatal(err)
		}
	}
	changed, _ := mutate.ConfigFile(empty.Image, &v1.ConfigFile{Architecture: "amd64", OS: "linux", Author: "different release"})
	if err = copyImage(context.Background(), changed, destination, authn.Anonymous); err == nil {
		t.Fatal("overwrote existing image")
	}
	ref, _ := name.NewTag(destination)
	actual, err := remote.Head(ref)
	if err != nil || actual.Digest != digest {
		t.Fatalf("stored digest changed: %v", err)
	}
}

func TestRegistryErrorsDoNotLeak(t *testing.T) {
	err := registryError("image_copy_failed", "destination", "copy_image", "copy", errors.New("https://registry/blob?token=super-secret"))
	if strings.Contains(err.Error(), "super-secret") {
		t.Fatal("leaked signed URL")
	}
}

func TestDestinationMustBeExplicitBeforeAWSAccess(t *testing.T) {
	for _, opts := range []Options{{}, {Account: "123"}, {Account: "123456789012", Region: "../other"}} {
		if _, err := AWSConfig(context.Background(), opts); err == nil {
			t.Fatal("invalid destination accepted")
		}
	}
}

func TestAWSPreflightStopsWrongAccountAndLowQuotaBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name, quota, want string
		wrongAccount      bool
	}{
		{name: "wrong_account", quota: `{"AccountLimit":{"UnreservedConcurrentExecutions":10}}`, want: "does not match", wrongAccount: true},
		{name: "below_ten", quota: `{"AccountLimit":{"ConcurrentExecutions":1000,"UnreservedConcurrentExecutions":9}}`, want: "Lambda needs at least 10"},
		{name: "unknown", quota: `{"AccountLimit":{"ConcurrentExecutions":1000}}`, want: "Lambda needs at least 10"},
		{name: "missing", quota: `{}`, want: "Lambda needs at least 10"},
		{name: "denied", quota: `denied`, want: "Lambda concurrency could not be checked"},
		{name: "ten_passes", quota: `{"AccountLimit":{"ConcurrentExecutions":10,"UnreservedConcurrentExecutions":10}}`, want: "create stack"},
	} {
		wrongAccount := tc.wrongAccount
		t.Run(tc.name, func(t *testing.T) {
			var mutations, cloudCalls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "account-settings") {
					cloudCalls++
					w.Header().Set("Content-Type", "application/json")
					if tc.quota == "denied" {
						w.WriteHeader(403)
						fmt.Fprint(w, `{"Type":"AccessDeniedException","message":"private"}`)
					} else {
						fmt.Fprint(w, tc.quota)
					}
					return
				}
				if r.Header.Get("X-Amz-Target") == "SpencerFrontendService.GetAuthorizationToken" {
					w.WriteHeader(403)
					return
				}
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "text/xml")
				switch r.Form.Get("Action") {
				case "GetCallerIdentity":
					fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:user/test</Arn><UserId>test</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
				case "DescribeStacks":
					cloudCalls++
					w.WriteHeader(400)
					fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
				default:
					mutations++
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			for key, value := range map[string]string{
				"AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "",
				"AWS_PROFILE": "", "AWS_CONFIG_FILE": t.TempDir() + "/missing", "AWS_SHARED_CREDENTIALS_FILE": t.TempDir() + "/missing",
				"AWS_ENDPOINT_URL_ECR_PUBLIC": server.URL, "AWS_ENDPOINT_URL_STS": server.URL, "AWS_ENDPOINT_URL_CLOUDFORMATION": server.URL, "AWS_ENDPOINT_URL_LAMBDA": server.URL,
			} {
				t.Setenv(key, value)
			}
			account := "123456789012"
			if wrongAccount {
				account = "999999999999"
			}
			b := testBundle()
			b.BootstrapTemplate = b.ApplicationTemplate
			err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: account, Region: "us-east-1"}, true)
			want := tc.want
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %q: %v", want, err)
			}
			if mutations != map[bool]int{true: 1, false: 0}[tc.name == "ten_passes"] || (wrongAccount && cloudCalls != 0) {
				t.Fatalf("preflight performed unexpected calls: mutations=%d cloud=%d", mutations, cloudCalls)
			}
		})
	}
}

func TestApplicationOutputsRequireManagementURL(t *testing.T) {
	if err := requiredApplicationOutputs(map[string]string{}); err == nil || !strings.Contains(err.Error(), "management URL") {
		t.Fatalf("missing management URL accepted: %v", err)
	}
	if err := requiredApplicationOutputs(map[string]string{"ManagementUrl": "https://workspace.example"}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallSubmitsExactlyTheReleaseTemplateParameters(t *testing.T) {
	b := testBundle()
	storage, err := applicationStorageParameters(nil, map[string]string{"Bucket": "bucket", "RepositoryName": "images"})
	if err != nil {
		t.Fatal(err)
	}
	submitted := map[string]string{}
	for _, p := range append(append(storage, ReleaseParameters(b)...), releaseParameter(b.ID())) {
		submitted[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	for _, name := range releaseParameters {
		if _, ok := submitted[name]; !ok && name != "GitHubAppId" && name != "GitHubInstallationId" {
			t.Errorf("install does not submit release parameter %s", name)
		}
	}
	if len(submitted) != len(releaseParameters)-2 {
		t.Fatalf("install submits parameters the release template does not declare: %v", submitted)
	}
	if submitted["GrokDigest"] != "sha256:"+strings.Repeat("a", 64) || submitted["ReviewStatusCode"] != b.LambdaCode["review-status"].SHA256 {
		t.Fatalf("artifact parameter values: %q %q", submitted["GrokDigest"], submitted["ReviewStatusCode"])
	}
	if !slices.Equal(slices.Sorted(slices.Values(applicationParameterKeys())), slices.Sorted(slices.Values(releaseParameters))) {
		t.Fatalf("release validation keys differ from the template contract: %v", applicationParameterKeys())
	}
}

// fakeAWS serves the STS, Lambda, CloudFormation, ECR and S3 calls Install
// makes, recording every call by action. The application stack is created
// complete with its required outputs; putStatus makes the template upload fail.
type fakeAWS struct {
	t                       *testing.T
	calls                   map[string]int
	assetOutputs            map[string]string
	ecrToken                string
	createdRelease          string
	lifecycleRelease        string
	lifecycleParameters     map[string]string
	lifecycleCatalogDefault string
	putStatus               int
	// Recorded template upload and application stack submission.
	putPath, putOwner             string
	lambdaCode                    []string
	applicationRelease            string
	applicationTemplateURL        string
	applicationParameters         map[string]string
	applicationPreviousParameters map[string]bool
	applicationParameterOrder     []string
	plannedTemplateURL            string
	applicationUpdated            bool
}

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "account-settings") {
		f.calls["GetAccountSettings"]++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"AccountLimit":{"ConcurrentExecutions":1000,"UnreservedConcurrentExecutions":900}}`)
		return
	}
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/bucket/lambda-code/") {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("If-None-Match") != "*" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != "123456789012" {
			f.t.Errorf("Lambda package write is not a conditional write to the owned bucket: %v %v", r.Header, err)
		}
		f.lambdaCode = append(f.lambdaCode, r.URL.Path+" "+string(body))
		return
	}
	if r.Method == http.MethodPut {
		f.calls["PutObject"]++
		if strings.HasPrefix(r.URL.Path, "/bucket/releases/") {
			for _, name := range []string{"x-amz-object-lock-mode", "x-amz-object-lock-retain-until-date"} {
				if r.Header.Get(name) != "" {
					f.t.Errorf("application template request must use bucket-default retention, got %s", name)
				}
			}
			body, err := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			for name, want := range map[string]string{
				"x-amz-sdk-checksum-algorithm": "SHA256",
				"x-amz-checksum-sha256":        base64.StdEncoding.EncodeToString(sum[:]),
			} {
				if err != nil || r.Header.Get(name) != want || !strings.Contains(r.Header.Get("Authorization"), name) {
					f.t.Errorf("application template request did not sign %s=%q (read error %v)", name, want, err)
				}
			}
		}
		_, _ = io.Copy(io.Discard, r.Body)
		f.putPath, f.putOwner = r.URL.Path, r.Header.Get("X-Amz-Expected-Bucket-Owner")
		if f.putStatus != 0 && strings.Contains(r.URL.Path, "/releases/") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(f.putStatus)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>raw s3 service text</Message><RequestId>S3REQ1</RequestId></Error>`)
			return
		}
		w.Header().Set("ETag", `"etag"`)
		return
	}
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		if target == "SpencerFrontendService.GetAuthorizationToken" {
			f.calls["PublicAuthorization"]++
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			fmt.Fprintf(w, `{"authorizationData":{"authorizationToken":%q}}`, base64.StdEncoding.EncodeToString([]byte("AWS:public-test")))
			return
		}
		f.calls[target[strings.LastIndex(target, ".")+1:]]++
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q,"proxyEndpoint":"https://registry.invalid"}]}`, f.ecrToken)
		return
	}
	_ = r.ParseForm()
	action := r.Form.Get("Action")
	f.calls[action]++
	w.Header().Set("Content-Type", "text/xml")
	const ns = ` xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"`
	release := func() string {
		for i := 1; r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) != ""; i++ {
			if r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) == "ReleaseID" {
				return r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
			}
		}
		return ""
	}
	notFound := func() {
		w.WriteHeader(400)
		fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
	}
	describe := func(name, release string, outputs map[string]string) {
		var rendered strings.Builder
		fmt.Fprintf(&rendered, `<member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member>`, release)
		for key, value := range outputs {
			if key != "ReleaseID" {
				fmt.Fprintf(&rendered, `<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>`, key, value)
			}
		}
		status, stamp, parameters := "CREATE_COMPLETE", "", ""
		if name == "MultiAgentReviewer" {
			if f.applicationUpdated {
				status, stamp = "UPDATE_COMPLETE", "<LastUpdatedTime>2026-09-23T00:00:00Z</LastUpdatedTime>"
			}
		}
		var nativeParameters map[string]string
		switch name {
		case "MultiAgentReviewer":
			nativeParameters = f.applicationParameters
		case "MultiAgentReviewerLifecycle":
			nativeParameters = f.lifecycleParameters
		}

		if name == "MultiAgentReviewerLifecycle" && f.lifecycleCatalogDefault != "" {
			if _, present := nativeParameters["CatalogURL"]; !present {
				parameters += fmt.Sprintf("<member><ParameterKey>CatalogURL</ParameterKey><ParameterValue>%s</ParameterValue></member>", f.lifecycleCatalogDefault)
			}
		}
		for key, value := range nativeParameters {
			if key != "ReleaseID" {
				parameters += fmt.Sprintf("<member><ParameterKey>%s</ParameterKey><ParameterValue>%s</ParameterValue></member>", key, value)
			}
		}
		fmt.Fprintf(w, `<DescribeStacksResponse%s><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/1</StackId><StackStatus>%s</StackStatus><CreationTime>2026-09-22T00:00:00Z</CreationTime>%s<Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member>%s</Parameters><Outputs>%s</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, ns, name, name, status, stamp, release, parameters, rendered.String())
	}
	switch action {
	case "GetCallerIdentity":
		fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:user/test</Arn><UserId>test</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	case "CreateChangeSet":
		f.plannedTemplateURL = r.Form.Get("TemplateURL")
		if r.Form.Get("UsePreviousTemplate") == "true" {
			f.plannedTemplateURL = f.applicationTemplateURL
		}
		if release() != f.applicationRelease {
			f.t.Error("bootstrap completion changed release identity")
		}
		previous := f.applicationParameters
		f.applicationParameters = map[string]string{}
		f.applicationPreviousParameters = map[string]bool{}
		for i := 1; r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) != ""; i++ {
			key := r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))
			if r.Form.Get(fmt.Sprintf("Parameters.member.%d.UsePreviousValue", i)) == "true" {
				f.applicationPreviousParameters[key] = true
				f.applicationParameters[key] = previous[key]
			} else {
				f.applicationParameters[key] = r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
			}
		}
		fmt.Fprint(w, `<CreateChangeSetResponse><CreateChangeSetResult><Id>native-completion</Id></CreateChangeSetResult></CreateChangeSetResponse>`)
	case "DescribeChangeSet":
		fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1</StackId><ChangeSetId>native-completion</ChangeSetId><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Status>CREATE_COMPLETE</Status><ExecutionStatus>AVAILABLE</ExecutionStatus></DescribeChangeSetResult></DescribeChangeSetResponse>`, f.applicationRelease)
	case "ListStackResources":
		fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><LogicalResourceId>Task</LogicalResourceId><ResourceType>AWS::ECS::TaskDefinition</ResourceType><PhysicalResourceId>same-task</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`)
	case "ExecuteChangeSet":
		if r.Form.Get("ChangeSetName") != "native-completion" {
			f.t.Error("completion did not pin native change set")
		}
		f.applicationUpdated, f.applicationTemplateURL = true, f.plannedTemplateURL
		fmt.Fprint(w, `<ExecuteChangeSetResponse><ExecuteChangeSetResult/></ExecuteChangeSetResponse>`)
	case "CreateStack":
		if r.Form.Get("StackName") == "MarAssets" && r.Form.Get("RoleARN") != "" {
			f.t.Error("fresh Assets stack must use the browser installer caller's credentials")
		}
		if r.Form.Get("Tags.member.1.Key") != "mar:managed-by" || r.Form.Get("Tags.member.1.Value") != "mar" || r.Form.Get("Tags.member.2.Key") != "" {
			f.t.Error("new stack must have only the fixed managed-by tag")
		}
		name := r.Form.Get("StackName")
		switch name {
		case "MarAssets":
			f.createdRelease = release()
		case "MultiAgentReviewerLifecycle":
			f.lifecycleRelease = release()
			f.lifecycleParameters = map[string]string{}
			for i := 1; r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) != ""; i++ {
				f.lifecycleParameters[r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))] = r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
			}
		case "MultiAgentReviewer":
			f.applicationRelease, f.applicationTemplateURL = release(), r.Form.Get("TemplateURL")
			f.applicationParameters = map[string]string{}
			for i := 1; r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) != ""; i++ {
				key := r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))
				f.applicationParameters[key] = r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
				f.applicationParameterOrder = append(f.applicationParameterOrder, key)
			}
		default:
			f.t.Errorf("unexpected stack creation %s", name)
		}
		fmt.Fprintf(w, `<CreateStackResponse%s><CreateStackResult><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/1</StackId></CreateStackResult></CreateStackResponse>`, ns, name)
	case "DescribeStacks":
		name := r.Form.Get("StackName")
		switch {
		case f.lifecycleRelease != "" && (name == "MultiAgentReviewerLifecycle" || strings.Contains(name, "stack/MultiAgentReviewerLifecycle/")):
			describe("MultiAgentReviewerLifecycle", f.lifecycleRelease, map[string]string{"ReleaseID": f.lifecycleRelease})
		case f.createdRelease != "" && (name == "MarAssets" || strings.Contains(name, "stack/MarAssets/")):
			describe("MarAssets", f.createdRelease, f.assetOutputs)
		case f.applicationRelease != "" && (name == "MultiAgentReviewer" || strings.Contains(name, "stack/MultiAgentReviewer/")):
			outputs := map[string]string{"ManagementUrl": "https://workspace.example", "WebhookUrl": "https://webhook.example", "ManagementAuthTable": "auth-table", "InstallPhase": "bootstrap"}
			if !strings.HasSuffix(f.applicationTemplateURL, "/bootstrap.json") {
				delete(outputs, "InstallPhase")
			}
			describe("MultiAgentReviewer", f.applicationRelease, outputs)
		default:
			notFound()
		}
	default:
		f.t.Errorf("unexpected AWS mutation %q", action)
		w.WriteHeader(400)
	}
}

// useAWS points the AWS SDK at cloud with static test credentials.
func useAWS(t *testing.T, cloud http.Handler) {
	t.Helper()
	server := httptest.NewServer(cloud)
	t.Cleanup(server.Close)
	for key, value := range map[string]string{
		"AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "",
		"AWS_PROFILE": "", "AWS_CONFIG_FILE": t.TempDir() + "/missing", "AWS_SHARED_CREDENTIALS_FILE": t.TempDir() + "/missing",
		"AWS_ENDPOINT_URL_STS": server.URL, "AWS_ENDPOINT_URL_CLOUDFORMATION": server.URL, "AWS_ENDPOINT_URL_LAMBDA": server.URL,
		"AWS_ENDPOINT_URL_ECR_PUBLIC": server.URL, "AWS_ENDPOINT_URL_ECR": server.URL, "AWS_ENDPOINT_URL_S3": server.URL,
	} {
		t.Setenv(key, value)
	}
}

// ecrHost is the fixed destination registry host BrowserPhase derives for the
// test account and region.
const ecrHost = "123456789012.dkr.ecr.us-east-1.amazonaws.com"

// routeDestination sends Install's destination ECR registry calls to a local
// registry serving handler, for the rest of the test.
func routeDestination(t *testing.T, handler http.Handler) {
	t.Helper()
	dst := httptest.NewServer(handler)
	t.Cleanup(dst.Close)
	host := strings.TrimPrefix(dst.URL, "http://")
	previous := registryTransport
	registryTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == ecrHost {
			r = r.Clone(r.Context())
			r.URL.Scheme, r.URL.Host, r.Host = "http", host, host
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	t.Cleanup(func() { registryTransport = previous })
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// localRelease returns a bundle whose eight images are one linux/amd64 image
// in a local registry, so Install can pass its image preflight offline.
func localRelease(t *testing.T) Bundle {
	t.Helper()
	t.Setenv("PATH", t.TempDir()) // No Docker or credential-helper executables.
	src := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(src.Close)
	base, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := base.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Architecture, cfg.OS = "amd64", "linux"
	image, err := mutate.ConfigFile(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(strings.TrimPrefix(src.URL, "http://") + "/mar/release:source")
	if err = remote.Write(tag, image); err != nil {
		t.Fatal(err)
	}
	digest, _ := image.Digest()
	b := testBundle()
	b.BootstrapTemplate = b.ApplicationTemplate
	for _, target := range Targets {
		b.Images[target] = tag.Context().Digest(digest.String()).Name()
	}
	return b
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, "install")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func logRecords(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if line == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("non-JSON log line %q", line)
		}
		if record["msg"] == msg {
			records = append(records, record)
		}
	}
	return records
}

func TestInstallStopsAfterPreflightBeforeUnsafeWrites(t *testing.T) {
	uri := "123456789012.dkr.ecr.us-east-1.amazonaws.com/images"
	for _, test := range []struct {
		name, reason, token string
		outputs             map[string]string
		creates, ecrCalls   int
	}{
		{name: "asset output missing", reason: "asset_outputs_missing", creates: 1, outputs: map[string]string{"Bucket": "bucket", "RepositoryName": "images"}},
		{name: "repository in another account", reason: "ecr_destination_mismatch", creates: 1, outputs: map[string]string{"Bucket": "bucket", "RepositoryName": "images", "RepositoryUri": "999999999999.dkr.ecr.us-east-1.amazonaws.com/images"}},
		{name: "ECR token not base64", reason: "native_tool_preparation_failed", creates: 1, ecrCalls: 1, token: "%%%", outputs: map[string]string{"Bucket": "bucket", "RepositoryName": "images", "RepositoryUri": uri}},
		{name: "ECR token for another user", reason: "native_tool_preparation_failed", creates: 1, ecrCalls: 1, token: base64.StdEncoding.EncodeToString([]byte("admin:password")), outputs: map[string]string{"Bucket": "bucket", "RepositoryName": "images", "RepositoryUri": uri}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := localRelease(t)
			logs := captureLogs(t)
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: test.outputs, ecrToken: test.token}
			useAWS(t, cloud)
			err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, true)
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != test.reason {
				t.Fatalf("want reason %s, got %v", test.reason, err)
			}
			if cloud.calls["CreateStack"] != test.creates || cloud.calls["GetAuthorizationToken"] != test.ecrCalls || cloud.calls["PutObject"] != 0 {
				t.Fatalf("unexpected calls after refusal: %v", cloud.calls)
			}
			if test.creates == 0 {
				return
			}
			if cloud.createdRelease != b.ID() {
				t.Fatal("asset stack not tagged with the release identity")
			}
			statuses := logRecords(t, logs, "stack_status")
			if len(statuses) != 1 || statuses[0]["level"] != "DEBUG" || statuses[0]["stack"] != "MarAssets" || statuses[0]["status"] != "CREATE_COMPLETE" || statuses[0]["stack_id"] != "arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/1" || statuses[0]["release_id"] != b.ID() {
				t.Fatalf("stack transition record: %v", statuses)
			}
		})
	}
}

func TestStackFailuresCarryReasonAndAllowlistedServiceMetadata(t *testing.T) {
	f := &fakeCFN{describeError: &smithy.GenericAPIError{Code: "AccessDenied", Message: "User arn:aws:iam::1:user/secret-name is not authorized"}}
	_, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, testOld, false)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "stack_inspect_failed" || !strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "secret-name") {
		t.Fatalf("describe failure: %v", err)
	}
	f = &fakeCFN{stack: &types.Stack{StackName: aws.String("MarAssets"), StackId: aws.String("stack-id"), Parameters: []types.Parameter{releaseParameter(testOld)}, StackStatus: types.StackStatusRollbackComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}}}
	_, err = ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, testOld, false)
	if !errors.As(err, &typed) || typed.Reason != "stack_failed_state" || typed.StackID != "stack-id" {
		t.Fatalf("failed stack: %+v", err)
	}
}

// installedAssets are the asset stack outputs for the test account and region.
var installedAssets = map[string]string{"Bucket": "bucket", "RepositoryName": "images", "RepositoryUri": ecrHost + "/images"}

func TestInstallUploadsTemplateAndSubmitsApplicationStack(t *testing.T) {
	for _, tc := range []struct{ name, catalogURL, logLevel string }{
		{name: "defaults"},
		{name: "explicit", catalogURL: "https://fixture.example/releases", logLevel: "WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := localRelease(t)
			b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL", "LogLevel"))
			b.BootstrapTemplate = b.ApplicationTemplate
			b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL", "LogLevel"})
			routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
			seedPrivateProviders(t, &b)
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
			cloud.lifecycleCatalogDefault = "https://multiagentreviewer.com/api/releases"
			useAWS(t, cloud)
			originalID := b.ID()
			opts := Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache", CatalogURL: tc.catalogURL, LogLevel: tc.logLevel}
			if err := BrowserPhase(context.Background(), b, opts, true); err != nil {
				t.Fatalf("install: %v", err)
			}
			if cloud.lifecycleRelease != b.ID() || cloud.lifecycleParameters["ReleaseID"] != b.ID() || cloud.lifecycleParameters["ImageRepositoryName"] != "images" {
				t.Fatalf("initial lifecycle stack did not receive native release identity: %+v", cloud.lifecycleParameters)
			}
			if value, present := cloud.lifecycleParameters["CatalogURL"]; value != tc.catalogURL || present != (tc.catalogURL != "") {
				t.Fatalf("lifecycle create must omit an empty option: %v", cloud.lifecycleParameters)
			}
			retainedCatalog := tc.catalogURL
			if retainedCatalog == "" {
				retainedCatalog = cloud.lifecycleCatalogDefault
			}
			if cloud.applicationParameters["CatalogURL"] != retainedCatalog {
				t.Fatalf("application must use actual lifecycle catalog: %v", cloud.applicationParameters)
			}
			key := "releases/" + b.ID() + "/bootstrap.json"
			if cloud.calls["PutObject"] != 2 || cloud.putPath != "/bucket/"+key || cloud.putOwner != "123456789012" {
				t.Fatalf("template upload: calls=%v path=%s owner=%s", cloud.calls, cloud.putPath, cloud.putOwner)
			}
			if cloud.applicationTemplateURL != "https://bucket.s3.us-east-1.amazonaws.com/"+key || cloud.applicationRelease != b.ID() {
				t.Fatalf("application stack: template %s release %s", cloud.applicationTemplateURL, cloud.applicationRelease)
			}
			var want []string
			for _, name := range releaseParameters {
				if name != "GitHubAppId" && name != "GitHubInstallationId" {
					want = append(want, name)
				}
			}
			want = append(want, "CatalogURL")
			if tc.logLevel != "" {
				want = append(want, "LogLevel")
			}
			for _, parameters := range []map[string]string{cloud.applicationParameters, cloud.lifecycleParameters} {
				if level, present := parameters["LogLevel"]; level != tc.logLevel || present != (tc.logLevel != "") {
					t.Fatalf("stack create did not use the requested level or template default: %v", parameters)
				}
			}
			if !slices.Equal(slices.Sorted(slices.Values(cloud.applicationParameterOrder)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("application stack parameters %v, want exactly %v", cloud.applicationParameterOrder, want)
			}
			if cloud.applicationParameters["ArtifactsBucket"] != "bucket" || cloud.applicationParameters["ImageRepositoryName"] != "images" {
				t.Fatalf("storage parameters: %v", cloud.applicationParameters)
			}
			if b.ID() != originalID {
				t.Fatal("installation mutated original public inputs or Bundle ID")
			}
			for _, target := range NativeTargets {
				if cloud.applicationParameters[artifactParameter(target, "Digest")] != b.PreparedImages[target] {
					t.Fatalf("%s deployed its public base instead of prepared runtime", target)
				}
			}
			var staged []string
			for name, raw := range testArchives {
				staged = append(staged, "/bucket/lambda-code/"+b.LambdaCode[name].SHA256+"/"+name+".zip "+string(raw))
			}
			slices.Sort(staged)
			slices.Sort(cloud.lambdaCode)
			if !slices.Equal(cloud.lambdaCode, staged) {
				t.Fatalf("staged Lambda packages %v, want %v", cloud.lambdaCode, staged)
			}
			management := b.LambdaCode["management"].SHA256
			if cloud.applicationParameters["ManagementCode"] != management || cloud.lifecycleParameters["ControllerDigest"] != "sha256:"+management || cloud.lifecycleParameters["ArtifactsBucket"] != "bucket" {
				t.Fatalf("Lambda package parameters: %v %v", cloud.applicationParameters, cloud.lifecycleParameters)
			}
			ref, _ := name.NewDigest(b.Images["trusted"])
			if cloud.applicationParameters["TrustedDigest"] != ref.DigestStr() {
				t.Fatalf("image digest parameter: %v", cloud.applicationParameters)
			}
			// Completing bootstrap retains its catalog even if a caller supplies a
			// different option; the lifecycle controllers keep their initial environment.
			opts.CatalogURL = "https://other.example/releases"
			opts.LogLevel = "ERROR"
			if err := BrowserPhase(context.Background(), b, opts, false); err != nil {
				t.Fatalf("complete: %v", err)
			}
			if value, present := cloud.applicationParameters["CatalogURL"]; value != retainedCatalog || !present || !cloud.applicationPreviousParameters["CatalogURL"] {
				t.Fatalf("completion changed catalog configuration: %v previous=%v", cloud.applicationParameters, cloud.applicationPreviousParameters)
			}
			if value := cloud.applicationParameters["LogLevel"]; value != tc.logLevel || cloud.applicationPreviousParameters["LogLevel"] != (tc.logLevel != "") {
				t.Fatalf("completion changed the log level: %v, previous=%v", cloud.applicationParameters, cloud.applicationPreviousParameters)
			}
			if cloud.calls["CreateStack"] != 3 || cloud.calls["ExecuteChangeSet"] != 1 {
				t.Fatalf("completion recreated stacks or skipped the update: %v", cloud.calls)
			}
			// A full application can also be created from an existing prepared asset
			// cache without an application stack. Exercise that public create boundary.
			cloud.applicationRelease = ""
			cloud.applicationUpdated = false

			opts.CatalogURL = tc.catalogURL
			if err := BrowserPhase(context.Background(), b, opts, false); err != nil {
				t.Fatalf("full create: %v", err)
			}
			if value := cloud.applicationParameters["LogLevel"]; value != "ERROR" {
				t.Fatalf("full create did not seed the new application stack from the current setup input: %v", cloud.applicationParameters)
			}
			if value := cloud.applicationParameters["CatalogURL"]; value != retainedCatalog {
				t.Fatalf("full create did not retain lifecycle catalog: %v", cloud.applicationParameters)
			}
		})
	}
}

func TestBrowserPhaseFullCreateRequiresLifecycle(t *testing.T) {
	b := localRelease(t)
	b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL"))
	b.BootstrapTemplate = b.ApplicationTemplate
	b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL"})
	routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	seedPrivateProviders(t, &b)
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password")), lifecycleCatalogDefault: "https://multiagentreviewer.com/api/releases"}
	useAWS(t, cloud)
	opts := Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache"}
	if err := BrowserPhase(context.Background(), b, opts, true); err != nil {
		t.Fatal(err)
	}
	cloud.applicationRelease = ""
	cloud.lifecycleRelease = ""
	cloud.calls = map[string]int{}
	err := BrowserPhase(context.Background(), b, opts, false)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "lifecycle_catalog_unverified" || cloud.calls["CreateStack"] != 0 {
		t.Fatalf("missing required controls did not block full create: err=%v calls=%v", err, cloud.calls)
	}
}

func TestBrowserPhaseConcurrentLifecycleRetainsCatalog(t *testing.T) {
	const concurrentCatalog = "https://concurrent.example/releases"
	for _, option := range []string{"https://caller.example/releases", ""} {
		t.Run(fmt.Sprintf("option=%q", option), func(t *testing.T) {
			b := localRelease(t)
			b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL"))
			b.BootstrapTemplate = b.ApplicationTemplate
			b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL"})
			routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
			seedPrivateProviders(t, &b)
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
			interleaved := false
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				if !interleaved && r.Form.Get("Action") == "DescribeStacks" && r.Form.Get("StackName") == "MultiAgentReviewerLifecycle" {
					// The first lookup sees absence. Another same-release installer
					// creates the lifecycle before ensureStack performs its lookup.
					interleaved = true
					cloud.calls["DescribeStacks"]++
					cloud.lifecycleRelease = b.ID()
					cloud.lifecycleParameters = map[string]string{"ReleaseID": b.ID(), "CatalogURL": concurrentCatalog, "ImageRepositoryName": "images"}
					w.Header().Set("Content-Type", "text/xml")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
					return
				}
				cloud.ServeHTTP(w, r)
			}))
			if err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache", CatalogURL: option}, true); err != nil {
				t.Fatalf("concurrent lifecycle join: %v", err)
			}
			if !interleaved || cloud.applicationParameters["CatalogURL"] != concurrentCatalog {
				t.Fatalf("joined lifecycle catalog %q but application received %q (caller %q)", concurrentCatalog, cloud.applicationParameters["CatalogURL"], option)
			}
			if cloud.lifecycleParameters["CatalogURL"] != concurrentCatalog || cloud.calls["CreateStack"] != 2 || cloud.calls["CreateChangeSet"] != 0 {
				t.Fatalf("concurrent lifecycle was mutated or recreated: %v %v", cloud.lifecycleParameters, cloud.calls)
			}
		})
	}
}

func TestBrowserPhaseRetryRetainsLifecycleCatalogBeforeApplicationCreation(t *testing.T) {
	const retained = "https://retained.example/releases"
	for _, bootstrap := range []bool{true, false} {
		for _, tc := range []struct {
			name, retryCatalog, nativeCatalog, wantCatalog, wantReason string
			nativePresent                                              bool
		}{
			{name: "changed option", retryCatalog: "https://changed.example/releases", nativePresent: true, nativeCatalog: retained, wantCatalog: retained},
			{name: "omitted option", nativePresent: true, nativeCatalog: retained, wantCatalog: retained},
			{name: "missing native parameter", retryCatalog: retained, wantReason: "lifecycle_catalog_unverified"},
			{name: "empty native parameter", retryCatalog: retained, nativePresent: true, wantReason: "lifecycle_catalog_unverified"},
		} {
			t.Run(fmt.Sprintf("bootstrap=%t/%s", bootstrap, tc.name), func(t *testing.T) {
				b := localRelease(t)
				b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL"))
				b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL"})
				initialCatalog := retained
				b.BootstrapTemplate = b.ApplicationTemplate
				routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
				seedPrivateProviders(t, &b)
				cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
				interrupted := false
				useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !interrupted && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/bootstrap.json") {
						interrupted = true
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>interrupted before application create</Message></Error>`)
						return
					}
					cloud.ServeHTTP(w, r)
				}))
				opts := Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache", CatalogURL: initialCatalog}
				err := BrowserPhase(context.Background(), b, opts, true)
				var typed *Error
				if !errors.As(err, &typed) || typed.Reason != "template_upload_failed" || !interrupted || cloud.applicationRelease != "" || cloud.lifecycleRelease != b.ID() || cloud.lifecycleParameters["CatalogURL"] != initialCatalog {
					t.Fatalf("did not reach interrupted partial setup: err=%v application=%q lifecycle=%q parameters=%v", err, cloud.applicationRelease, cloud.lifecycleRelease, cloud.lifecycleParameters)
				}
				if tc.nativePresent {
					cloud.lifecycleParameters["CatalogURL"] = tc.nativeCatalog
				} else {
					delete(cloud.lifecycleParameters, "CatalogURL")
				}
				opts.CatalogURL = tc.retryCatalog
				err = BrowserPhase(context.Background(), b, opts, bootstrap)
				if tc.wantReason != "" {
					if !errors.As(err, &typed) || typed.Reason != tc.wantReason || cloud.applicationRelease != "" || cloud.calls["CreateStack"] != 2 {
						t.Fatalf("unknown retained catalog did not block application creation: err=%v calls=%v", err, cloud.calls)
					}
					return
				}
				if err != nil {
					t.Fatalf("retry: %v", err)
				}
				if got, present := cloud.applicationParameters["CatalogURL"]; got != tc.wantCatalog || present != (tc.wantCatalog != "") {
					t.Fatalf("application CatalogURL = %q, want retained lifecycle CatalogURL %q (retry option %q)", got, tc.wantCatalog, tc.retryCatalog)
				}
				if cloud.lifecycleParameters["CatalogURL"] != tc.nativeCatalog || cloud.calls["CreateStack"] != 3 || cloud.calls["CreateChangeSet"] != 0 {
					t.Fatalf("retry changed lifecycle or recreated existing resources: parameters=%v calls=%v", cloud.lifecycleParameters, cloud.calls)
				}
			})
		}
	}
}

func TestInstallTemplateUploadFailureStopsBeforeApplicationStack(t *testing.T) {
	b := localRelease(t)
	routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	seedPrivateProviders(t, &b)
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password")), putStatus: http.StatusForbidden, lifecycleCatalogDefault: "https://multiagentreviewer.com/api/releases"}
	useAWS(t, cloud)
	err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache"}, true)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "template_upload_failed" || !strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "raw s3 service text") {
		t.Fatalf("upload failure: %v", err)
	}
	if cloud.calls["PutObject"] == 0 || cloud.applicationRelease != "" {
		t.Fatalf("application stack submitted after a failed upload: %v", cloud.calls)
	}
}

func TestInstallDestinationRegistryDenialNamesTargetAndRegistryCall(t *testing.T) {
	b := localRelease(t)
	dst := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	routeDestination(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		dst.ServeHTTP(w, r)
	}))
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
	useAWS(t, cloud)
	err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, true)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "native_tool_preparation_failed" {
		t.Fatalf("destination denial: %v", err)
	}
	if typed.ImageTarget != Targets[0] || typed.Registry != "destination" || typed.RegistryOperation != "inspect_destination" || typed.HTTPStatus != http.StatusForbidden {
		t.Fatalf("registry failure fields: %+v", typed)
	}
	if cloud.calls["PutObject"] != 0 {
		t.Fatal("template uploaded after a failed image copy")
	}
}

func TestBrowserSetupRefusesDifferentInstallationBeforeAssetOrImageWrites(t *testing.T) {
	for _, bootstrap := range []bool{true, false} {
		t.Run(fmt.Sprintf("bootstrap=%t", bootstrap), func(t *testing.T) {
			reason := "browser_release_mismatch"
			if bootstrap {
				reason = "bootstrap_existing_installation"
			}
			var inventoryReads, unexpectedCalls int
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "text/xml")
				switch r.Form.Get("Action") {
				case "GetCallerIdentity":
					fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:user/test</Arn><UserId>test</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
				case "DescribeStacks":
					name := r.Form.Get("StackName")
					if name != "MarAssets" && name != "MultiAgentReviewer" {
						t.Errorf("unexpected stack: %s", name)
						w.WriteHeader(400)
						return
					}
					fmt.Fprintf(w, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/owned</StackId><StackStatus>UPDATE_COMPLETE</StackStatus><CreationTime>2026-09-22T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Outputs><member><OutputKey>Bucket</OutputKey><OutputValue>owned-artifacts</OutputValue></member><member><OutputKey>RepositoryName</OutputKey><OutputValue>images</OutputValue></member></Outputs><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc</ParameterValue></member><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>owned-artifacts</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member></Parameters></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, name, name)
				case "ListStackResources":
					inventoryReads++
					fmt.Fprint(w, `<ListStackResourcesResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`)
				default:
					unexpectedCalls++
					w.WriteHeader(400)
				}
			}))
			b := testBundle()
			b.BootstrapTemplate = b.ApplicationTemplate
			err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, bootstrap)
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != reason {
				t.Fatalf("unsupported inventory was not refused first: %v", err)
			}
			if inventoryReads != 0 || unexpectedCalls != 0 {
				t.Fatalf("unexpected work before refusal: inventory=%d other=%d", inventoryReads, unexpectedCalls)
			}
		})
	}
}

func TestBundleRegistryAliasGrammar(t *testing.T) {
	for _, alias := range []string{"ab", "conn-castle", "conn.castle", "conn_castle", "ab-1.c_d", strings.Repeat("a", 50), "a", strings.Repeat("a", 51), "1alias", "Alias", "ab-", "ab..cd", "a-b", "ab:tag", "ab@sha256:x"} {
		t.Run(alias, func(t *testing.T) {
			valid := alias == "ab" || alias == "conn-castle" || alias == "conn.castle" || alias == "conn_castle" || alias == "ab-1.c_d" || alias == strings.Repeat("a", 50)
			b := testBundle()
			for _, target := range Targets {
				b.Images[target] = "public.ecr.aws/" + alias + "/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
			}
			raw, _ := json.Marshal(b)
			_, err := DecodeBundle(raw)
			if (err == nil) != valid {
				t.Fatalf("alias %q valid=%v: %v", alias, valid, err)
			}
		})
	}
}

func seedPrivateProviders(t *testing.T, b *Bundle) {
	t.Helper()
	image, err := random.Image(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range NativeTargets {
		b.PreparedImages[p] = digest.String()
		tag, _ := name.NewTag(ecrHost + "/images:" + b.Version + "-" + p)
		if err = remote.Write(tag, image, remote.WithTransport(registryTransport)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCompletionWithoutAssetStorageRefusesBeforeCreatingResources(t *testing.T) {
	cloud := &fakeAWS{t: t, calls: map[string]int{}}
	useAWS(t, cloud)
	err := BrowserPhase(context.Background(), testBundle(), Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, false)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "image_cache_missing" {
		t.Fatalf("missing assets refusal: %v", err)
	}
	if cloud.calls["CreateStack"] != 0 || cloud.calls["GetAccountSettings"] != 0 || cloud.calls["GetAuthorizationToken"] != 0 || cloud.calls["PutObject"] != 0 {
		t.Fatalf("completion created resources or accessed images: %+v", cloud.calls)
	}
}

func TestCachedCompletionDeploysPreparedPrivatePinsWithExternalRegistryDisabled(t *testing.T) {
	for _, scenario := range []string{"stable", "stable rollback", "creating", "updating", "uncertain available progress", "uncertain available complete", "uncertain available tags", "uncertain available foreign", "uncertain available unsafe", "uncertain available inventory", "uncertain available regression", "uncertain progress", "uncertain regression", "uncertain native identity", "uncertain release", "uncertain tags", "uncertain creation status", "uncertain late regression", "mismatch release", "mismatch tags", "mismatch stack", "mismatch busy"} {
		t.Run(scenario, func(t *testing.T) {
			useFastStackPoll(t)
			b := localRelease(t)
			routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
			seedPrivateProviders(t, &b)
			base, err := readImage(context.Background(), b.Images["trusted"], authn.Anonymous)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"trusted"} {
				tag, _ := name.NewTag(ecrHost + "/images:" + b.Version + "-" + target)
				if err = remote.Write(tag, base, remote.WithTransport(registryTransport)); err != nil {
					t.Fatal(err)
				}
			}
			previous := registryTransport
			registryTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != ecrHost {
					t.Errorf("cached completion accessed external registry %s", r.URL.Host)
					return nil, errors.New("external registry disabled")
				}
				return previous.RoundTrip(r)
			})
			defer func() { registryTransport = previous }()
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, createdRelease: b.ID(), applicationRelease: b.ID(), applicationTemplateURL: "https://bucket.s3.us-east-1.amazonaws.com/releases/" + b.ID() + "/bootstrap.json", applicationParameters: map[string]string{"ArtifactsBucket": "bucket", "ImageRepositoryName": "images"}, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
			appReads, pageReads := 0, 0
			uncertain, cleared := false, false
			useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.ParseForm()
				action := r.Form.Get("Action")
				if action == "DescribeStacks" && strings.Contains(r.Form.Get("StackName"), "MultiAgentReviewer") && !cloud.applicationUpdated {
					appReads++
					if scenario == "stable rollback" {
						recorder := httptest.NewRecorder()
						cloud.ServeHTTP(recorder, r)
						fmt.Fprint(w, strings.Replace(recorder.Body.String(), "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>UPDATE_ROLLBACK_COMPLETE</StackStatus>", 1))
						return
					}
					if (scenario == "creating" || scenario == "updating") && appReads < 5 {
						recorder := httptest.NewRecorder()
						cloud.ServeHTTP(recorder, r)
						status := "CREATE_IN_PROGRESS"
						if scenario == "updating" {
							status = "UPDATE_IN_PROGRESS"
						}
						text := strings.Replace(recorder.Body.String(), "<StackStatus>CREATE_COMPLETE</StackStatus>", "<StackStatus>"+status+"</StackStatus><ChangeSetId>native-completion</ChangeSetId>", 1)
						if scenario == "creating" {
							a := strings.Index(text, "<Outputs>")
							z := strings.Index(text, "</Outputs>")
							text = text[:a] + "<Outputs>" + text[z:]
						}
						w.Header().Set("Content-Type", "text/xml")
						fmt.Fprint(w, text)
						return
					}
				}
				if action == "DeleteChangeSet" && (strings.HasPrefix(scenario, "mismatch") || scenario == "uncertain available foreign") {
					if r.Form.Get("ChangeSetName") != "native-completion" || !strings.Contains(r.Form.Get("StackName"), "MultiAgentReviewer/1") {
						t.Error("cleanup did not pin owned plan")
					}
					cloud.calls["DeleteChangeSet"]++
					cleared = true
					fmt.Fprint(w, `<DeleteChangeSetResponse><DeleteChangeSetResult/></DeleteChangeSetResponse>`)
					return
				}
				if action == "CreateChangeSet" && strings.HasPrefix(scenario, "mismatch") && !cleared {
					recorder := httptest.NewRecorder()
					cloud.ServeHTTP(recorder, r)
					w.Header().Set("Content-Type", "text/xml")
					w.WriteHeader(400)
					fmt.Fprint(w, `<ErrorResponse><Error><Code>AlreadyExistsException</Code><Message>synthetic retained same-name plan</Message></Error></ErrorResponse>`)
					return
				}
				if action == "DescribeChangeSet" && strings.HasPrefix(scenario, "mismatch") && !cleared {
					recorder := httptest.NewRecorder()
					cloud.ServeHTTP(recorder, r)
					text := recorder.Body.String()
					switch scenario {
					case "mismatch release", "mismatch busy":
						text = strings.ReplaceAll(text, b.ID(), testOther)
					case "mismatch tags":
						text = strings.ReplaceAll(text, "<Value>mar</Value>", "<Value>changed</Value>")
					case "mismatch stack":
						text = strings.ReplaceAll(text, "MultiAgentReviewer/1", "MultiAgentReviewer/foreign")
					}
					if scenario == "mismatch busy" {
						text = strings.ReplaceAll(text, "AVAILABLE", "EXECUTE_IN_PROGRESS")
					}
					w.Header().Set("Content-Type", "text/xml")
					fmt.Fprint(w, text)
					return
				}
				if action == "ExecuteChangeSet" && strings.HasPrefix(scenario, "uncertain") && !uncertain {
					uncertain = true
					w.Header().Set("Content-Type", "text/xml")
					w.WriteHeader(400)
					fmt.Fprint(w, `<ErrorResponse><Error><Code>ValidationError</Code><Message>synthetic uncertain execution response</Message></Error></ErrorResponse>`)
					return
				}
				if action == "DescribeChangeSet" && uncertain {
					pageReads++
					recorder := httptest.NewRecorder()
					cloud.ServeHTTP(recorder, r)
					status := "EXECUTE_IN_PROGRESS"
					if strings.HasPrefix(scenario, "uncertain available") {
						status = "AVAILABLE"
					}
					text := recorder.Body.String()
					if r.Form.Get("NextToken") == "" {
						text = strings.Replace(text, "</DescribeChangeSetResult>", "<NextToken>next</NextToken></DescribeChangeSetResult>", 1)
					} else {
						status = "EXECUTE_COMPLETE"
						switch scenario {
						case "uncertain available foreign":
							text = strings.ReplaceAll(text, "native-completion", "foreign-plan")
						case "uncertain available unsafe":
							text = strings.Replace(text, "</DescribeChangeSetResult>", `<Changes><member><ResourceChange><Action>Remove</Action><LogicalResourceId>History</LogicalResourceId><ResourceType>AWS::DynamoDB::Table</ResourceType></ResourceChange></member></Changes></DescribeChangeSetResult>`, 1)
						case "uncertain available inventory":
							// Inventory changes after the first uncertain execution response.
						case "uncertain available tags":
							text = strings.ReplaceAll(text, "<Value>mar</Value>", "<Value>foreign</Value>")
						case "uncertain available regression":
							if r.Form.Get("NextToken") == "next" {
								status = "EXECUTE_IN_PROGRESS"
								text = strings.Replace(text, "</DescribeChangeSetResult>", "<NextToken>third</NextToken></DescribeChangeSetResult>", 1)
							} else {
								status = "AVAILABLE"
							}
						case "uncertain available progress":
							status = "EXECUTE_IN_PROGRESS"
						case "uncertain late regression":
							if r.Form.Get("NextToken") == "next" {
								text = strings.Replace(text, "</DescribeChangeSetResult>", "<NextToken>third</NextToken></DescribeChangeSetResult>", 1)
							} else {
								status = "EXECUTE_IN_PROGRESS"
							}
						case "uncertain regression":
							status = "AVAILABLE"
						case "uncertain native identity":
							text = strings.ReplaceAll(text, "native-completion", "replacement")
						case "uncertain release":
							text = strings.ReplaceAll(text, b.ID(), testOther)
						case "uncertain tags":
							text = strings.ReplaceAll(text, "<Value>mar</Value>", "<Value>foreign</Value>")
						case "uncertain creation status":
							text = strings.ReplaceAll(text, "CREATE_COMPLETE", "DELETE_COMPLETE")
						}
						if scenario == "uncertain progress" || strings.HasPrefix(scenario, "uncertain available") {
							cloud.applicationUpdated = true
							cloud.applicationTemplateURL = cloud.plannedTemplateURL
						}
					}
					text = strings.ReplaceAll(text, "AVAILABLE", status)
					w.Header().Set("Content-Type", "text/xml")
					fmt.Fprint(w, text)
					return
				}
				if action == "ListStackResources" && uncertain && scenario == "uncertain available inventory" {
					fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`)
					return
				}
				cloud.ServeHTTP(w, r)
			}))
			before := b.ID()
			wantExecutions := 1
			if strings.HasPrefix(scenario, "uncertain") {
				wantExecutions = 0
			}
			ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
			defer cancel()
			err = BrowserPhase(ctx, b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, false)
			if strings.HasPrefix(scenario, "mismatch") {
				var native *Error
				if !errors.As(err, &native) || native.Reason != "change_set_mismatch" {
					t.Fatalf("mismatched plan accepted: %v", err)
				}
				wantDeletes := 1
				if scenario == "mismatch stack" || scenario == "mismatch busy" {
					wantDeletes = 0
				}
				if cloud.calls["DeleteChangeSet"] != wantDeletes || cloud.calls["ExecuteChangeSet"] != 0 {
					t.Fatalf("unsafe cleanup/execution: %v", cloud.calls)
				}
				if wantDeletes == 0 {
					return
				}
				err = BrowserPhase(ctx, b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, false)
			}
			if strings.HasPrefix(scenario, "uncertain") {
				var native *Error
				if !errors.As(err, &native) || native.Reason != "change_set_execute_unconfirmed" {
					t.Fatalf("expected uncertain start: %v", err)
				}
				err = BrowserPhase(ctx, b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, false)
				if scenario != "uncertain progress" && scenario != "uncertain available progress" && scenario != "uncertain available complete" {
					if !errors.As(err, &native) || native.Reason != func() string {
						if scenario == "uncertain available unsafe" {
							return "change_set_unsafe"
						}
						if scenario == "uncertain available inventory" {
							return "bootstrap_inventory_invalid"
						}
						return "change_set_invalid"
					}() {
						t.Fatalf("invalid resume page accepted: %v", err)
					}
					if cloud.calls["ExecuteChangeSet"] != 0 || cloud.calls["DeleteChangeSet"] != func() int {
						if scenario == "uncertain available foreign" {
							return 1
						}
						return 0
					}() || pageReads < 2 {
						t.Fatal("invalid resume executed or did not read all pages")
					}
					return
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if cloud.calls["ExecuteChangeSet"] != wantExecutions || cloud.calls["CreateStack"] != 0 || cloud.applicationRelease != before {
				t.Fatalf("same-release bootstrap was not completed through its native plan: %+v", cloud.calls)
			}
			if err = BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, false); err != nil || cloud.calls["ExecuteChangeSet"] != wantExecutions {
				t.Fatalf("completed same-release setup repeated mutation: %v", err)
			}
			if err = BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, true); err == nil || cloud.calls["ExecuteChangeSet"] != wantExecutions {
				t.Fatal("full installation was downgraded to bootstrap")
			}
			if cloud.calls["PublicAuthorization"] != 0 || before != b.ID() {
				t.Fatal("cached completion used public authorization or rewrote bundle")
			}
			for _, p := range NativeTargets {
				if cloud.applicationParameters[artifactParameter(p, "Digest")] != b.PreparedImages[p] {
					t.Fatalf("cached %s runtime digest mismatch", p)
				}
			}
			if cloud.applicationParameters["ManagementCode"] != b.LambdaCode["management"].SHA256 {
				t.Fatal("cached completion rewrote management")
			}
		})
	}
}

func TestBrowserPhaseHistoryDeletionProtectionConvergence(t *testing.T) {
	b := localRelease(t)
	b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL", "HistoryDeletionProtection", "LogLevel"))
	b.BootstrapTemplate = b.ApplicationTemplate
	b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL", "LogLevel"})
	routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	seedPrivateProviders(t, &b)

	cloud := &fakeAWS{
		t:                       t,
		calls:                   map[string]int{},
		assetOutputs:            installedAssets,
		ecrToken:                base64.StdEncoding.EncodeToString([]byte("AWS:password")),
		lifecycleCatalogDefault: "https://multiagentreviewer.com/api/releases",
	}
	var usePreviousTemplates []string
	var changeSetParams []map[string]string
	var rejectNonAurora bool
	useAWS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		action := r.Form.Get("Action")
		if action == "CreateChangeSet" {
			usePreviousTemplates = append(usePreviousTemplates, r.Form.Get("UsePreviousTemplate"))
			params := map[string]string{}
			for i := 1; r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i)) != ""; i++ {
				k := r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))
				if r.Form.Get(fmt.Sprintf("Parameters.member.%d.UsePreviousValue", i)) == "true" {
					params[k] = "<previous>"
				} else {
					params[k] = r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
				}
			}
			changeSetParams = append(changeSetParams, params)
		}
		if action == "DescribeChangeSet" && rejectNonAurora {
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1</StackId><ChangeSetId>native-completion</ChangeSetId><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Status>CREATE_COMPLETE</Status><ExecutionStatus>AVAILABLE</ExecutionStatus><Changes><member><ResourceChange><Action>Modify</Action><LogicalResourceId>Management</LogicalResourceId><ResourceType>AWS::Lambda::Function</ResourceType><Replacement>True</Replacement></ResourceChange></member></Changes></DescribeChangeSetResult></DescribeChangeSetResponse>`, cloud.applicationRelease)
			return
		}
		if action == "DeleteChangeSet" && rejectNonAurora {
			cloud.calls["DeleteChangeSet"]++
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprint(w, `<DeleteChangeSetResponse><DeleteChangeSetResult/></DeleteChangeSetResponse>`)
			return
		}
		cloud.ServeHTTP(w, r)
	}))

	opts := Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache"}
	if err := BrowserPhase(context.Background(), b, opts, true); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if cloud.applicationParameters["HistoryDeletionProtection"] != "false" {
		t.Fatalf("bootstrap HistoryDeletionProtection = %q, want false", cloud.applicationParameters["HistoryDeletionProtection"])
	}

	if err := BrowserPhase(context.Background(), b, opts, false); err != nil {
		t.Fatalf("completion: %v", err)
	}
	if cloud.calls["ExecuteChangeSet"] != 2 || len(usePreviousTemplates) != 2 || usePreviousTemplates[0] != "" || usePreviousTemplates[1] != "true" {
		t.Fatalf("expected bootstrap->full then protection convergence: exec=%d prev=%v", cloud.calls["ExecuteChangeSet"], usePreviousTemplates)
	}
	if changeSetParams[0]["HistoryDeletionProtection"] != "false" || changeSetParams[1]["HistoryDeletionProtection"] != "true" {
		t.Fatalf("unexpected HistoryDeletionProtection transitions: %v", changeSetParams)
	}
	if cloud.applicationParameters["HistoryDeletionProtection"] != "true" {
		t.Fatalf("final HistoryDeletionProtection = %q, want true", cloud.applicationParameters["HistoryDeletionProtection"])
	}

	// Retrying once converged performs no extra change set.
	if err := BrowserPhase(context.Background(), b, opts, false); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if cloud.calls["ExecuteChangeSet"] != 2 {
		t.Fatalf("converged retry ran extra ExecuteChangeSet: %d", cloud.calls["ExecuteChangeSet"])
	}

	// Simulate Step 2b previously interrupted leaving HistoryDeletionProtection="false".
	cloud.applicationParameters["HistoryDeletionProtection"] = "false"
	if err := BrowserPhase(context.Background(), b, opts, false); err != nil {
		t.Fatalf("converge retry: %v", err)
	}
	if cloud.calls["ExecuteChangeSet"] != 3 || cloud.applicationParameters["HistoryDeletionProtection"] != "true" {
		t.Fatalf("retry did not converge HistoryDeletionProtection: calls=%d val=%q", cloud.calls["ExecuteChangeSet"], cloud.applicationParameters["HistoryDeletionProtection"])
	}

	// Unexpected resource modification in Step 2b change set is refused and deleted.
	cloud.applicationParameters["HistoryDeletionProtection"] = "false"
	rejectNonAurora = true
	err := BrowserPhase(context.Background(), b, opts, false)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" || cloud.calls["DeleteChangeSet"] != 1 || cloud.calls["ExecuteChangeSet"] != 3 {
		t.Fatalf("unsafe Step 2b change set not rejected cleanly: err=%v calls=%v", err, cloud.calls)
	}
}

func TestBrowserPhaseRejectsOversizedCatalogURL(t *testing.T) {
	b := testBundle()
	opts := Options{
		Account:    "123456789012",
		Region:     "us-east-1",
		CatalogURL: "https://" + strings.Repeat("a", 161-len("https://")),
	}
	err := BrowserPhase(context.Background(), b, opts, true)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "invalid_arguments" {
		t.Fatalf("expected invalid_arguments for >160-char CatalogURL, got %v", err)
	}
}

func TestBrowserPhasePassesLegacyRecoveryKeyFalseOnFreshInstall(t *testing.T) {
	b := localRelease(t)
	b.ApplicationTemplate = applicationTemplate(append(slices.Clone(releaseParameters), "CatalogURL", "LogLevel"))
	b.BootstrapTemplate = b.ApplicationTemplate
	b.LifecycleTemplate = applicationTemplate([]string{"CatalogURL", "LogLevel", "LegacyRecoveryKey"})
	routeDestination(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	seedPrivateProviders(t, &b)
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
	cloud.lifecycleCatalogDefault = "https://multiagentreviewer.com/api/releases"
	useAWS(t, cloud)
	opts := Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache"}
	if err := BrowserPhase(context.Background(), b, opts, true); err != nil {
		t.Fatalf("install: %v", err)
	}
	if got := cloud.lifecycleParameters["LegacyRecoveryKey"]; got != "false" {
		t.Fatalf("LegacyRecoveryKey = %q, want %q", got, "false")
	}
}
