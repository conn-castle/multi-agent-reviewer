package ecscompletion

import (
	"reflect"
	"strings"
	"testing"
)

func TestCompactDefinitionsPreserveExactPinsAndFixtureOwnership(t *testing.T) {
	compact := `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["repo@sha256:first","repo@sha256:second"],"definitions":[{"name":"review:7","stage":"review","image":0},{"name":"fixture:12","stage":"normalize","image":1,"fixture":true}]}`
	got, err := DecodeDefinitions([]byte(compact))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Definition{"arn:aws:ecs:us-east-1:123456789012:task-definition/review:7": {Stage: "review", Image: "repo@sha256:first"}, "arn:aws:ecs:us-east-1:123456789012:task-definition/fixture:12": {Stage: "normalize", Image: "repo@sha256:second", Fixture: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuration changed exact ownership pins: %+v", got)
	}
	if _, allowed := got["arn:aws:ecs:us-east-1:123456789012:task-definition/review:8"]; allowed {
		t.Fatal("another task revision became trusted")
	}
}

func TestCompactDefinitionsRejectAmbiguousOrIncompletePins(t *testing.T) {
	for _, body := range []string{
		`{"version":2,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"untrusted/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:0","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review"}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":1}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0},{"name":"review:1","stage":"normalize","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"auth","image":0}]}`,
	} {
		if _, err := DecodeDefinitions([]byte(body)); err == nil {
			t.Fatal("invalid configuration accepted", body)
		}
	}
}

const (
	stopOnlyCluster = "arn:aws:ecs:us-east-1:123456789012:cluster/MultiAgentReviewer-Cluster-AbCdEf"
	stopOnlyStack   = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/a10ca680-74aa-11ed-afa5-12a876543210"
	stopOnlyValid   = `{"prefix":"MultiAgentReviewer",` +
		`"workflows":[{"families":["PrepareTask07F4C9F1","FinalizeTaskC1F747AA"],"machines":["ReviewMachine49B6703C","ResumeCanaryMachine9EC194D0"]},` +
		`{"families":["CodexCatalogTask5D3B3E9F"],"machines":["ModelCatalogMachine1E2D3C4B"]}],` +
		`"auth":{"CodexConnectionA0BDCA1D":"CodexAuthTaskB8995914","GrokConnection1E2D3C4B":"GrokAuthTaskA5ABA866"},` +
		`"sql":{"family":"multi-agent-reviewer-lifecycle-sql","stack":"` + stopOnlyStack + `"}}`
)

func TestStopOnlyTasksBindEachFamilyToItsOwnGroups(t *testing.T) {
	got, err := DecodeStopOnlyTasks([]byte(stopOnlyValid), stopOnlyCluster)
	if err != nil {
		t.Fatal(err)
	}
	definitions := "arn:aws:ecs:us-east-1:123456789012:task-definition/"
	executions := "arn:aws:states:us-east-1:123456789012:execution:"
	review := []string{executions + "ReviewMachine49B6703C-", executions + "ResumeCanaryMachine9EC194D0-"}
	want := map[string]StopOnlyTask{
		definitions + "MultiAgentReviewerPrepareTask07F4C9F1":      {family: "MultiAgentReviewerPrepareTask07F4C9F1", executions: review},
		definitions + "MultiAgentReviewerFinalizeTaskC1F747AA":     {family: "MultiAgentReviewerFinalizeTaskC1F747AA", executions: review},
		definitions + "MultiAgentReviewerCodexCatalogTask5D3B3E9F": {family: "MultiAgentReviewerCodexCatalogTask5D3B3E9F", executions: []string{executions + "ModelCatalogMachine1E2D3C4B-"}},
		definitions + "MultiAgentReviewerCodexAuthTaskB8995914":    {family: "MultiAgentReviewerCodexAuthTaskB8995914", executions: []string{executions + "CodexConnectionA0BDCA1D-"}, directAuth: true},
		definitions + "MultiAgentReviewerGrokAuthTaskA5ABA866":     {family: "MultiAgentReviewerGrokAuthTaskA5ABA866", executions: []string{executions + "GrokConnection1E2D3C4B-"}, directAuth: true},
		definitions + "multi-agent-reviewer-lifecycle-sql":         {family: "multi-agent-reviewer-lifecycle-sql", stack: stopOnlyStack},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("allowlist bindings changed:\n got %+v\nwant %+v", got, want)
	}
}

// The writer fails startup on any of these, so the infrastructure test "the
// synthesized stop-only allowlist satisfies the writer's decoder" must keep
// the generated allowlist clear of each of them.
func TestStopOnlyTasksRejectInvalidAllowlists(t *testing.T) {
	replace := func(old, new string) string {
		if !strings.Contains(stopOnlyValid, old) {
			t.Fatalf("test fixture lacks %q", old)
		}
		return strings.Replace(stopOnlyValid, old, new, 1)
	}
	foreignStack := func(old, new string) string {
		return replace(stopOnlyStack, strings.Replace(stopOnlyStack, old, new, 1))
	}
	for _, tc := range []struct{ name, body, cluster string }{
		{name: "malformed", body: stopOnlyValid[:len(stopOnlyValid)-1]},
		{name: "null", body: "null"},
		{name: "empty object", body: "{}"},
		{name: "trailing document", body: stopOnlyValid + "{}"},
		{name: "unknown field", body: replace(`{"prefix"`, `{"extra":1,"prefix"`)},
		{name: "oversized", body: stopOnlyValid + strings.Repeat(" ", 4097-len(stopOnlyValid))},
		{name: "no workflows", body: replace(stopOnlyValid[strings.Index(stopOnlyValid, `"workflows"`):strings.Index(stopOnlyValid, `"auth"`)], `"workflows":[],`)},
		{name: "workflow without families", body: replace(`"families":["CodexCatalogTask5D3B3E9F"]`, `"families":[]`)},
		{name: "workflow without machines", body: replace(`"machines":["ModelCatalogMachine1E2D3C4B"]`, `"machines":[]`)},
		{name: "no sign-in families", body: replace(stopOnlyValid[strings.Index(stopOnlyValid, `"auth"`):strings.Index(stopOnlyValid, `"sql"`)], `"auth":{},`)},
		{name: "no SQL family", body: replace(`"family":"multi-agent-reviewer-lifecycle-sql",`, "")},
		{name: "no SQL stack", body: replace(`,"stack":"`+stopOnlyStack+`"`, "")},
		{name: "duplicate family in a workflow", body: replace(`"FinalizeTaskC1F747AA"]`, `"FinalizeTaskC1F747AA","PrepareTask07F4C9F1"]`)},
		{name: "duplicate family across workflows", body: replace(`"families":["CodexCatalogTask5D3B3E9F"]`, `"families":["PrepareTask07F4C9F1"]`)},
		{name: "sign-in family also in a workflow", body: replace(`"GrokAuthTaskA5ABA866"`, `"CodexCatalogTask5D3B3E9F"`)},
		{name: "two machines for one sign-in family", body: replace(`"GrokAuthTaskA5ABA866"`, `"CodexAuthTaskB8995914"`)},
		{name: "SQL family also prefixed", body: replace(`"family":"multi-agent-reviewer-lifecycle-sql"`, `"family":"MultiAgentReviewerPrepareTask07F4C9F1"`)},
		{name: "empty family", body: replace(`"PrepareTask07F4C9F1"`, `""`)},
		{name: "empty sign-in family", body: replace(`"GrokAuthTaskA5ABA866"`, `""`)},
		{name: "family with a separator", body: replace(`"PrepareTask07F4C9F1"`, `"PrepareTask07F4C9F1:3"`)},
		{name: "family with a path", body: replace(`"CodexAuthTaskB8995914"`, `"../CodexAuthTaskB8995914"`)},
		{name: "prefix with a path", body: replace(`"prefix":"MultiAgentReviewer"`, `"prefix":"Multi/AgentReviewer"`)},
		{name: "family over 255 characters", body: replace(`"PrepareTask07F4C9F1"`, `"`+strings.Repeat("F", 256-len("MultiAgentReviewer"))+`"`)},
		{name: "SQL family with a separator", body: replace(`"multi-agent-reviewer-lifecycle-sql"`, `"multi-agent-reviewer-lifecycle-sql:1"`)},
		{name: "empty machine", body: replace(`"ModelCatalogMachine1E2D3C4B"`, `""`)},
		{name: "machine with a separator", body: replace(`"ModelCatalogMachine1E2D3C4B"`, `"ModelCatalogMachine1E2D3C4B:x"`)},
		{name: "machine over 80 characters", body: replace(`"ReviewMachine49B6703C"`, `"`+strings.Repeat("M", 81)+`"`)},
		{name: "sign-in machine with a separator", body: replace(`"CodexConnectionA0BDCA1D"`, `"CodexConnection:A0BDCA1D"`)},
		{name: "sign-in machine over 80 characters", body: replace(`"GrokConnection1E2D3C4B"`, `"`+strings.Repeat("G", 81)+`"`)},
		{name: "stack in another account", body: foreignStack("123456789012", "987654321098")},
		{name: "stack in another Region", body: foreignStack("us-east-1", "us-west-2")},
		{name: "stack in another partition", body: foreignStack("arn:aws:", "arn:aws-cn:")},
		{name: "stack ARN of another service", body: foreignStack(":cloudformation:", ":ecs:")},
		{name: "bare stack prefix", body: foreignStack("MultiAgentReviewer/a10ca680-74aa-11ed-afa5-12a876543210", "")},
		{name: "cluster is not a cluster ARN", body: stopOnlyValid, cluster: "arn:aws:ecs:us-east-1:123456789012:service/MultiAgentReviewer"},
		{name: "cluster outside an account", body: stopOnlyValid, cluster: "arn:aws:ecs:us-east-1:*:cluster/MultiAgentReviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := tc.cluster
			if cluster == "" {
				cluster = stopOnlyCluster
			}
			if got, err := DecodeStopOnlyTasks([]byte(tc.body), cluster); err == nil || got != nil {
				t.Fatalf("invalid allowlist accepted: %+v", got)
			}
		})
	}
	// An environment from before the allowlist existed configures no log-only family.
	if got, err := DecodeStopOnlyTasks(nil, stopOnlyCluster); err != nil || got != nil {
		t.Fatalf("missing allowlist: %+v %v", got, err)
	}
}
