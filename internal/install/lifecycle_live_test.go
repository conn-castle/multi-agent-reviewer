//go:build live

package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// TestLiveReleaseLifecycle exercises production planning, interruption and Check
// reporting. It is opt-in (build tag live plus MAR_LIFECYCLE_MODE), restricted
// to the development account, and driven by
// example-integration-tests/qualification/live.py. Packaged installation is separate.
func TestLiveReleaseLifecycle(t *testing.T) {
	mode := os.Getenv("MAR_LIFECYCLE_MODE")
	if mode == "" {
		t.Skip("explicit guarded live mode required")
	}
	if mode != "plan" && mode != "apply" && mode != "repair" {
		t.Fatal("invalid mode")
	}
	// A go test timeout panic after ExecuteChangeSet would skip Check reporting.
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < liveLifecycleTimeout+time.Minute {
		t.Fatal("live lifecycle qualification requires go test -timeout=40m")
	}
	directory, err := liveEvidenceDirectory(os.Getenv("MAR_LIFECYCLE_EVIDENCE_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	build, err := loadLiveBuild(directory)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AWS_REGION") != "us-east-1" {
		t.Fatal("live lifecycle qualification is restricted to us-east-1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), liveLifecycleTimeout)
	defer cancel()
	// The release under test must be the qualified source this test runs from.
	if err := requireLiveSource(ctx, liveQualifyScript, build.Source); err != nil {
		t.Fatal(err)
	}
	cfg, err := AWSConfig(ctx, Options{Account: liveLifecycleAccount, Region: "us-east-1", Profile: os.Getenv("AWS_PROFILE")})
	if err != nil {
		t.Fatal(err)
	}
	cf := cloudformation.NewFromConfig(cfg)
	base := &releaseCloud{updateAPI: cf, resources: cf, workflows: sfn.NewFromConfig(cfg), tasks: ecs.NewFromConfig(cfg), sender: sqs.NewFromConfig(cfg), receipts: &artifacts.S3{Client: s3.NewFromConfig(cfg)}}
	audit := &liveLifecycleAudit{releaseCloud: base, mode: mode, directory: directory, expected: map[string]bool{}, runs: map[string]bool{}}
	base.workflows = liveLifecycleWorkflows{releaseWorkflows: base.workflows, audit: audit}
	base.tasks = liveLifecycleTasks{releaseTasks: base.tasks, audit: audit}
	stack, err := findStack(ctx, cf, "MultiAgentReviewer")
	if err != nil || stack == nil {
		t.Fatalf("owned stack unavailable: %v", err)
	}
	if aws.ToString(stack.StackId) != build.StackID || stack.StackStatus != cfntypes.StackStatusUpdateComplete {
		t.Fatal("baseline stack identity/status changed")
	}
	input := &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}
	if mode != "repair" {
		// An installed candidate would skip interruption and execution and only
		// replay reports, which proves nothing about the release lifecycle.
		if releaseID(stack) != build.BaselineRelease || build.BaselineRelease == build.Candidate {
			t.Fatal("baseline release changed or already equals the candidate")
		}
		current := map[string]string{}
		for _, parameter := range stack.Parameters {
			current[aws.ToString(parameter.ParameterKey)] = aws.ToString(parameter.ParameterValue)
		}
		for _, target := range Targets {
			if current[digestParameter(target)] != build.Digests[target] {
				t.Fatal("candidate images differ from the installed images")
			}
			input.Parameters = append(input.Parameters, cfntypes.Parameter{ParameterKey: aws.String(digestParameter(target)), ParameterValue: aws.String(build.Digests[target])})
		}
		if err := requireUnchangedTemplate(ctx, cf, s3.NewFromConfig(cfg), stack, build.TemplateURL); err != nil {
			t.Fatal(err)
		}
		input.TemplateURL = aws.String(build.TemplateURL)
		input.Capabilities = []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}
	}
	if mode == "apply" {
		raw, err := os.ReadFile(filepath.Join(directory, "expected-interruptions.json"))
		if err != nil {
			t.Fatal(err)
		}
		// The outer launcher chooses which disposable reviews to prepare.
		var ids []string
		if err = json.Unmarshal(raw, &ids); err != nil || len(ids) == 0 {
			t.Fatal("explicit owned test execution list required")
		}
		// Confirm every prepared review is running before any change set exists.
		if err := audit.admit(ctx, stack, ids); err != nil {
			t.Fatal(err)
		}
		// CLI freshness is required by the outer launcher.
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
	// Production reports a refused stop without its cause; name the refusal.
	var refusal liveRefusal
	if errors.As(err, &refusal) && err.Error() != refusal.Error() {
		t.Fatalf("%v: %v", err, refusal)
	}
	if err != nil {
		t.Fatal(err)
	}
	if mode == "apply" && (!audit.stopped || !audit.executed) {
		t.Fatal("apply completed without this process interrupting work and executing the update")
	}
	if err := audit.save(mode+"-complete.json", map[string]any{"at": time.Now().UTC(), "target": build.Candidate, "outputs": outputs, "production_boundary": "ensureStack"}); err != nil {
		t.Fatal(err)
	}
}
