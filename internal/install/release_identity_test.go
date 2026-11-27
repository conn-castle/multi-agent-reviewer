package install

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func TestDecodeBundleRequiresReleaseContractInEveryTemplate(t *testing.T) {
	for _, label := range []string{"assets", "application", "bootstrap", "lifecycle"} {
		for _, defect := range []string{"missing parameter", "default", "wrong type", "wrong pattern", "hidden parameter", "missing output", "literal output", "other ref", "conditional output"} {
			t.Run(label+"/"+defect, func(t *testing.T) {
				b := testBundle()
				target := map[string]*json.RawMessage{"assets": &b.AssetsTemplate, "application": &b.ApplicationTemplate, "bootstrap": &b.BootstrapTemplate, "lifecycle": &b.LifecycleTemplate}[label]
				var template map[string]any
				if err := json.Unmarshal(*target, &template); err != nil {
					t.Fatal(err)
				}
				parameters := template["Parameters"].(map[string]any)
				parameter := parameters["ReleaseID"].(map[string]any)
				outputs := template["Outputs"].(map[string]any)
				switch defect {
				case "missing parameter":
					delete(parameters, "ReleaseID")
				case "default":
					parameter["Default"] = testOld
				case "wrong type":
					parameter["Type"] = "Number"
				case "wrong pattern":
					parameter["AllowedPattern"] = ".*"
				case "hidden parameter":
					parameter["NoEcho"] = true
				case "missing output":
					delete(outputs, "ReleaseID")
				case "literal output":
					outputs["ReleaseID"] = map[string]any{"Value": testOld}
				case "other ref":
					outputs["ReleaseID"] = map[string]any{"Value": map[string]any{"Ref": "ArtifactsBucket"}}
				case "conditional output":
					outputs["ReleaseID"].(map[string]any)["Condition"] = "Optional"
				}
				*target, _ = json.Marshal(template)
				raw, _ := json.Marshal(b)
				if _, err := DecodeBundle(raw); err == nil {
					t.Fatal("invalid marker contract accepted")
				}
			})
		}
	}
	b := testBundle()
	raw, _ := json.Marshal(b)
	if _, err := DecodeBundle(raw); err != nil {
		t.Fatal(err)
	}
}

func TestInspectIdentityRejectsInvalidReleaseIDParameters(t *testing.T) {
	for _, parameters := range [][]types.Parameter{
		nil,
		{releaseParameter("")},
		{releaseParameter("old-release")},
		{releaseParameter(strings.Repeat("A", 64))},
		{releaseParameter(testOld), releaseParameter(testOld)},
		{releaseParameter(testOld), releaseParameter(testNew)},
		{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(testOld), UsePreviousValue: aws.Bool(true)}},
	} {
		n := newGuardedNative()
		n.stacks["assets"].Parameters = parameters
		if _, err := InspectIdentity(context.Background(), n, "assets"); err == nil {
			t.Fatalf("invalid release ID parameters accepted: %+v", parameters)
		}
	}
	n := newGuardedNative()
	identity, err := InspectIdentity(context.Background(), n, "assets")
	if err != nil || identity.Release != testOld {
		t.Fatalf("valid release ID parameter was rejected: %v %+v", err, identity)
	}
	n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
	n.stacks["assets"].Parameters = []types.Parameter{releaseParameter(testNew)}
	if _, err := InspectIdentity(context.Background(), n, "assets"); err == nil {
		t.Fatal("requested in-flight parameter counted as installed")
	}
}

func TestSameReleaseBootstrapCompletionPreservesEndpoints(t *testing.T) {
	for _, key := range []string{"ManagementUrl", "WebhookUrl", "ManagementAuthTable"} {
		t.Run(key, func(t *testing.T) {
			f := newUpdateCloud()
			initial := *f.stack
			initial.Outputs = append(initial.Outputs, types.Output{OutputKey: aws.String("WebhookUrl"), OutputValue: aws.String("https://webhook.example")}, types.Output{OutputKey: aws.String("ManagementAuthTable"), OutputValue: aws.String("auth-table")})
			f.stack = &initial
			completed := initial
			completed.Outputs = append([]types.Output(nil), initial.Outputs[1:]...)
			for i, output := range completed.Outputs {
				if aws.ToString(output.OutputKey) == key {
					completed.Outputs[i].OutputValue = aws.String("redirected")
				}
			}
			completed.LastUpdatedTime = aws.Time(aws.ToTime(initial.LastUpdatedTime).Add(1))
			f.afterExecute = []types.Stack{completed}
			if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || f.executions != 1 {
				t.Fatalf("changed endpoint was claimed complete: %v", err)
			}
		})
	}
}

func TestAssetOutputOnlyChangeSetExecutesInsteadOfClaimingNoop(t *testing.T) {
	f := newUpdateCloud()
	f.stack.StackName = aws.String("MarAssets")
	f.stack.Parameters[0] = releaseParameter(testOld)
	f.pages = [][]types.Change{nil}
	if _, err := ensureStack(context.Background(), f, &cloudformation.CreateStackInput{StackName: f.stack.StackName, TemplateBody: aws.String(string(testBundle().AssetsTemplate))}, testNew, false); err != nil || f.executions != 1 || releaseID(f.stack) != testNew {
		t.Fatalf("output-only assets not applied: %v", err)
	}
}
