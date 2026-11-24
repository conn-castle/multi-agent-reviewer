package ecscompletion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

type memory struct {
	objects map[string][]byte
	putErr  error
}

func (m *memory) HeadBucket(context.Context, string) error { return nil }
func (m *memory) PutImmutable(_ context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	if m.putErr != nil {
		return m.putErr
	}
	if _, ok := m.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	n, got := artifacts.HashBytes(body)
	if n != size || got != sum {
		return artifacts.ErrIntegrity
	}
	m.objects[key] = body
	return nil
}
func (m *memory) GetExact(_ context.Context, _, key string, w io.Writer, max int64) (int64, string, error) {
	body, ok := m.objects[key]
	if !ok {
		return 0, "", errors.New("missing")
	}
	if int64(len(body)) > max {
		return 0, "", errors.New("oversized")
	}
	_, err := w.Write(body)
	n, sum := artifacts.HashBytes(body)
	return n, sum, err
}
func (m *memory) GetVerified(ctx context.Context, bucket, key string, w io.Writer, n int64, sum string) error {
	body, ok := m.objects[key]
	if !ok {
		return errors.New("missing")
	}
	size, sha := artifacts.HashBytes(body)
	if n != size || sha != sum {
		return artifacts.ErrIntegrity
	}
	_, err := w.Write(body)
	return err
}
func (m *memory) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	_, ok := m.objects[key]
	return ok, nil
}

type services struct {
	task    et.Task
	ex      sfn.DescribeExecutionOutput
	calls   int
	sendErr error
	output  string
}

func (s *services) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	return &ecs.DescribeTasksOutput{Tasks: []et.Task{s.task}}, nil
}
func (s *services) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &s.ex, nil
}
func (s *services) SendTaskSuccess(_ context.Context, in *sfn.SendTaskSuccessInput, opts ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
	s.calls++
	s.output = aws.ToString(in.Output)
	if aws.ToString(in.TaskToken) != "PRIVATE_SYNTHETIC_TOKEN" {
		return nil, errors.New("wrong token")
	}
	if s.sendErr != nil {
		return nil, s.sendErr
	}
	if s.calls > 1 {
		return nil, errors.New("TaskTimedOut")
	}
	return &sfn.SendTaskSuccessOutput{}, nil
}

func brokerFixture(t *testing.T) (Broker, Request, *services, *memory, []byte) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	store := &memory{objects: map[string][]byte{}}
	run := prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: "abcdefghijklmnop", Repository: prepare.RepositoryIdentity{ID: 1, Owner: "acme", Name: "widget"}, PullRequest: 1, SelectedReviewers: []string{"codex"}, BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40), PreparedAt: now.Format(time.RFC3339)}
	for _, path := range []string{"checkout.tar.gz", "diff.patch", "input/metadata.json", "input/review.md"} {
		n, sum := artifacts.HashBytes([]byte("fixture"))
		run.Artifacts = append(run.Artifacts, prepare.Artifact{Path: path, SizeBytes: n, SHA256: sum})
	}
	if err := prepare.ValidateStandaloneManifest(run); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(run)
	store.objects["runs/abcdefghijklmnop/run-manifest.json"] = body
	input := cloudstage.PrepareRequest{RunID: run.RunID, Bucket: "mar-dev-bucket", Repository: "acme/widget", PullNumber: 1, ConsolidationAttemptID: "normalization001", Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001", ProductOutcome: "usage_limit"}}}
	raw, _ := json.Marshal(cloudstage.ReviewRequest{RunID: run.RunID, Bucket: input.Bucket, Provider: "codex", ProviderAttemptID: "codexattempt0001", Fixture: true, ProductOutcome: "usage_limit"})
	if _, err := cloudstage.Review(ctx, raw, cloudstage.Host{Store: store}); err != nil {
		t.Fatal(err)
	}
	inputBody, _ := json.Marshal(input)
	cluster := "arn:aws:ecs:us-east-1:123456789012:cluster/review"
	arn := "arn:aws:ecs:us-east-1:123456789012:task/review/" + strings.Repeat("a", 32)
	group := "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-j2EExb6HMc0p:abcdefghijklmnop"
	definition := "arn:aws:ecs:us-east-1:123456789012:task-definition/review:1"
	image := "registry/review@sha256:" + strings.Repeat("b", 64)
	api := &services{task: et.Task{TaskArn: aws.String(arn), ClusterArn: aws.String(cluster), Group: aws.String(group), TaskDefinitionArn: aws.String(definition), StartedAt: &now, LastStatus: aws.String("RUNNING"), DesiredStatus: aws.String("RUNNING"), Containers: []et.Container{{Name: aws.String("host"), Image: aws.String(image), ImageDigest: aws.String("sha256:" + strings.Repeat("b", 64))}}, Overrides: &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Name: aws.String("host"), Environment: []et.KeyValuePair{{Name: aws.String(TokenEnv), Value: aws.String("PRIVATE_SYNTHETIC_TOKEN")}, {Name: aws.String(cloudstage.RequestEnv), Value: aws.String(string(raw))}, {Name: aws.String(DeadlineEnv), Value: aws.String(now.Add(30 * time.Minute).Format(time.RFC3339Nano))}}}}}}, ex: sfn.DescribeExecutionOutput{ExecutionArn: aws.String(group), StateMachineArn: aws.String(groupMachine(group)), Status: st.ExecutionStatusRunning, StartDate: &now, Input: aws.String(string(inputBody))}}
	b := Broker{Tasks: api, States: api, Store: store, Cluster: cluster, Bucket: input.Bucket, ExecutionPrefixes: []string{"arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-"}, Definitions: map[string]Definition{definition: {Stage: "review", Image: image, Fixture: true}}, Now: func() time.Time { return now }}
	sum, err := cloudstage.CompletionResult(ctx, "review", raw, store)
	if err != nil {
		t.Fatal(err)
	}
	return b, Request{TaskARN: arn, Capability: capability("PRIVATE_SYNTHETIC_TOKEN"), NativeTerminated: true, ResultSHA256: sum}, api, store, raw
}

