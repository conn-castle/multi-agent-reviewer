package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

var errLivePlanReady = errors.New("live release plan validated; stopped before interruption")

type liveLifecycleAudit struct {
	*releaseCloud
	mode, directory string
	stopped         bool
	expected        map[string]bool
}

func (c *liveLifecycleAudit) save(name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.directory, name), append(raw, '\n'), 0600)
}
func (c *liveLifecycleAudit) interruptWork(ctx context.Context, stack *cfntypes.Stack, target string, out io.Writer) error {
	inventory, err := c.inventory(ctx, stack)
	if err != nil {
		return err
	}
	if c.mode == "plan" {
		if err := c.save("plan-ready.json", map[string]any{"target": target, "stack_id": aws.ToString(stack.StackId), "baseline_release": releaseID(stack), "validated_at": time.Now().UTC(), "mutations_to_work": 0, "workflows": len(inventory.machines)}); err != nil {
			return err
		}
		return errLivePlanReady
	}
	// This test may interrupt only the explicitly prepared disposable test runs.
	active := []string{}
	for _, machine := range inventory.machines {
		ids, err := c.executions(ctx, machine, sfntypes.ExecutionStatusRunning)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !c.expected[id] {
				return fmt.Errorf("unexpected active workflow; refusing test interruption: %s", id)
			}
			active = append(active, id)
		}
	}
	if len(active) != len(c.expected) {
		return errors.New("expected test reviews are not all active; no complete live interruption proof")
	}
	if err := c.save("interruption-before.json", map[string]any{"at": time.Now().UTC(), "active": active}); err != nil {
		return err
	}
	if err := c.releaseCloud.interruptWork(ctx, stack, target, out); err != nil {
		return err
	}
	c.stopped = true
	return c.save("interruption-confirmed.json", map[string]any{"at": time.Now().UTC(), "active_workflows_stopped": active, "target": target, "workflows_and_tasks_terminal": true})
}
func (c *liveLifecycleAudit) ExecuteChangeSet(ctx context.Context, in *cloudformation.ExecuteChangeSetInput, opts ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	if c.mode != "apply" || !c.stopped {
		return nil, errors.New("test refuses update without completed production interruption")
	}
	if err := c.save("execute-start.json", map[string]any{"at": time.Now().UTC(), "change_set": aws.ToString(in.ChangeSetName)}); err != nil {
		return nil, err
	}
	return c.updateAPI.ExecuteChangeSet(ctx, in, opts...)
}

// TestLiveReleaseLifecycle exercises production planning, interruption and Check
// reporting. It is opt-in, restricted to the development account, and driven by
// example-integration-tests/qualification/live.py. Packaged installation is separate.
func TestLiveReleaseLifecycle(t *testing.T) {
	mode := os.Getenv("MAR_LIFECYCLE_MODE")
	if mode == "" {
		t.Skip("explicit guarded live mode required")
	}
	if mode != "plan" && mode != "apply" && mode != "repair" {
		t.Fatal("invalid mode")
	}
	directory := os.Getenv("MAR_LIFECYCLE_EVIDENCE_DIR")
	if !filepath.IsAbs(directory) || !strings.Contains(filepath.ToSlash(directory), "/.agent-layer/tmp/") {
		t.Fatal("absolute scratch directory required")
	}
	raw, err := os.ReadFile(filepath.Join(directory, "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	var build struct {
		Candidate       string            `json:"candidate"`
		TemplateURL     string            `json:"template_url"`
		Digests         map[string]string `json:"digests"`
		StackID         string            `json:"baseline_stack_id"`
		BaselineRelease string            `json:"baseline_release"`
	}
	if err = json.Unmarshal(raw, &build); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(build.Candidate) || len(build.Digests) != 9 || !strings.HasPrefix(build.TemplateURL, "https://marassets-artifacts82dd59a1-83bwr83nzjve.s3.us-east-1.amazonaws.com/development/") || !strings.Contains(build.TemplateURL, "?versionId=") {
		t.Fatal("unrecognized candidate/template")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	if os.Getenv("AWS_REGION") != "us-east-1" {
		t.Fatal("live lifecycle qualification is restricted to us-east-1")
	}
	cfg, err := AWSConfig(ctx, Options{Account: "333344445555", Region: "us-east-1", Profile: os.Getenv("AWS_PROFILE")})
	if err != nil {
		t.Fatal(err)
	}
	cf := cloudformation.NewFromConfig(cfg)
	base := &releaseCloud{updateAPI: cf, resources: cf, workflows: sfn.NewFromConfig(cfg), tasks: ecs.NewFromConfig(cfg), reporter: lambda.NewFromConfig(cfg)}
	audit := &liveLifecycleAudit{releaseCloud: base, mode: mode, directory: directory, expected: map[string]bool{}}
	stack, err := findStack(ctx, cf, "MultiAgentReviewer")
	if err != nil || stack == nil {
		t.Fatalf("owned stack unavailable: %v", err)
	}
	if aws.ToString(stack.StackId) != build.StackID || stack.StackStatus != cfntypes.StackStatusUpdateComplete {
		t.Fatal("baseline stack identity/status changed")
	}
	input := &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}
	if mode != "repair" {
		if releaseID(stack) != build.BaselineRelease {
			t.Fatal("baseline release changed")
		}
		input.TemplateURL = aws.String(build.TemplateURL)
		input.Capabilities = []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}
		for target, digest := range build.Digests {
			if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(digest) || !map[string]bool{"trusted": true, "codex": true, "claude": true, "antigravity": true, "grok": true, "muse": true, "webhook": true, "review-status": true, "management": true}[target] {
				t.Fatal("invalid image digest")
			}
			parts := strings.Split(target, "-")
			key := ""
			for _, part := range parts {
				key += strings.ToUpper(part[:1]) + part[1:]
			}
			input.Parameters = append(input.Parameters, cfntypes.Parameter{ParameterKey: aws.String(key + "Digest"), ParameterValue: aws.String(digest)})
		}
	}
	if mode == "apply" {
		raw, err := os.ReadFile(filepath.Join(directory, "expected-interruptions.json"))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		if err = json.Unmarshal(raw, &ids); err != nil || len(ids) != 2 {
			t.Fatal("explicit owned test execution list required")
		}
		inventory, err := audit.inventory(ctx, stack)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			matches := false
			for _, machine := range inventory.reviews {
				matches = matches || executionBelongs(id, machine)
			}
			if !matches || audit.expected[id] {
				t.Fatal("expected execution identity is not a unique owned review")
			}
			audit.expected[id] = true
		}
		// Candidate identity, qualification and CLI freshness are required by the outer launcher.
	} else if mode == "repair" && releaseID(stack) != build.Candidate {
		t.Fatal("requested release is not installed")
	}
	outputs, err := ensureStack(ctx, audit, input, build.Candidate, os.Stdout)
	if mode == "plan" {
		if !errors.Is(err, errLivePlanReady) {
			t.Fatalf("plan was not safely prepared: %v", err)
		}
		t.Log("production plan checks passed; no work stopped or update executed")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.save(mode+"-complete.json", map[string]any{"at": time.Now().UTC(), "target": build.Candidate, "outputs": outputs, "production_boundary": "ensureStack"}); err != nil {
		t.Fatal(err)
	}
}
