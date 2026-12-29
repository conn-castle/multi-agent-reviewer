package githubonboarding

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

type BrowserBuilds interface {
	ListExecutions(context.Context, *sfn.ListExecutionsInput, ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error)
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}

// InstallationBuild identifies one named installer execution.
type InstallationBuild struct {
	ID        string `json:"id"`
	Request   string `json:"request"`
	Release   string `json:"release"`
	Phase     string `json:"phase"`
	Requested int64  `json:"requested"`
}

// SavedBuild is a stored build and the exact stored value that guards its
// replacement. Build is nil when the record holds none.
type SavedBuild struct {
	Build  *InstallationBuild
	Stored string
}

// ErrBuildExists reports that another request saved its build first.
var ErrBuildExists = errors.New("installation build already exists")

// BuildStore keeps the latest build of each release and phase. LoadBuild
// returns managementconfig.ErrMissing when there is none. SaveBuild creates the
// record when before is nil and otherwise replaces only that exact record.
type BuildStore interface {
	LoadBuild(ctx context.Context, release, phase string) (SavedBuild, error)
	SaveBuild(ctx context.Context, before *SavedBuild, next InstallationBuild) error
}

func workflow(ctx context.Context, p Parameters) (string, error) {
	var machine string
	if err := ReadSetup(ctx, p, "workflow", &machine); err != nil {
		return "", err
	}
	a, err := arn.Parse(machine)
	if err != nil || a.Partition != "aws" || a.Service != "states" || a.Region == "" || len(a.AccountID) != 12 || a.Resource != "stateMachine:MultiAgentReviewerInstaller" {
		return "", fail("setup_workflow_invalid", "Installation workflow identity is invalid", nil)
	}
	return machine, nil
}
func describeBuild(ctx context.Context, client BrowserBuilds, id string) (*sfn.DescribeExecutionOutput, error) {
	result, err := client.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(id)})
	if err != nil {
		return nil, err
	}
	if result == nil || aws.ToString(result.ExecutionArn) != id {
		return nil, fail("setup_workflow_invalid", "AWS returned an unexpected installation execution", nil)
	}
	return result, nil
}

func validBuildRecord(saved *InstallationBuild, machine, release, phase string) bool {
	return saved != nil && saved.Release == release && saved.Phase == phase && len(saved.Request) == 64 &&
		saved.ID == strings.Replace(machine, ":stateMachine:", ":execution:", 1)+":"+phase+"-"+saved.Request
}