func TestBrokerPublicBoundary(t *testing.T) {
	for _, name := range []string{"valid", "forged capability", "unattested", "wrong task", "wrong group", "wrong definition", "wrong image", "wrong digest", "attempt mismatch", "missing result", "different result", "late", "expired original hour", "delivery failure"} {
		t.Run(name, func(t *testing.T) {
			b, r, api, store, _ := brokerFixture(t)
			switch name {
			case "forged capability":
				r.Capability = strings.Repeat("0", 64)
			case "unattested":
				r.NativeTerminated = false
			case "wrong task":
				api.task.TaskArn = aws.String(r.TaskARN + "b")
			case "wrong group":
				api.task.Group = aws.String("arn:aws:states:us-east-1:123456789012:execution:Other-ABC:abcdefghijklmnop")
			case "wrong definition":
				api.task.TaskDefinitionArn = aws.String("untrusted")
			case "wrong image":
				api.task.Containers[0].Image = aws.String("registry/evil")
			case "wrong digest":
				api.task.Containers[0].ImageDigest = aws.String("sha256:" + strings.Repeat("c", 64))
			case "attempt mismatch":
				api.ex.Input = aws.String(strings.ReplaceAll(aws.ToString(api.ex.Input), "codexattempt0001", "codexattempt0002"))
			case "missing result":
				delete(store.objects, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json")
			case "different result":
				r.ResultSHA256 = strings.Repeat("0", 64)
			case "late":
				b.Now = func() time.Time { return api.ex.StartDate.Add(31 * time.Minute) }
			case "expired original hour":
				b.Now = func() time.Time { return api.ex.StartDate.Add(time.Hour) }
			case "delivery failure":
				api.sendErr = errors.New("TaskTimedOut PRIVATE_SYNTHETIC_TOKEN")
			}
			logs := logbudgettest.Capture(t, "ecs-completion")
			if name == "valid" {
				ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
				raw, err := logctxtest.Invoke(t, ctx, logctx.LambdaWithStart(b.Handle), r)
				var result Result
				if err == nil {
					err = json.Unmarshal(raw, &result)
				}
				if err != nil || result.TaskARN != r.TaskARN || result.ResultSHA256 != r.ResultSHA256 || api.calls != 1 {
					t.Fatalf("result=%+v error=%v calls=%d", result, err, api.calls)
				}
				if strings.Contains(api.output, "PRIVATE_SYNTHETIC_TOKEN") || strings.Contains(api.output, r.Capability) {
					t.Fatal("callback output leaked secret")
				}
				logbudgettest.Check(t, logbudget.Completion, logs.Bytes())
				if _, err := b.Handle(context.Background(), r); err == nil {
					t.Fatal("duplicate callback accepted")
				}
			} else {
				_, err := b.Handle(context.Background(), r)
				if err == nil {
					t.Fatal("invalid callback accepted")
				}
				if strings.Contains(err.Error(), "PRIVATE_SYNTHETIC_TOKEN") {
					t.Fatal("error leaked token")
				}
				if name != "delivery failure" && api.calls != 0 {
					t.Fatal("invalid request reached callback API")
				}
			}
		})
	}
}

func TestBrokerMatchesWorkflowFixtureOutcomeTransformations(t *testing.T) {
	for _, mode := range []string{"review", "extract"} {
		for _, tc := range []struct {
			name, scheduled, actual  string
			canary, recovery, reject bool
		}{
			{"default fixture", "", "success", false, false, false},
			{"injected fixture", "usage_limit", "usage_limit", false, false, false},
			{"original canary", "usage_limit", "usage_limit", true, false, false},
			{"resumed canary", "usage_limit", "success", true, true, false},
			{"ordinary fixture recovery", "usage_limit", "usage_limit", false, true, false},
			{"ordinary fixture cannot override injection", "usage_limit", "success", false, true, true},
			{"resumed canary cannot repeat injection", "usage_limit", "usage_limit", true, true, true},
			{"default fixture cannot inject failure", "", "usage_limit", false, false, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				b, req, api, store, _ := brokerFixture(t)
				var input cloudstage.PrepareRequest
				if err := json.Unmarshal([]byte(aws.ToString(api.ex.Input)), &input); err != nil {
					t.Fatal(err)
				}
				input.Providers[0].ProductOutcome = tc.scheduled
				if tc.recovery {
					input.Recovery = &cloudstage.RecoveryReference{Generation: 1}
				}
				body, _ := json.Marshal(input)
				api.ex.Input = aws.String(string(body))
				fixturePrefix := "arn:aws:states:us-east-1:123456789012:execution:FixtureMachine4389872B-"
				b.CanaryPrefix = "arn:aws:states:us-east-1:123456789012:execution:ResumeCanaryMachine9EC194D0-"
				b.ExecutionPrefixes = []string{fixturePrefix, b.CanaryPrefix}
				prefix := fixturePrefix
				if tc.canary {
					prefix = b.CanaryPrefix
				}
				group := prefix + "j2EExb6HMc0p:abcdefghijklmnop"
				api.task.Group, api.ex.ExecutionArn, api.ex.StateMachineArn = aws.String(group), aws.String(group), aws.String(groupMachine(group))
				d := b.Definitions[aws.ToString(api.task.TaskDefinitionArn)]
				d.Stage = mode
				b.Definitions[aws.ToString(api.task.TaskDefinitionArn)] = d
				var raw []byte
				p := input.Providers[0]
				if mode == "review" {
					raw, _ = json.Marshal(cloudstage.ReviewRequest{RunID: input.RunID, Bucket: input.Bucket, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, Fixture: true, ProductOutcome: tc.actual})
				} else {
					raw, _ = json.Marshal(cloudstage.NormalizeRequest{RunID: input.RunID, Bucket: input.Bucket, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: input.ConsolidationAttemptID, Fixture: true, ProductOutcome: tc.actual})
				}
				api.task.Overrides.ContainerOverrides[0].Environment[1].Value = aws.String(string(raw))
				var err error
				req.ResultSHA256, err = cloudstage.CompletionResult(context.Background(), mode, raw, store)
				if err != nil {
					t.Fatal(err)
				}
				_, err = b.Handle(context.Background(), req)
				if tc.reject {
					if err == nil || err.Error() != "trusted ECS completion failed: attempt_identity" || api.calls != 0 {
						t.Fatalf("invalid fixture identity accepted: error=%v calls=%d", err, api.calls)
					}
				} else if err != nil || api.calls != 1 {
					t.Fatalf("legitimate fixture completion rejected: error=%v calls=%d", err, api.calls)
				}
			})
		}
	}
}

