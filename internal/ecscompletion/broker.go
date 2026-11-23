// Package ecscompletion completes existing native ECS .sync stages. It never
// launches tasks or maintains active ownership. Tokens stay in trusted memory.
package ecscompletion

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

const TokenEnv = "MAR_ECS_COMPLETION_TOKEN"
const BrokerEnv = "MAR_ECS_COMPLETION_BROKER"
const DeadlineEnv = "MAR_ECS_COMPLETION_DEADLINE"

func capability(token string) string {
	sum := sha256.Sum256([]byte("mar/ecs-sync/root-completion/v1\x00" + token))
	return hex.EncodeToString(sum[:])
}

type Request struct {
	TaskARN          string `json:"task_arn"`
	Capability       string `json:"capability"`
	NativeTerminated bool   `json:"native_terminated"`
	ResultSHA256     string `json:"result_sha256"`
}

type Result struct {
	TaskARN      string `json:"task_arn"`
	RunID        string `json:"run_id"`
	Stage        string `json:"stage"`
	ResultSHA256 string `json:"committed_result_sha256"`
}

type Definition struct {
	Stage   string `json:"stage"`
	Image   string `json:"image"`
	Fixture bool   `json:"fixture"`
}

type Tasks interface {
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}
type States interface {
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
	SendTaskSuccess(context.Context, *sfn.SendTaskSuccessInput, ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error)
}

type Broker struct {
	Tasks             Tasks
	States            States
	Store             artifacts.Store
	Cluster, Bucket   string
	ExecutionPrefixes []string
	CanaryPrefix      string
	Definitions       map[string]Definition
	StopOnlyTasks     map[string]StopOnlyTask
	Now               func() time.Time
}

// Handle uses only canonical DescribeTasks overrides and execution input as
// authority. All errors are fixed text: SDK diagnostics can contain the token.
// Late/duplicate callbacks fail explicitly; no native work or registry rebind.
func (b Broker) Handle(ctx context.Context, r Request) (Result, error) {
	fail := func(reason string) (Result, error) {
		return Result{}, errors.New("trusted ECS completion failed: " + reason)
	}
	if !r.NativeTerminated || !artifacts.ValidSHA256(r.Capability) || !artifacts.ValidSHA256(r.ResultSHA256) || !canonicalTask(b.Cluster, r.TaskARN) {
		return fail("invalid_request")
	}
	out, err := b.Tasks.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(b.Cluster), Tasks: []string{r.TaskARN}})
	if err != nil || out == nil || len(out.Failures) != 0 || len(out.Tasks) != 1 {
		return fail("task_inspection")
	}
	t := out.Tasks[0]
	d, ok := b.Definitions[aws.ToString(t.TaskDefinitionArn)]
	if !ok || aws.ToString(t.TaskArn) != r.TaskARN || aws.ToString(t.ClusterArn) != b.Cluster || aws.ToString(t.LastStatus) != "RUNNING" || aws.ToString(t.DesiredStatus) != "RUNNING" || t.StartedAt == nil || !trustedGroup(aws.ToString(t.Group), b.ExecutionPrefixes) || len(t.Containers) != 1 {
		return fail("task_identity")
	}
	c := t.Containers[0]
	image, digest, pinned := strings.Cut(d.Image, "@")
	if !pinned || image == "" || !strings.HasPrefix(digest, "sha256:") || !artifacts.ValidSHA256(strings.TrimPrefix(digest, "sha256:")) || aws.ToString(c.Name) != "host" || aws.ToString(c.Image) != d.Image || aws.ToString(c.ImageDigest) != digest {
		return fail("pinned_image")
	}
	env, err := hostOverrides(t)
	if err != nil || env[TokenEnv] == "" || subtle.ConstantTimeCompare([]byte(r.Capability), []byte(capability(env[TokenEnv]))) != 1 {
		return fail("root_capability")
	}
	ex, err := b.States.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: t.Group})
	if err != nil || ex == nil || ex.Status != st.ExecutionStatusRunning || ex.StartDate == nil || aws.ToString(ex.ExecutionArn) != aws.ToString(t.Group) || aws.ToString(ex.StateMachineArn) != groupMachine(aws.ToString(t.Group)) {
		return fail("execution_identity")
	}
	ctx = maintenance.WithParent(ctx, aws.ToString(t.Group))
	ctx = logctx.ReviewExecution(logctx.With(ctx, logctx.TaskARN, logctx.LogTaskARN(r.TaskARN)), aws.ToString(t.Group))
	now := time.Now()
	if b.Now != nil {
		now = b.Now()
	}
	deadline, err := time.Parse(time.RFC3339Nano, env[DeadlineEnv])
	if err != nil || !now.Before(deadline) || !now.Before(ex.StartDate.Add(time.Hour)) {
		return fail("original_deadline")
	}
	// PR1 owns MAR_EXECUTION_DEADLINE. When stacked it must agree with the
	// original execution start, rather than granting a fresh hour on redrive.
	if v := env["MAR_EXECUTION_DEADLINE"]; v != "" {
		original, err := time.Parse(time.RFC3339Nano, v)
		if err != nil || !original.Equal(ex.StartDate.Add(time.Hour)) || !now.Before(original) {
			return fail("execution_deadline")
		}
	}
	if original := ex.StartDate.Add(time.Hour); original.Before(deadline) {
		deadline = original
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ctx = bounded
	input, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(ex.Input)))
	if err != nil || input.Bucket != b.Bucket {
		return fail("execution_input")
	}
	raw := []byte(env[cloudstage.RequestEnv])
	ctx = cloudstage.WorkContext(ctx, d.Stage, raw, aws.ToString(t.Group))
	logctx.Phase(ctx, "verify_completion_evidence")
	completion, err := cloudstage.DecodeCompletion(ctx, d.Stage, raw, b.Store)
	if err != nil {
		return fail("attempt_identity")
	}
	canary := b.CanaryPrefix != "" && strings.HasPrefix(aws.ToString(t.Group), b.CanaryPrefix)
	if err := completion.Match(ctx, d.Fixture, canary, input, b.Store); err != nil {
		return fail("attempt_identity")
	}
	sum, err := completion.Result(ctx, b.Store)
	if err != nil || sum != r.ResultSHA256 {
		return fail("committed_result")
	}
	result := Result{TaskARN: r.TaskARN, RunID: input.RunID, Stage: d.Stage, ResultSHA256: sum}
	body, err := json.Marshal(result)
	if err != nil {
		return fail("callback_encoding")
	}
	// AWS atomically consumes the current token. No durable callback state is
	// needed. If delivery is ambiguous the root exits nonzero and .sync's
	// existing failure/STOPPED path remains responsible before acceptance.
	_, err = b.States.SendTaskSuccess(ctx, &sfn.SendTaskSuccessInput{TaskToken: aws.String(env[TokenEnv]), Output: aws.String(string(body))}, func(o *sfn.Options) { o.RetryMaxAttempts = 1 })
	if err != nil {
		return fail("callback_delivery")
	}
	return result, nil
}

