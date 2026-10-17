package install

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

func TestBootstrapCompletionRequiresExactOwnedInventory(t *testing.T) {
	runtime, f := newInterruptionCloud(t)
	f.stack.Tags = []cfntypes.Tag{{Key: aws.String("mar:release-id"), Value: aws.String("release-bootstrap")}}
	f.resources = []cfntypes.StackResourceSummary{{LogicalResourceId: aws.String("Management1234ABCD"), ResourceType: aws.String("AWS::Lambda::Function")}, {LogicalResourceId: aws.String("ManagementFunctionUrl1234ABCD"), ResourceType: aws.String("AWS::Lambda::Url")}}
	raw, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Management1234ABCD": map[string]string{"Type": "AWS::Lambda::Function"}, "ManagementFunctionUrl1234ABCD": map[string]string{"Type": "AWS::Lambda::Url"}}})
	c := &bootstrapCloud{releaseCloud: runtime, release: "release", template: raw}
	if err := c.interruptWork(context.Background(), f.stack, "other", io.Discard); err == nil {
		t.Fatal("cross-release bootstrap completion accepted")
	}
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ReviewMachine1234ABCD"), ResourceType: aws.String("AWS::StepFunctions::StateMachine")})
	if err := c.interruptWork(context.Background(), f.stack, "release", io.Discard); err == nil {
		t.Fatal("active workflow bypassed interruption")
	}
	if c.completedBootstrap {
		t.Fatal("failed inventory marked complete")
	}
	f.resources = f.resources[:2]
	if err := c.interruptWork(context.Background(), f.stack, "release", io.Discard); err != nil {
		t.Fatal(err)
	}
	if !c.completedBootstrap {
		t.Fatal("verified bootstrap not recognized")
	}
}
func TestBrowserImageCacheRequiresPinnedPlatformAndDigest(t *testing.T) {
	root := t.TempDir()
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{Architecture: "amd64", OS: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	path, err := layout.Write(filepath.Join(root, "management"), empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err = path.AppendImage(image); err != nil {
		t.Fatal(err)
	}
	hash, _ := image.Digest()
	source := "ghcr.io/owner/mar/management@" + hash.String()
	if _, err = readCachedImage(root, "management", source); err != nil {
		t.Fatal(err)
	}
	if _, err = readCachedImage(root, "management", "ghcr.io/owner/mar/management@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err == nil {
		t.Fatal("wrong digest accepted")
	}
	other, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{Architecture: "arm64", OS: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if err = path.AppendImage(other); err != nil {
		t.Fatal(err)
	}
	hash, _ = other.Digest()
	if _, err = readCachedImage(root, "management", "ghcr.io/owner/mar/management@"+hash.String()); err == nil {
		t.Fatal("wrong runtime platform accepted")
	}
}

func TestBrowserBootstrapJoinsItsInProgressApplicationWithoutCreatingResources(t *testing.T) {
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
			id += "-bootstrap"
			appReads++
			if appReads < 4 {
				status = "CREATE_IN_PROGRESS"
			}
			outputs = map[string]string{"ManagementUrl": "https://customer.example/", "WebhookUrl": "https://webhook.example/", "InstallPhase": "bootstrap"}
			params = `<Parameters><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member></Parameters>`
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/owned</StackId><StackStatus>%s</StackStatus><CreationTime>2026-10-16T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member><member><Key>mar:release-id</Key><Value>%s</Value></member></Tags>%s<Outputs>`, stackName, stackName, status, id, params)
		for key, value := range outputs {
			fmt.Fprintf(w, "<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>", key, value)
		}
		fmt.Fprint(w, `</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`)
	}))
	if err := BrowserPhase(context.Background(), b, Options{Account: "123456789012", Region: "us-east-1"}, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"CreateStack", "PutObject", "GetAuthorizationToken"} {
		if cloud.calls[mutation] != 0 {
			t.Fatalf("joining bootstrap repeated work: %s", mutation)
		}
	}
}