func TestBrokerRejectsDuplicateOrOmittedNormalizeProviders(t *testing.T) {
	for _, kind := range []string{"duplicate reviewer", "duplicate attempt", "omitted provider", "unknown reviewer"} {
		t.Run(kind, func(t *testing.T) {
			b, req, api, _, _ := brokerFixture(t)
			var input cloudstage.PrepareRequest
			_ = json.Unmarshal([]byte(aws.ToString(api.ex.Input)), &input)
			input.Providers = append(input.Providers, cloudstage.ProviderWork{Provider: "claude", ProviderAttemptID: "claudeattempt001"})
			body, _ := json.Marshal(input)
			api.ex.Input = aws.String(string(body))
			work := append([]cloudstage.ProviderWork(nil), input.Providers...)
			switch kind {
			case "duplicate reviewer":
				work[1] = work[0]
			case "duplicate attempt":
				work[1].ProviderAttemptID = work[0].ProviderAttemptID
			case "omitted provider":
				work = work[:1]
			case "unknown reviewer":
				work[1].ReviewerID = "other-reviewer"
			}
			raw, _ := json.Marshal(cloudstage.ConsolidateRequest{RunID: input.RunID, Bucket: input.Bucket, Repository: input.Repository, PullNumber: input.PullNumber, ConsolidationAttemptID: input.ConsolidationAttemptID, Providers: work, Fixture: true})
			api.task.Overrides.ContainerOverrides[0].Environment[1].Value = aws.String(string(raw))
			d := b.Definitions[aws.ToString(api.task.TaskDefinitionArn)]
			d.Stage = "normalize"
			b.Definitions[aws.ToString(api.task.TaskDefinitionArn)] = d
			if _, err := b.Handle(context.Background(), req); err == nil || err.Error() != "trusted ECS completion failed: attempt_identity" || api.calls != 0 {
				t.Fatalf("provider mismatch accepted: error=%v calls=%d", err, api.calls)
			}
		})
	}
}