func hostOverrides(t et.Task) (map[string]string, error) {
	if t.Overrides == nil || len(t.Overrides.ContainerOverrides) != 1 || aws.ToString(t.Overrides.ContainerOverrides[0].Name) != "host" {
		return nil, errors.New("invalid host overrides")
	}
	out := map[string]string{}
	for _, e := range t.Overrides.ContainerOverrides[0].Environment {
		name := aws.ToString(e.Name)
		if _, exists := out[name]; exists {
			return nil, errors.New("duplicate host override")
		}
		out[name] = aws.ToString(e.Value)
	}
	return out, nil
}

var executionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

func trustedGroup(group string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if !strings.Contains(prefix, ":execution:") || !strings.HasSuffix(prefix, "-") {
			continue
		}
		if !strings.HasPrefix(group, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(group, prefix)
		machineSuffix, name, ok := strings.Cut(suffix, ":")
		if ok && executionName.MatchString(machineSuffix) && executionName.MatchString(name) {
			return true
		}
	}
	return false
}

func groupMachine(group string) string {
	at := strings.LastIndexByte(group, ':')
	if at < 0 {
		return ""
	}
	return strings.Replace(group[:at], ":execution:", ":stateMachine:", 1)
}

func canonicalTask(cluster, task string) bool {
	parts := strings.Split(cluster, ":")
	if len(parts) != 6 || parts[2] != "ecs" || !strings.HasPrefix(parts[5], "cluster/") {
		return false
	}
	prefix := strings.Join(parts[:5], ":") + ":task/" + strings.TrimPrefix(parts[5], "cluster/") + "/"
	id := strings.TrimPrefix(task, prefix)
	if !strings.HasPrefix(task, prefix) || len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}
