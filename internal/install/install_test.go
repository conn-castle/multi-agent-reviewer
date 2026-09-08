package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func testBundle() Bundle {
	b := Bundle{Version: "v0.1.0-test", Images: map[string]string{}, AssetsTemplate: json.RawMessage(`{"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`), ApplicationTemplate: json.RawMessage(`{"Resources":{"Task":{"Type":"AWS::ECS::TaskDefinition"}}}`)}
	for _, target := range Targets {
		b.Images[target] = "ghcr.io/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
	}
	return b
}

func TestBundleRejectsIncompleteOrMutableRelease(t *testing.T) {
	cases := map[string]func(*Bundle){
		"missing image":  func(b *Bundle) { delete(b.Images, "grok") },
		"extra image":    func(b *Bundle) { b.Images["other"] = b.Images["grok"] },
		"mutable tag":    func(b *Bundle) { b.Images["grok"] = "ghcr.io/example/grok:latest" },
		"other registry": func(b *Bundle) { b.Images["grok"] = "evil.example/grok@sha256:" + strings.Repeat("a", 64) },
		"empty template": func(b *Bundle) { b.ApplicationTemplate = json.RawMessage(`{}`) },
		"unversioned":    func(b *Bundle) { b.Version = "latest" },
	}
	for label, change := range cases {
		t.Run(label, func(t *testing.T) {
			b := testBundle()
			change(&b)
			raw, _ := json.Marshal(b)
			if _, err := DecodeBundle(raw); err == nil {
				t.Fatal("invalid release accepted")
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

type fakeCFN struct {
	stack         *types.Stack
	creates       int
	describeError error
	createError   error
}

func (f *fakeCFN) DescribeStacks(_ context.Context, _ *cloudformation.DescribeStacksInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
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
	f.stack = &types.Stack{StackName: in.StackName, Tags: in.Tags, StackStatus: types.StackStatusCreateComplete, Outputs: []types.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("created-bucket")}}}
	return &cloudformation.CreateStackOutput{}, nil
}
func (f *fakeCFN) DescribeStackEvents(context.Context, *cloudformation.DescribeStackEventsInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStackEventsOutput, error) {
	return &cloudformation.DescribeStackEventsOutput{}, nil
}

func TestStackCreationAndRepeat(t *testing.T) {
	f := &fakeCFN{}
	var log bytes.Buffer
	in := &cloudformation.CreateStackInput{StackName: aws.String("MarAssets"), TemplateBody: aws.String("template")}
	for range 2 {
		outputs, err := ensureStack(context.Background(), f, in, "bundle-id", &log)
		if err != nil || outputs["Bucket"] != "created-bucket" {
			t.Fatalf("install: %v %+v", err, outputs)
		}
	}
	if f.creates != 1 {
		t.Fatalf("repeat created %d stacks", f.creates)
	}
	if !strings.Contains(log.String(), "CREATE_COMPLETE") {
		t.Fatal("missing progress")
	}
}

func TestStackRefusesAdoptionUpgradeAndFailedDeployment(t *testing.T) {
	for _, scenario := range []string{"unowned", "different release", "failed", "describe denied"} {
		t.Run(scenario, func(t *testing.T) {
			f := &fakeCFN{stack: &types.Stack{StackName: aws.String("MarAssets"), StackStatus: types.StackStatusCreateComplete, Tags: []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("bundle")}}}}
			switch scenario {
			case "unowned":
				f.stack.Tags = nil
			case "different release":
				f.stack.Tags[1].Value = aws.String("other")
			case "failed":
				f.stack.StackStatus = types.StackStatusRollbackComplete
			case "describe denied":
				f.describeError = &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
			}
			if _, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, "bundle", io.Discard); err == nil {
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
	_, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets")}, "bundle", io.Discard)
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

func TestPrivateCredentialsArePairedAndErrorsDoNotLeak(t *testing.T) {
	if _, err := releaseAuth("user", ""); err == nil {
		t.Fatal("accepted incomplete credentials")
	}
	if _, err := releaseAuth("", "token"); err == nil {
		t.Fatal("accepted incomplete credentials")
	}
	if _, err := releaseAuth("", ""); err != nil {
		t.Fatal("anonymous public distribution must remain possible")
	}
	err := registryError("copy", errors.New("https://registry/blob?token=super-secret"))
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
	for _, wrongAccount := range []bool{true, false} {
		t.Run(fmt.Sprintf("wrong_account_%t", wrongAccount), func(t *testing.T) {
			var mutations, cloudCalls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "account-settings") {
					cloudCalls++
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"AccountLimit":{"ConcurrentExecutions":10,"UnreservedConcurrentExecutions":10}}`)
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
				"AWS_ENDPOINT_URL_STS": server.URL, "AWS_ENDPOINT_URL_CLOUDFORMATION": server.URL, "AWS_ENDPOINT_URL_LAMBDA": server.URL,
			} {
				t.Setenv(key, value)
			}
			account := "123456789012"
			if wrongAccount {
				account = "999999999999"
			}
			err := Install(context.Background(), testBundle(), Options{Account: account, Region: "us-east-1", Yes: true}, strings.NewReader(""), io.Discard)
			want := "Lambda needs 103"
			if wrongAccount {
				want = "does not match"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %q: %v", want, err)
			}
			if mutations != 0 || (wrongAccount && cloudCalls != 0) {
				t.Fatalf("preflight performed unexpected calls: mutations=%d cloud=%d", mutations, cloudCalls)
			}
		})
	}
}

func TestApplicationOutputsRequireManagementURL(t *testing.T) {
	if err := requiredApplicationOutputs(map[string]string{"FixtureStateMachineArn": "arn"}); err == nil || !strings.Contains(err.Error(), "management URL") {
		t.Fatalf("missing management URL accepted: %v", err)
	}
	if err := requiredApplicationOutputs(map[string]string{"ManagementUrl": "https://workspace.example"}); err == nil {
		t.Fatal("missing fixture output accepted")
	}
	if err := requiredApplicationOutputs(map[string]string{"FixtureStateMachineArn": "arn", "ManagementUrl": "https://workspace.example"}); err != nil {
		t.Fatal(err)
	}
}