type inputReadCounter struct {
	*memory
	reads int
}

func (s *inputReadCounter) GetVerified(ctx context.Context, bucket, key string, w io.Writer, n int64, sum string) error {
	if strings.HasSuffix(key, "/execution-input.json") {
		s.reads++
	}
	return s.memory.GetVerified(ctx, bucket, key, w, n, sum)
}

func TestBrokerHydratesNormalizeRequestOnce(t *testing.T) {
	b, req, api, store, _ := brokerFixture(t)
	var input cloudstage.PrepareRequest
	body := []byte(aws.ToString(api.ex.Input))
	if err := json.Unmarshal(body, &input); err != nil {
		t.Fatal(err)
	}
	store.objects["runs/"+input.RunID+"/execution-input.json"] = body
	n, sum := artifacts.HashBytes(body)
	raw, _ := json.Marshal(cloudstage.ConsolidateRequest{RunID: input.RunID, Bucket: input.Bucket, Repository: input.Repository, PullNumber: input.PullNumber, ConsolidationAttemptID: input.ConsolidationAttemptID, StoredInput: &manifests.FixedObjectIdentity{SizeBytes: n, SHA256: sum}, Fixture: true})
	var err error
	req.ResultSHA256, err = cloudstage.CompletionResult(context.Background(), "normalize", raw, store)
	if err != nil {
		t.Fatal(err)
	}
	api.task.Overrides.ContainerOverrides[0].Environment[1].Value = aws.String(string(raw))
	d := b.Definitions[aws.ToString(api.task.TaskDefinitionArn)]
	d.Stage = "normalize"
	b.Definitions[aws.ToString(api.task.TaskDefinitionArn)] = d
	counter := &inputReadCounter{memory: store}
	b.Store = counter
	if _, err := b.Handle(context.Background(), req); err != nil || api.calls != 1 || counter.reads != 1 {
		t.Fatalf("normalize completion: error=%v callback calls=%d stored input reads=%d", err, api.calls, counter.reads)
	}
}