// A conditional record and a named Standard execution preserve retries across
// process crashes and uncertain responses. Native workflow identity outlives
// CodeBuild's short idempotency window; no timer guesses a new build is safe.
func StartBrowserBuild(ctx context.Context, client BrowserBuilds, p Parameters, store BuildStore, release, phase string) error {
	if len(release) != 64 || (phase != "github" && phase != "complete") {
		return fail("setup_phase_invalid", "Installation phase is invalid", nil)
	}
	machine, err := workflow(ctx, p)
	if err != nil {
		return err
	}
	current, err := store.LoadBuild(ctx, release, phase)
	missing := errors.Is(err, managementconfig.ErrMissing)
	if err != nil && !missing {
		return err
	}
	if !missing {
		saved := current.Build
		if !validBuildRecord(saved, machine, release, phase) {
			return fail("setup_workflow_invalid", "Saved installation execution is invalid", nil)
		}
		execution, err := describeBuild(ctx, client, saved.ID)
		var absent *types.ExecutionDoesNotExist
		if errors.As(err, &absent) {
			return submitBuild(ctx, client, machine, *saved)
		}
		if err != nil {
			return awsFailure(ctx, "setup_workflow_unavailable", "StepFunctions", "DescribeExecution", "installation phase", err, "Installation execution could not be checked (%s)")
		}
		switch execution.Status {
		case types.ExecutionStatusSucceeded:
			if phase == "github" {
				var progress BrowserProgress
				err := ReadSetup(ctx, p, "progress", &progress)
				if err != nil && !errors.Is(err, managementconfig.ErrMissing) {
					return err
				}
				if progress.Release == release && progress.Execution == saved.ID && awaitingGitHubApproval(progress.Phase) {
					break // The completed run deliberately stopped at an approval checkpoint.
				}
			}
			fallthrough
		case types.ExecutionStatusRunning:
			slog.DebugContext(ctx, "browser_setup_workflow_started", "phase", phase, "execution_arn", saved.ID, "reused", true, "workflow_status", string(execution.Status))
			return nil
		case types.ExecutionStatusFailed, types.ExecutionStatusTimedOut, types.ExecutionStatusAborted:
		default:
			return fail("setup_workflow_invalid", "AWS returned an unknown installation execution state", nil)
		}
	}
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		return fail("setup_identity_unavailable", "Installation request identity could not be generated", err)
	}
	token := hex.EncodeToString(random[:])
	name := phase + "-" + token
	next := InstallationBuild{ID: strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":" + name, Request: token, Release: release, Phase: phase, Requested: time.Now().Unix()}
	var before *SavedBuild
	if !missing {
		before = &current
	}
	err = store.SaveBuild(ctx, before, next)
	if errors.Is(err, ErrBuildExists) {
		// Another tab saved the next execution first. Submit that same name
		// and input, which Step Functions reuses while the execution runs.
		winner, readErr := store.LoadBuild(ctx, release, phase)
		if readErr != nil {
			return fail("setup_build_busy", "Another installation start is being recorded. Refresh and retry this same step", readErr)
		}
		if !validBuildRecord(winner.Build, machine, release, phase) {
			return fail("setup_workflow_invalid", "Saved installation execution is invalid", nil)
		}
		return submitBuild(ctx, client, machine, *winner.Build)
	}
	if err != nil {
		return fail("setup_build_busy", "Another installation start is being recorded. Refresh and retry this same step", err)
	}
	return submitBuild(ctx, client, machine, next)
}
func submitBuild(ctx context.Context, client BrowserBuilds, machine string, saved InstallationBuild) error {
	input, _ := json.Marshal(map[string]any{"env": []map[string]string{{"Name": "MAR_BROWSER_PHASE", "Value": saved.Phase, "Type": "PLAINTEXT"}, {"Name": "MAR_INSTALL_EXECUTION", "Value": saved.ID, "Type": "PLAINTEXT"}}})
	logctx.Phase(logctx.With(ctx, "release_id", logctx.Token(saved.Release), "execution_arn", logctx.ExecutionFor(machine, saved.Phase+"-"+saved.Request)), "launch_browser_setup_workflow")
	response, err := client.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String(saved.Phase + "-" + saved.Request), Input: aws.String(string(input))})
	var exists *types.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		execution, readErr := describeBuild(ctx, client, saved.ID)
		if readErr != nil {
			return readErr
		}
		if execution.Status == types.ExecutionStatusRunning || execution.Status == types.ExecutionStatusSucceeded {
			return nil
		}
		return fail("setup_execution_finished", "The earlier installation execution has finished. Retry this step to inspect its outcome", err)
	}
	if err != nil {
		return awsFailure(ctx, "setup_start_unconfirmed", "StepFunctions", "StartExecution", "installation phase", err, "Installation start was not confirmed (%s); retry this same step to reconcile it")
	}
	if response == nil || aws.ToString(response.ExecutionArn) != saved.ID {
		return fail("setup_start_unconfirmed", "AWS did not confirm the intended installation execution. Retry this same step", nil)
	}
	slog.InfoContext(ctx, "browser_setup_workflow_started", "phase", saved.Phase, "execution_arn", saved.ID, "reused", false)
	return nil
}

// BuildStatus is the installer workflow's state. While an execution runs,
// Running is that execution's ARN, the identity installer progress records,
// so a new run can be told apart from the one that reported a stop.
// StartedAt is AWS's start time for the reported (running or newest)
// execution, so elapsed time survives reloads and resets for each new run.
type BuildStatus struct {
	State, Running, Execution string
	StartedAt                 time.Time
}

