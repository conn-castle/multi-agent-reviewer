package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

type resumeCloud struct {
	calls, descriptions, executions atomic.Int32
	urls                            []string
}

func resumeCloudAPI(t *testing.T, bundle install.Bundle) (*cloudformation.Client, *resumeCloud) {
	t.Helper()
	oldOperation := strings.Repeat("a", 64)
	observed := &resumeCloud{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed.calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		id := r.Form.Get("StackName")
		switch action := r.Form.Get("Action"); action {
		case "DescribeStacks":
			bindings := `<Parameters></Parameters><Outputs><member><OutputKey>Bucket</OutputKey><OutputValue>history-bucket</OutputValue></member><member><OutputKey>RepositoryName</OutputKey><OutputValue>images</OutputValue></member></Outputs>`
			if id == "app" {
				bindings = `<Parameters><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>history-bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member></Parameters>`
			}
			release := strings.Repeat("c", 64)
			if id == "assets" {
				release = bundle.ID()
			}
			bindings = strings.Replace(bindings, "<Parameters>", "<Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>"+release+"</ParameterValue></member>", 1)
			fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>%s</StackId><StackName>%s</StackName><CreationTime>2026-10-01T00:00:00Z</CreationTime><StackStatus>UPDATE_COMPLETE</StackStatus><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags>%s</member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, id, id, bindings)
		case "ListStackResources":
			fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><LogicalResourceId>History</LogicalResourceId><ResourceType>AWS::DynamoDB::Table</ResourceType><PhysicalResourceId>retained-history</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`)
		case "GetTemplate":
			fmt.Fprint(w, `<GetTemplateResponse><GetTemplateResult><TemplateBody>{"Resources":{}}</TemplateBody></GetTemplateResult></GetTemplateResponse>`)
		case "CreateChangeSet":
			observed.urls = append(observed.urls, r.Form.Get("TemplateURL"))
			fmt.Fprint(w, `<CreateChangeSetResponse><CreateChangeSetResult/></CreateChangeSetResponse>`)
		case "DescribeChangeSet":
			observed.descriptions.Add(1)
			name := r.Form.Get("ChangeSetName")
			status := `<Status>CREATE_COMPLETE</Status><ExecutionStatus>AVAILABLE</ExecutionStatus><Changes><member><ResourceChange><Action>Modify</Action><LogicalResourceId>Task</LogicalResourceId><ResourceType>AWS::ECS::TaskDefinition</ResourceType><Replacement>True</Replacement></ResourceChange></member></Changes>`
			if name == "mar-"+oldOperation+"-assets" {
				status = `<Status>FAILED</Status><ExecutionStatus>UNAVAILABLE</ExecutionStatus><StatusReason>No updates are to be performed</StatusReason>`
			}
			fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><StackId>%s</StackId><ChangeSetId>native-%s</ChangeSetId><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters>%s</DescribeChangeSetResult></DescribeChangeSetResponse>`, id, name, bundle.ID(), status)
		case "ExecuteChangeSet":
			observed.executions.Add(1)
			fmt.Fprint(w, `<ExecuteChangeSetResponse><ExecuteChangeSetResult/></ExecuteChangeSetResponse>`)
		default:
			t.Errorf("unexpected CloudFormation action %q", action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	api := cloudformation.NewFromConfig(syntheticConfig(server.URL))
	return api, observed
}

func TestApplyInspectsCachedResumePlan(t *testing.T) {
	for _, tampered := range []bool{false, true} {
		t.Run(fmt.Sprintf("tampered=%t", tampered), func(t *testing.T) {
			ctx := context.Background()
			bundle := fixtureCandidate().Bundle
			oldOperation := strings.Repeat("a", 64)
			api, observed := resumeCloudAPI(t, bundle)
			assets, err := install.InspectIdentity(ctx, api, "assets")
			if err != nil {
				t.Fatal(err)
			}
			app, err := install.InspectIdentity(ctx, api, "app")
			if err != nil {
				t.Fatal(err)
			}
			old, err := install.PrepareGuarded(ctx, api, bundle, oldOperation, assets, app, "https://recovery.test/assets", "https://recovery.test/app")
			if err != nil {
				t.Fatal(err)
			}
			if ready, err := install.InspectGuarded(ctx, api, &old); err != nil || !ready {
				t.Fatalf("inspect original plan: ready=%v err=%v", ready, err)
			}
			prepared, err := install.ReprepareGuarded(ctx, api, bundle, old, strings.Repeat("b", 64), old.AssetsTemplate, old.AppTemplate)
			if err != nil {
				t.Fatal(err)
			}
			// Derive the expected accepted plan through the same public guard
			// boundary, without manufacturing a fingerprint or a ready flag.
			want := prepared
			if ready, err := install.InspectGuarded(ctx, api, &want); err != nil || !ready {
				t.Fatalf("inspect fresh resume plan: ready=%v err=%v", ready, err)
			}
			if !old.AssetsNoop || old.ChangesHash == "" || prepared.AssetsNoop || prepared.ChangesHash != "" {
				t.Fatal("fixture must exercise omitted inspection fields after a prior no-op plan")
			}
			if tampered {
				prepared.AppTemplate += "/tampered"
			}
			cache := memoryRecovery()
			o := &Operation{ID: strings.Repeat("e", 64), Attempt: 2, Phase: "apply", ApplyStarted: true, Hold: true, PlanHash: old.Hash, Backup: &Backup{ID: "original-backup", InventoryKey: "original-inventory", Hold: true}, Native: map[string]string{
				"image-index":         strconv.Itoa(len(install.Targets)),
				"plan-inspected":      "operations/original-inspected.json",
				"resume-replan":       "true",
				"resume-plan-attempt": "2",
				"resume-plan-hash":    prepared.Hash,
				"assets-complete":     "true",
			}}
			preparedKey := fmt.Sprintf("operations/%s/resume-plan-%d-prepared.json", o.ID, o.Attempt)
			inspectedKey := fmt.Sprintf("operations/%s/resume-plan-%d-inspected.json", o.ID, o.Attempt)
			for key, value := range map[string]any{o.Native["plan-inspected"]: old, preparedKey: prepared, "original-inventory": map[string]string{"history": "preserve"}} {
				if _, err := cache.Write(ctx, key, value); err != nil {
					t.Fatal(err)
				}
			}
			retained := map[string]encryptedObject{}
			for key, object := range cache.API.(*encryptedCache).objects {
				retained[key] = object
			}
			before := string(mustJSON(o))
			beforeCalls, beforeDescriptions := observed.calls.Load(), observed.descriptions.Load()
			done, err := (&AWS{CFN: api, Cache: cache}).Apply(ctx, o)
			if done || observed.executions.Load() != 0 {
				t.Fatalf("resume inspection must not complete apply or execute stacks: done=%v executions=%d", done, observed.executions.Load())
			}
			objects := cache.API.(*encryptedCache).objects
			for key, original := range retained {
				if !reflect.DeepEqual(objects[key], original) {
					t.Fatalf("recovery input %q was changed or removed", key)
				}
			}
			if tampered {
				if err == nil || !strings.Contains(err.Error(), "guarded plan fingerprint mismatch") {
					t.Fatalf("tampered resume plan must fail its fingerprint: %v", err)
				}
				if string(mustJSON(o)) != before || len(objects) != len(retained) || observed.calls.Load() != beforeCalls {
					t.Fatal("rejected fingerprint advanced resume state, wrote a plan, or called CloudFormation")
				}
				return
			}
			if err != nil {
				t.Fatalf("valid cached prepared resume plan was rejected: %v", err)
			}
			if observed.descriptions.Load()-beforeDescriptions != 2 {
				t.Fatal("resume inspection did not inspect both native change sets")
			}
			if o.Native["plan-inspected"] != inspectedKey || o.PlanHash != want.Hash || o.PlanHash == old.Hash || o.Native["resume-replan"] != "" || o.Native["assets-complete"] != "" {
				t.Fatalf("resume inspection did not accept the fresh plan: %+v", o)
			}
			if !o.Hold || !o.ApplyStarted || o.Backup.ID != "original-backup" || o.Backup.InventoryKey != "original-inventory" || !o.Backup.Hold || o.Native["resume-plan-attempt"] != "2" {
				t.Fatal("resume inspection discarded recovery protection")
			}
			raw, err := cache.Read(ctx, inspectedKey, 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			var saved install.GuardedPlan
			if err := json.Unmarshal(raw, &saved); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(saved, want) || len(objects) != len(retained)+1 {
				t.Fatalf("saved resume plan differs from public inspection: %+v", saved)
			}
		})
	}
}