func TestBrokerCloudFormationExecutionNames(t *testing.T) {
	const namespace = "arn:aws:states:us-east-1:123456789012:execution:"
	machines := []string{"ReviewMachine49B6703C", "FixtureMachine4389872B", "ResumeCanaryMachine9EC194D0"}
	for _, machine := range machines {
		for _, stackPrefix := range []string{"", "MultiAgentReviewer-"} {
			t.Run(stackPrefix+machine, func(t *testing.T) {
				b, r, api, _, _ := brokerFixture(t)
				b.ExecutionPrefixes = nil
				for _, id := range machines {
					b.ExecutionPrefixes = append(b.ExecutionPrefixes, namespace+id+"-")
				}
				group := namespace + stackPrefix + machine + "-j2EExb6HMc0p:abcdefghijklmnop"
				api.task.Group = aws.String(group)
				api.ex.ExecutionArn = aws.String(group)
				api.ex.StateMachineArn = aws.String(groupMachine(group))
				result, err := b.Handle(context.Background(), r)
				if stackPrefix == "" {
					if err != nil || result.TaskARN != r.TaskARN || api.calls != 1 {
						t.Fatalf("real CFN name rejected: result=%+v error=%v calls=%d", result, err, api.calls)
					}
				} else if err == nil || err.Error() != "trusted ECS completion failed: task_identity" || api.calls != 0 {
					t.Fatalf("stack-prefixed name was not rejected at task identity: error=%v calls=%d", err, api.calls)
				}
			})
		}
	}
}

func TestStoppedWriterRetainsOnlyTrustedImmutableEvidence(t *testing.T) {
	b, r, api, store, _ := brokerFixture(t)
	detail := map[string]any{"clusterArn": b.Cluster, "taskArn": r.TaskARN, "group": aws.ToString(api.task.Group), "taskDefinitionArn": strings.TrimSuffix(aws.ToString(api.task.TaskDefinitionArn), ":1") + ":99", "lastStatus": "STOPPED", "desiredStatus": "STOPPED", "stoppedAt": time.Now().UTC(), "stopCode": "EssentialContainerExited", "overrides": map[string]any{TokenEnv: "PRIVATE_SYNTHETIC_TOKEN"}}
	event := map[string]any{"source": "aws.ecs", "detail-type": "ECS Task State Change", "detail": detail}
	raw, _ := json.Marshal(event)
	for i := 0; i < 2; i++ {
		if err := b.RetainStopped(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
	}
	proof := store.objects[taskproof.Key(r.TaskARN)]
	if strings.Contains(string(proof), "PRIVATE_SYNTHETIC_TOKEN") || strings.Contains(string(proof), "overrides") {
		t.Fatal("STOPPED evidence leaked overrides")
	}
	if err := taskproof.Confirm(context.Background(), store, b.Bucket, b.Cluster, r.TaskARN, aws.ToString(api.task.Group)); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"clusterArn", "taskArn", "group", "taskDefinitionArn", "lastStatus", "desiredStatus"} {
		old := detail[field]
		detail[field] = "wrong"
		raw, _ := json.Marshal(event)
		if err := b.RetainStopped(context.Background(), raw); err == nil {
			t.Fatalf("untrusted %s accepted", field)
		}
		detail[field] = old
	}
}