func BrowserBuildStatus(ctx context.Context, client BrowserBuilds, p Parameters, store BuildStore, release string) (BuildStatus, error) {
	machine, err := workflow(ctx, p)
	if err != nil {
		return BuildStatus{}, err
	}
	prefix := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":"
	// The workflow history includes manual renewals and builds still queued
	// before a worker can update the saved execution ARN. Do not infer absence
	// of active work from github/complete request records or a stale SSM ARN.
	var newest *sfn.DescribeExecutionOutput
	for _, filter := range []types.ExecutionStatus{types.ExecutionStatusRunning, ""} {
		listed, err := client.ListExecutions(ctx, &sfn.ListExecutionsInput{StateMachineArn: aws.String(machine), StatusFilter: filter, MaxResults: 1})
		var missing *types.StateMachineDoesNotExist
		if errors.As(err, &missing) {
			return BuildStatus{State: "WORKFLOW_MISSING"}, nil
		}
		if err != nil {
			return BuildStatus{}, awsFailure(ctx, "setup_workflow_unavailable", "StepFunctions", "ListExecutions", "installation workflow", err, "Installation workflow history could not be checked (%s)")
		}
		if listed == nil {
			return BuildStatus{}, fail("setup_workflow_invalid", "AWS returned no installation workflow history", nil)
		}
		for _, execution := range listed.Executions {
			if !strings.HasPrefix(aws.ToString(execution.ExecutionArn), prefix) || execution.StartDate == nil {
				return BuildStatus{}, fail("setup_workflow_invalid", "AWS returned invalid installation workflow history", nil)
			}
			if execution.Status == types.ExecutionStatusRunning {
				return BuildStatus{State: "RUNNING", Running: aws.ToString(execution.ExecutionArn), StartedAt: *execution.StartDate}, nil
			}
			if filter == types.ExecutionStatusRunning {
				return BuildStatus{}, fail("setup_workflow_invalid", "AWS returned a non-running execution for active installation work", nil)
			}
			newest = &sfn.DescribeExecutionOutput{ExecutionArn: execution.ExecutionArn, StartDate: execution.StartDate, Status: execution.Status}
		}
	}
	ids := []string{}
	seen := map[string]bool{}
	var id string
	if err := ReadSetup(ctx, p, "execution", &id); err != nil && !errors.Is(err, managementconfig.ErrMissing) {
		return BuildStatus{}, err
	} else if err == nil {
		ids = append(ids, id)
		seen[id] = true
	}
	pending := int64(0)
	for _, phase := range []string{"github", "complete"} {
		record, err := store.LoadBuild(ctx, release, phase)
		if errors.Is(err, managementconfig.ErrMissing) {
			continue
		}
		if err != nil {
			return BuildStatus{}, err
		}
		attempt := record.Build
		if attempt == nil || attempt.Release != release || attempt.Phase != phase {
			return BuildStatus{}, fail("setup_workflow_invalid", "Saved installation execution is invalid", nil)
		}
		if !seen[attempt.ID] {
			ids = append(ids, attempt.ID)
			seen[attempt.ID] = true
		}
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, prefix) {
			return BuildStatus{}, fail("setup_workflow_invalid", "Installation execution belongs to another workflow", nil)
		}
		execution, err := describeBuild(ctx, client, id)
		var absent *types.ExecutionDoesNotExist
		if errors.As(err, &absent) {
			for _, phase := range []string{"github", "complete"} {
				r, e := store.LoadBuild(ctx, release, phase)
				if e == nil && r.Build != nil && r.Build.ID == id && r.Build.Requested > pending {
					pending = r.Build.Requested
				}
			}
			continue
		}
		if err != nil {
			return BuildStatus{}, awsFailure(ctx, "setup_workflow_unavailable", "StepFunctions", "DescribeExecution", "installation phase", err, "Installation execution could not be checked (%s)")
		}
		if execution.StartDate == nil {
			return BuildStatus{}, fail("setup_workflow_invalid", "Installation execution has no start time", nil)
		}
		if execution.Status == types.ExecutionStatusRunning {
			return BuildStatus{State: "RUNNING", Running: id, StartedAt: *execution.StartDate}, nil
		}
		if newest == nil || execution.StartDate.After(*newest.StartDate) {
			newest = execution
		}
	}
	if newest == nil {
		if pending > 0 {
			return BuildStatus{State: "START_UNCONFIRMED"}, nil
		}
		return BuildStatus{}, nil
	}
	if pending > 0 && pending >= newest.StartDate.Unix() {
		return BuildStatus{State: "START_UNCONFIRMED"}, nil
	}
	switch newest.Status {
	case types.ExecutionStatusSucceeded, types.ExecutionStatusFailed, types.ExecutionStatusTimedOut, types.ExecutionStatusAborted:
		return BuildStatus{State: string(newest.Status), Execution: aws.ToString(newest.ExecutionArn), StartedAt: *newest.StartDate}, nil
	default:
		return BuildStatus{}, fail("setup_workflow_invalid", "AWS returned an unknown installation execution state", nil)
	}
}
