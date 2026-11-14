package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func TestDecodeBundleRequiresReleaseContractInEveryIncludedTemplate(t *testing.T) {
	for _, label := range []string{"assets", "application", "bootstrap", "lifecycle"} {
		for _, defect := range []string{"missing parameter", "default", "wrong type", "wrong pattern", "hidden parameter", "missing output", "literal output", "other ref", "conditional output"} {
			t.Run(label+"/"+defect, func(t *testing.T) {
				b := testBundle()
				b.BootstrapTemplate, b.LifecycleTemplate = b.ApplicationTemplate, b.AssetsTemplate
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
	b.BootstrapTemplate, b.LifecycleTemplate = b.ApplicationTemplate, b.AssetsTemplate
	raw, _ := json.Marshal(b)
	if _, err := DecodeBundle(raw); err != nil {
		t.Fatal(err)
	}
}

func TestInspectIdentityRejectsInvalidParametersDespiteValidLegacyTag(t *testing.T) {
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
		n.stacks["assets"].Tags = append(n.stacks["assets"].Tags, types.Tag{Key: aws.String("mar:release-id"), Value: aws.String(testOld)})
		n.stacks["assets"].Parameters = parameters
		if _, err := InspectIdentity(context.Background(), n, "assets"); err == nil {
			t.Fatalf("legacy tag rescued invalid parameters: %+v", parameters)
		}
	}
	n := newGuardedNative()
	n.stacks["assets"].Tags = append(n.stacks["assets"].Tags, types.Tag{Key: aws.String("mar:release-id"), Value: aws.String(testNew)})
	identity, err := InspectIdentity(context.Background(), n, "assets")
	if err != nil || identity.Release != testOld {
		t.Fatalf("parameter did not take precedence: %v %+v", err, identity)
	}
	n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
	n.stacks["assets"].Parameters = []types.Parameter{releaseParameter(testNew)}
	if _, err := InspectIdentity(context.Background(), n, "assets"); err == nil {
		t.Fatal("requested in-flight parameter counted as installed")
	}
}

func TestGuardedOutputOnlyReleaseHopsPreserveBindingsAndExactTags(t *testing.T) {
	n := newGuardedNative()
	ctx := context.Background()
	for _, stack := range n.stacks {
		stack.Tags = append(stack.Tags, types.Tag{Key: aws.String("mar:release-id"), Value: aws.String(testOld)})
	}
	originalAssets, _ := InspectIdentity(ctx, n, "assets")
	originalApp, _ := InspectIdentity(ctx, n, "app")
	for i, version := range []string{"v1.0.0", "v1.0.1", "v1.0.2"} {
		bundle := testBundle()
		bundle.Version = version
		assets, _ := InspectIdentity(ctx, n, "assets")
		app, _ := InspectIdentity(ctx, n, "app")
		p, err := PrepareGuarded(ctx, n, bundle, strings.Repeat(string(rune('a'+i)), 64), assets, app, "https://pinned/assets", "https://pinned/app")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{p.AssetsChange, p.AppChange} {
			n.pages[name] = [][]types.Change{nil}
			if !sameTags(n.plans[name].Tags, originalAssets.Tags) {
				t.Fatal("release rewrote fixed, customer, qualification or historical tags")
			}
		}
		if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready || p.AppNoop || p.AssetsNoop {
			t.Fatalf("output-only plan: %v", err)
		}
		for _, application := range []bool{false, true} {
			if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || done {
				t.Fatalf("output-only execution: done=%v err=%v", done, err)
			}
			if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || !done {
				t.Fatalf("output-only confirmation: done=%v err=%v", done, err)
			}
		}
		afterAssets, _ := InspectIdentity(ctx, n, "assets")
		afterApp, _ := InspectIdentity(ctx, n, "app")
		if afterAssets.Release != bundle.ID() || afterApp.Release != bundle.ID() || !PreservesIdentity(originalAssets, afterAssets) || !PreservesIdentity(originalApp, afterApp) {
			t.Fatal("release hop changed protected bindings or failed to apply target")
		}
	}
	if len(n.executed) != 6 {
		t.Fatalf("output-only updates not executed exactly once: %v", n.executed)
	}
}

func TestGuardedFailedNoChangeRequiresSourceAlreadyAtTarget(t *testing.T) {
	for _, application := range []bool{false, true} {
		n := newGuardedNative()
		p := prepareFixturePlan(t, n)
		name := p.AssetsChange
		if application {
			name = p.AppChange
		}
		n.noop[name] = true
		if ready, err := InspectGuarded(context.Background(), n, &p); err == nil || ready || len(n.executed) != 0 {
			t.Fatal("failed no-change plan rescued a different source release")
		}
	}
}

type alteredGuarded struct {
	GuardedAPI
	alter func(*cloudformation.DescribeChangeSetInput, *cloudformation.DescribeChangeSetOutput)
}

func (a alteredGuarded) DescribeChangeSet(ctx context.Context, in *cloudformation.DescribeChangeSetInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error) {
	out, err := a.GuardedAPI.DescribeChangeSet(ctx, in, opts...)
	if err == nil && out != nil {
		a.alter(in, out)
	}
	return out, err
}

func TestGuardedEveryPagePinsParameterNativeIDAndUnchangedTags(t *testing.T) {
	for _, boundary := range []string{"inspect", "execute", "pending", "reconcile"} {
		for _, defect := range []string{"missing", "wrong", "duplicate", "native ID", "tags", "loop"} {
			t.Run(boundary+"/"+defect, func(t *testing.T) {
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				n.pages[p.AssetsChange] = append(n.pages[p.AssetsChange], n.pages[p.AssetsChange][0])
				if boundary != "inspect" {
					if _, err := InspectGuarded(context.Background(), n, &p); err != nil {
						t.Fatal(err)
					}
				}
				executions := 0
				if boundary == "reconcile" {
					if _, err := ExecuteGuarded(context.Background(), n, p, false); err != nil {
						t.Fatal(err)
					}
					n.complete[p.AssetsChange] = false
					n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
					executions = 1
				}
				api := alteredGuarded{GuardedAPI: n, alter: func(in *cloudformation.DescribeChangeSetInput, out *cloudformation.DescribeChangeSetOutput) {
					if aws.ToString(in.NextToken) == "" {
						return
					}
					switch defect {
					case "missing":
						out.Parameters = nil
					case "wrong":
						out.Parameters = []types.Parameter{releaseParameter(testOther)}
					case "duplicate":
						out.Parameters = append(out.Parameters, out.Parameters[0])
					case "native ID":
						out.ChangeSetId = aws.String("other-native-id")
					case "tags":
						out.Tags = append(out.Tags, types.Tag{Key: aws.String("changed"), Value: aws.String("tag")})
					case "loop":
						out.NextToken = aws.String("next")
					}
				}}
				var err error
				if boundary == "inspect" {
					_, err = InspectGuarded(context.Background(), api, &p)
				} else if boundary == "pending" {
					n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
					n.stacks["assets"].ChangeSetId = aws.String(p.AssetsChangeID)
					err = checkPendingUpdate(context.Background(), api, n.stacks["assets"], p.Release)
				} else {
					_, err = ExecuteGuarded(context.Background(), api, p, false)
				}
				if err == nil || len(n.executed) != executions {
					t.Fatal("mismatched later page reached execution or reconciliation")
				}
			})
		}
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

func TestGuardedSameReleaseFailedNoChangeIsIdempotentForBothStacks(t *testing.T) {
	n := newGuardedNative()
	for _, stack := range n.stacks {
		stack.Parameters[findReleaseParameter(stack.Parameters)] = releaseParameter(testBundle().ID())
		for i, o := range stack.Outputs {
			if aws.ToString(o.OutputKey) == "ReleaseID" {
				stack.Outputs[i].OutputValue = aws.String(testBundle().ID())
			}
		}
	}
	p := prepareFixturePlan(t, n)
	n.noop[p.AssetsChange], n.noop[p.AppChange] = true, true
	if ready, err := InspectGuarded(context.Background(), n, &p); err != nil || !ready {
		t.Fatalf("same-release no-op: %v", err)
	}
	for _, application := range []bool{false, true} {
		if done, err := ExecuteGuarded(context.Background(), n, p, application); err != nil || !done {
			t.Fatalf("same-release no-op execution: %v", err)
		}
	}
	if len(n.executed) != 0 {
		t.Fatal("same-release failed no-op was executed")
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

func TestGuardedExecutionPaginationProgressAndRefusals(t *testing.T) {
	for _, application := range []bool{false, true} {
		for _, scenario := range []string{"available progress", "available complete", "available invalid creation", "progress", "regression", "native identity", "release", "tags", "creation status", "initial creation status", "late regression", "protected output"} {
			t.Run(fmt.Sprintf("app=%t/%s", application, scenario), func(t *testing.T) {
				ctx := context.Background()
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
					t.Fatalf("inspect: %v", err)
				}
				if application {
					if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
						t.Fatal(err)
					}
				}
				name, stack := p.AssetsChange, "assets"
				if application {
					name, stack = p.AppChange, "app"
				}
				if _, err := ExecuteGuarded(ctx, n, p, application); err != nil {
					t.Fatal(err)
				}
				executions := len(n.executed)
				n.pages[name] = [][]types.Change{nil, nil}
				api := alteredGuarded{GuardedAPI: n, alter: func(in *cloudformation.DescribeChangeSetInput, out *cloudformation.DescribeChangeSetOutput) {
					if scenario == "available invalid creation" {
						out.Status = types.ChangeSetStatusDeleteComplete
					}
					if aws.ToString(in.NextToken) == "" {
						out.ExecutionStatus = types.ExecutionStatusExecuteInProgress
						if strings.HasPrefix(scenario, "available") {
							out.ExecutionStatus = types.ExecutionStatusAvailable
						}
						if scenario == "initial creation status" {
							out.Status = types.ChangeSetStatusDeleteComplete
						}
						return
					}
					switch scenario {
					case "available progress":
						out.ExecutionStatus = types.ExecutionStatusExecuteInProgress
					case "late regression":
						if aws.ToString(in.NextToken) == "next" {
							out.NextToken = aws.String("third")
						} else {
							out.ExecutionStatus = types.ExecutionStatusExecuteInProgress
						}
					case "regression":
						out.ExecutionStatus = types.ExecutionStatusAvailable
					case "native identity":
						out.ChangeSetId = aws.String("replacement")
					case "release":
						out.Parameters = []types.Parameter{releaseParameter(testOther)}
					case "tags":
						out.Tags = nil
					case "creation status":
						out.Status = types.ChangeSetStatusDeleteComplete
					}
				}}
				if scenario == "protected output" {
					n.stacks[stack].Outputs[0].OutputValue = aws.String("changed-protected-binding")
				}
				done, err := ExecuteGuarded(ctx, api, p, application)
				if scenario == "available progress" || scenario == "available complete" {
					if err != nil || done != (scenario == "available complete") {
						t.Fatalf("forward execution not reconciled: done=%v err=%v", done, err)
					}
				} else if scenario == "progress" || scenario == "protected output" {
					if err != nil || done {
						t.Fatalf("first observation must remain pending: done=%v err=%v", done, err)
					}
					done, err = ExecuteGuarded(ctx, n, p, application)
					if scenario == "progress" && (err != nil || !done) {
						t.Fatalf("completion not reconciled: %v %v", done, err)
					}
					if scenario == "protected output" && err == nil {
						t.Fatal("protected drift accepted")
					}
				} else if err == nil {
					t.Fatalf("invalid page accepted: done=%v", done)
				}
				if len(n.executed) != executions {
					t.Fatal("resume executed twice")
				}
			})
		}
	}
}

func TestGuardedCompletionRequiresMatchingReleaseOutput(t *testing.T) {
	for _, application := range []bool{false, true} {
		for _, output := range []string{"missing", "wrong", "matching"} {
			t.Run(fmt.Sprintf("app=%t/%s", application, output), func(t *testing.T) {
				ctx := context.Background()
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
					t.Fatal(err)
				}
				if application {
					if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := ExecuteGuarded(ctx, n, p, application); err != nil {
					t.Fatal(err)
				}
				stack := "assets"
				if application {
					stack = "app"
				}
				outputs := []types.Output{}
				for _, v := range n.stacks[stack].Outputs {
					if aws.ToString(v.OutputKey) != "ReleaseID" {
						outputs = append(outputs, v)
					}
				}
				if output != "missing" {
					id := p.Release
					if output == "wrong" {
						id = testOld
					}
					outputs = append(outputs, types.Output{OutputKey: aws.String("ReleaseID"), OutputValue: aws.String(id)})
				}
				n.stacks[stack].Outputs = outputs
				done, err := ExecuteGuarded(ctx, n, p, application)
				if output == "matching" {
					if err != nil || !done {
						t.Fatalf("valid completed output refused: %v", err)
					}
				} else if err == nil || done {
					t.Fatal("unconfirmed resulting output accepted")
				}
			})
		}
	}
}

func TestPrepareGuardedRejectsInvalidBundleBeforeMutation(t *testing.T) {
	for label, change := range map[string]func(*Bundle){
		"version":            func(b *Bundle) { b.Version = "latest" },
		"missing image":      func(b *Bundle) { delete(b.Images, "grok") },
		"extra image":        func(b *Bundle) { b.Images["extra"] = b.Images["grok"] },
		"noncanonical image": func(b *Bundle) { b.Images["grok"] = "public.ecr.aws/example/mar/grok:latest" },
		"native pin":         func(b *Bundle) { b.NativeWorkerSHA = "bad" },
		"native recipe":      func(b *Bundle) { b.NativeRecipe = "bad" },
		"prepared pin":       func(b *Bundle) { b.PreparedImages["grok"] = "bad" },
	} {
		t.Run(label, func(t *testing.T) {
			n := newGuardedNative()
			a, e := InspectIdentity(context.Background(), n, "assets")
			if e != nil {
				t.Fatal(e)
			}
			app, e := InspectIdentity(context.Background(), n, "app")
			if e != nil {
				t.Fatal(e)
			}
			b := testBundle()
			change(&b)
			_, e = PrepareGuarded(context.Background(), n, b, strings.Repeat("a", 64), a, app, "https://cache/assets", "https://cache/app")
			var typed *Error
			if !errors.As(e, &typed) || typed.Reason != "release_invalid" || len(n.plans) != 0 {
				t.Fatalf("invalid bundle planned: err=%v plans=%d", e, len(n.plans))
			}
		})
	}
}