func TestStoppedWriterLogsEachAcceptedDeliveryWithKillEvidence(t *testing.T) {
	// A valid ARN for a long cluster name exceeds the 128-byte token screen.
	const (
		cluster    = "arn:aws:ecs:us-east-1:123456789012:cluster/review-ccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		task       = "arn:aws:ecs:us-east-1:123456789012:task/review-ccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		group      = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-A:review-31"
		definition = "arn:aws:ecs:us-east-1:123456789012:task-definition/review:1"
		started    = "2026-11-20T20:56:42Z"
		stopped    = "2026-11-20T20:57:43Z"
		secret     = "PRIVATE_SYNTHETIC_TOKEN"
	)
	host := func(extra string) string { return `[{"name":"host","lastStatus":"STOPPED"` + extra + `}]` }
	for _, tt := range []struct {
		name, code, reason, taskStart, containers string
		level, stoppedReason, containerReason     string
		exit                                      any
	}{
		{name: "workflow", code: "UserInitiated", reason: "MAR: workflow review-31 has ended", containers: host(`,"exitCode":143`), level: "WARN", stoppedReason: "workflow_ended", exit: float64(143)},
		{name: "sign-in text on a covered task", code: "UserInitiated", reason: "hosted authentication aborted", containers: host(`,"exitCode":0`), level: "ERROR", exit: float64(0)},
		{name: "operator", code: "UserInitiated", reason: secret, containers: host(`,"exitCode":0`), level: "ERROR", exit: float64(0)},
		{name: "MISLEADING prefix", code: "UserInitiated", reason: "MAR: workflow other-review has ended", containers: host(`,"exitCode":137`), level: "ERROR", exit: float64(137)},
		{name: "workflow marker on platform stop", code: "TerminationNotice", reason: "MAR: workflow review-31 has ended", taskStart: started, containers: host(""), level: "ERROR"},
		{name: "scheduler", code: "ServiceSchedulerInitiated", taskStart: started, containers: host(`,"exitCode":false,"reason":[true]`), level: "ERROR"},
		{name: "spot", code: "SpotInterruption", containers: host(`,"startedAt":"` + started + `","exitCode":null`), level: "ERROR"},
		{name: "OOM container", code: "EssentialContainerExited", containers: host(`,"exitCode":137,"reason":"OutOfMemoryError: ` + secret + `"`), level: "ERROR", containerReason: "out_of_memory", exit: float64(137)},
		{name: "OOM task", code: "EssentialContainerExited", reason: "container killed due to memory usage", taskStart: started, containers: host(""), level: "ERROR", stoppedReason: "out_of_memory"},
		{name: "OOM token", code: "EssentialContainerExited", reason: "OutOfMemoryError", taskStart: started, containers: host(""), level: "ERROR", stoppedReason: "out_of_memory"},
		{name: "generic 137", code: "EssentialContainerExited", reason: "Essential container in task exited", containers: host(`,"exitCode":137,"reason":"OutOfMemoryErrorXYZ"`)},
		{name: "ordinary nonzero", code: "EssentialContainerExited", containers: host(`,"exitCode":1`)},
		{name: "pre-start", code: "TaskFailedToStart", taskStart: started, reason: "OutOfMemoryError", containers: host(`,"exitCode":137`)},
		{name: "start absent", code: "UserInitiated", containers: host(`,"startedAt":null,"exitCode":false`)},
		{name: "malformed optionals", code: "UserInitiated", taskStart: secret, containers: host(`,"startedAt":12,"exitCode":0.5`)},
		{name: "malformed containers", code: "UserInitiated", taskStart: started, containers: `{"name":"host"}`},
		{name: "host running", code: "UserInitiated", taskStart: started, containers: `[{"name":"host","lastStatus":"RUNNING","exitCode":0}]`},
		{name: "host missing", code: "UserInitiated", taskStart: started, containers: `[{"name":"sidecar","lastStatus":"STOPPED","exitCode":0}]`},
		{name: "host ambiguous", code: "UserInitiated", taskStart: started, containers: `[{"name":"host","lastStatus":"STOPPED","exitCode":0},{"name":"host"}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "ecs-stopped"))
			defer slog.SetDefault(old)
			store := &memory{objects: map[string][]byte{}}
			b := Broker{Store: store, Bucket: "test-bucket", Cluster: cluster, ExecutionPrefixes: []string{"arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-"}, Definitions: map[string]Definition{definition: {Stage: "review"}}}
			detail := map[string]any{"clusterArn": cluster, "taskArn": task, "group": group, "taskDefinitionArn": definition, "lastStatus": "STOPPED", "desiredStatus": "STOPPED", "stoppedAt": stopped, "stopCode": tt.code, "startedAt": tt.taskStart, "stoppedReason": tt.reason, "containers": json.RawMessage(tt.containers), "overrides": secret}
			event := map[string]any{"source": "aws.ecs", "detail-type": "ECS Task State Change", "detail": detail}
			ctx := context.Background()
			// A valid-looking kill in another namespace must not write or log.
			detail["clusterArn"] = "wrong"
			untrusted, _ := json.Marshal(event)
			if err := b.RetainStopped(ctx, untrusted); err == nil || err.Error() != "ECS stop event outside trusted namespace" || len(store.objects) != 0 || logs.Len() != 0 {
				t.Fatalf("untrusted receipt: err=%v logs=%s", err, logs.String())
			}
			detail["clusterArn"] = cluster
			raw, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			denied := errors.New("PRIVATE_WRITE_FAILURE")
			store.putErr = denied
			if err := b.RetainStopped(ctx, raw); !errors.Is(err, denied) || !strings.HasSuffix(err.Error(), "upload could not be reconciled") ||
				len(store.objects) != 0 || strings.Contains(logs.String(), `"msg":"task_killed"`) {
				t.Fatalf("failed receipt wrote kill or changed error: %v, logs=%s", err, logs.String())
			}
			store.putErr = nil
			for range 2 {
				if err := b.RetainStopped(ctx, raw); err != nil {
					t.Fatal(err)
				}
			}
			want := `{"version":"ecs-stopped.v1","cluster_arn":"` + cluster + `","task_arn":"` + task + `","group":"` + group + `","task_definition_arn":"` + definition + `","stopped_at":"` + stopped + `","stop_code":"` + tt.code + `"}`
			if got := string(store.objects[taskproof.Key(task)]); got != want || len(store.objects) != 1 {
				t.Fatalf("immutable receipt changed: %s", got)
			}
			var killed []map[string]any
			for _, line := range strings.Split(logs.String(), "\n") {
				if line == "" {
					continue
				}
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatal(err)
				}
				if record["msg"] == "task_killed" {
					killed = append(killed, record)
				}
			}
			if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), "MAR: workflow") {
				t.Fatalf("unscreened event text: %s", logs.String())
			}
			if tt.level == "" {
				if len(killed) != 0 {
					t.Fatalf("unexpected kill: %v", killed)
				}
				return
			}
			logctxtest.RequireCommon(t, killed, "ecs-stopped")
			// No deduplication: each accepted delivery writes the line.
			if len(killed) != 2 {
				t.Fatalf("want one kill per accepted delivery, got %v", killed)
			}
			for _, line := range killed {
				if line["task_arn"] != task || line["stop_code"] != tt.code || line["level"] != tt.level || line["exit_code"] != tt.exit {
					t.Fatalf("incorrect kill fields: %v", line)
				}
				for key, want := range map[string]string{"stopped_reason": tt.stoppedReason, "container_reason": tt.containerReason} {
					if got, present := line[key]; (want != "" && got != want) || (want == "" && present) {
						t.Fatalf("incorrect %s: %v", key, line)
					}
				}
			}
			// A conflicting delivery retains the original integrity error and no kill.
			logs.Reset()
			detail["stoppedAt"] = started
			conflict, _ := json.Marshal(event)
			if err := b.RetainStopped(ctx, conflict); !errors.Is(err, artifacts.ErrIntegrity) || strings.Contains(logs.String(), `"msg":"task_killed"`) || string(store.objects[taskproof.Key(task)]) != want {
				t.Fatalf("conflicting STOPPED receipt: err=%v logs=%s", err, logs.String())
			}
		})
	}
}

// The receipt holds no kill details, so a later delivery that carries them
// must still be evaluated after an earlier one created the receipt.
func TestStoppedWriterLogsKillFromLaterDeliveryOfExistingReceipt(t *testing.T) {
	const (
		cluster    = "arn:aws:ecs:us-east-1:123456789012:cluster/review"
		task       = "arn:aws:ecs:us-east-1:123456789012:task/review/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		definition = "arn:aws:ecs:us-east-1:123456789012:task-definition/review:1"
	)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "ecs-stopped"))
	defer slog.SetDefault(old)
	store := &memory{objects: map[string][]byte{}}
	b := Broker{Store: store, Bucket: "test-bucket", Cluster: cluster, ExecutionPrefixes: []string{"arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-"}, Definitions: map[string]Definition{definition: {Stage: "review"}}}
	delivery := func(container string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"source": "aws.ecs", "detail-type": "ECS Task State Change", "detail": map[string]any{
			"clusterArn": cluster, "taskArn": task, "group": "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-A:review-31",
			"taskDefinitionArn": definition, "lastStatus": "STOPPED", "desiredStatus": "STOPPED", "stoppedAt": "2026-11-20T20:57:43Z",
			"stopCode": "SpotInterruption", "containers": json.RawMessage(container)}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if err := b.RetainStopped(context.Background(), delivery(`[{"name":"host","lastStatus":"STOPPED"}]`)); err != nil || len(store.objects) != 1 || len(logctxtest.Without(t, logs.Bytes(), "work_phase")) != 0 {
		t.Fatalf("first delivery without kill details: err=%v objects=%d logs=%s", err, len(store.objects), logs.String())
	}
	if err := b.RetainStopped(context.Background(), delivery(`[{"name":"host","lastStatus":"STOPPED","exitCode":137}]`)); err != nil {
		t.Fatal(err)
	}
	var lines []map[string]any
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "task_killed" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["task_arn"] != task ||
		lines[0]["stop_code"] != "SpotInterruption" || lines[0]["exit_code"] != float64(137) {
		t.Fatalf("later qualifying delivery was not reported: %s", logs.String())
	}
}
