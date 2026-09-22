// Package reviewstatus projects canonical execution and artifact state onto a
// GitHub Check. It does not schedule reviews or persist a second status model.
package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type Executions interface {
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
	GetExecutionHistory(context.Context, *sfn.GetExecutionHistoryInput, ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error)
}

type Reporter struct {
	Progress        reviewprogress.Store
	Evidence        artifacts.Store
	SFN             Executions
	ExecutionPrefix string
	Bucket          string
	// Read returns nil only for a missing object, never for an access/transport error.
	Read   func(context.Context, string) ([]byte, error)
	GitHub func(context.Context, string) (GitHub, error)
}

type Event struct {
	ExecutionARN string           `json:"execution_arn"`
	Failed       bool             `json:"failed,omitempty"`
	Join         *JoinObservation `json:"join,omitempty"`
	Detail       struct {
		ExecutionARN string `json:"executionArn"`
	} `json:"detail"`
}

// Report always reloads current execution state, including for delayed events.
// The deployed function has reserved concurrency one to serialize Check upserts.
func (r Reporter) Report(ctx context.Context, event Event) error {
	_, err := r.ReportResult(ctx, event)
	return err
}

// Result is the same artifact-derived health projection sent to GitHub, not a
// second persisted status. Unknown remains explicit when reporting cannot finish.
type Result struct {
	RunID      string `json:"run_id,omitempty"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
}

func (r Reporter) ReportResult(ctx context.Context, event Event) (Result, error) {
	ctx = telemetry.Local(ctx, "report", "")
	started := time.Now()
	finish := telemetry.Start(ctx, "report_invocation")
	result := Result{Status: "unknown"}
	err := r.report(ctx, event, &result)
	finish(err)
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "review_report_completed", "run_id", result.RunID, "status", result.Status,
		"conclusion", result.Conclusion, "reporting_failed", err != nil, "failure", reviewer.FailureMessage(err), "duration_ms", time.Since(started).Milliseconds())
	return result, err
}

func (r Reporter) report(ctx context.Context, event Event, result *Result) (retErr error) {
	arn := event.ExecutionARN
	if arn == "" {
		arn = event.Detail.ExecutionARN
	}
	prefix := r.ExecutionPrefix
	if prefix == "" || !strings.HasPrefix(arn, prefix) || strings.TrimPrefix(arn, prefix) == "" {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "reporting execution is outside the configured workflow"}
	}
	phase := telemetry.StartRequest(ctx, telemetry.Event{Name: "describe_execution", Resource: arn})
	execution, err := r.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	phase(telemetry.Event{}, err)
	if err != nil {
		return artifacts.ServiceFailure("StepFunctions", "DescribeExecution", arn, err)
	}
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(execution.Input)))
	if err != nil || req.Bucket != r.Bucket {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "review execution input is invalid"}
	}
	result.RunID = req.RunID
	telemetry.BindRun(ctx, req.RunID)
	slog.InfoContext(ctx, "review_report_execution", "run_id", req.RunID, "execution_arn", arn, "execution_status", execution.Status, "failure_notification", event.Failed)
	if event.Join != nil {
		// Capture before other reporting I/O so a later GitHub or artifact failure
		// cannot hide the gate decision. This evidence never decides review health.
		joinErr := r.retainJoin(ctx, arn, req, *event.Join)
		defer func() { retErr = errors.Join(retErr, joinErr) }()
	}
	if r.Evidence != nil {
		var trace *telemetry.Trace
		ctx, trace, err = telemetry.With(ctx, r.Evidence, r.Bucket, "runs/"+req.RunID+"/status/timing")
		if err != nil {
			defer func(e error) { retErr = errors.Join(retErr, e) }(err)
		} else {
			defer func() { retErr = errors.Join(retErr, trace.Finish()) }()
		}
	}
	owner, name, _ := prepare.ParseRepository(req.Repository) // DecodePrepare validated it.
	req.Repository = owner + "/" + name
	readKey := func(key string) ([]byte, error) {
		finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "read_status_artifact", Resource: key})
		body, err := r.Read(ctx, key)
		var response telemetry.Event
		if body != nil && err == nil {
			response.ResponseBytes, response.ResponseSHA256 = artifacts.HashBytes(body)
		}
		finish(response, err)
		slog.InfoContext(ctx, "review_report_artifact", "run_id", req.RunID, "key", key, "present", body != nil, "read_failed", err != nil)
		return body, err
	}
	if aws.ToString(execution.Output) == `"duplicate_head"` {
		return nil
	}
	preparation, err := readKey("runs/" + req.RunID + "/preparation.json")
	if err != nil {
		return err
	}
	limitReached := false
	if preparation != nil {
		var result struct {
			Duplicate bool `json:"duplicate_head"`
			Limit     bool `json:"review_limit_reached"`
		}
		if json.Unmarshal(preparation, &result) != nil {
			return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "preparation result is invalid"}
		}
		if result.Duplicate {
			return nil
		}
		limitReached = result.Limit
	}
	if limitReached {
		*result = Result{RunID: req.RunID, Status: "skipped"}
		return nil
	}
	// Admission must resolve before any visible Check or reaction. A head
	// record alone does not establish that the automatic allowance admitted it.
	if preparation == nil && execution.Status == types.ExecutionStatusRunning && !event.Failed {
		return nil
	}
	var history []types.HistoryEvent
	var next *string
	for {
		finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "execution_history_page", Resource: arn})
		page, err := r.SFN.GetExecutionHistory(ctx, &sfn.GetExecutionHistoryInput{ExecutionArn: aws.String(arn), NextToken: next, MaxResults: 1000, IncludeExecutionData: aws.Bool(false)})
		finish(telemetry.Event{}, err)
		if err != nil {
			return artifacts.ServiceFailure("StepFunctions", "GetExecutionHistory", arn, err)
		}
		history = append(history, page.Events...)
		next = page.NextToken
		if next == nil || *next == "" {
			break
		}
	}
	states := taskStates(history, req.Providers)
	var retentionErr error
	if r.Evidence != nil {
		finish := telemetry.Start(ctx, "retain_control_history")
		retentionErr = retainControlHistory(ctx, r.Evidence, r.Bucket, req.RunID, history)
		finish(retentionErr)
	}
	defer func() { retErr = errors.Join(retErr, retentionErr) }()
	terminal := execution.Status != types.ExecutionStatusRunning || event.Failed
	finished := terminal || states["Finalize"] == "success"
	check := Check{Name: CheckName, RunID: req.RunID, Status: "in_progress", Output: Output{Title: "Review in progress"}}
	// An omitted details URL defaults to the App's homepage, which can be an
	// obsolete installation callback. Keep the Check linked to the actual PR.
	check.DetailsURL = fmt.Sprintf("https://github.com/%s/pull/%d", req.Repository, req.PullNumber)
	read := func(path string) ([]byte, error) { return readKey("runs/" + req.RunID + "/" + path) }
	runRaw, err := read("run-manifest.json")
	if err != nil {
		return err
	}
	var run prepare.Manifest
	if runRaw != nil {
		if json.Unmarshal(runRaw, &run) != nil || prepare.ValidateStandaloneManifest(run) != nil || run.RunID != req.RunID || run.PullRequest != req.PullNumber || !strings.EqualFold(run.Repository.Owner+"/"+run.Repository.Name, req.Repository) {
			return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review run manifest is invalid"}
		}
		check.Head = run.HeadCommit
	} else {
		headRaw, err := read("head.json")
		if err != nil {
			return err
		}
		if headRaw != nil {
			var head struct {
				Head string `json:"head_commit"`
			}
			if json.Unmarshal(headRaw, &head) != nil || !validHead(head.Head) {
				return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review head record is invalid"}
			}
			check.Head = head.Head
		}
	}
	// No Check on a guessed head while preparation is still resolving it.
	if check.Head == "" && !terminal {
		return nil
	}
	// The trusted reporter also observes failed/unreconciled workflows, which
	// may never reach finalization. A committed reviewer success still counts.
	var checkpointErr, evidenceErr error
	defer func() { retErr = errors.Join(retErr, checkpointErr, evidenceErr) }()
	var summary strings.Builder
	if runRaw != nil {
		if scope := run.ReviewRange; scope != nil {
			fmt.Fprintf(&summary, "%s review `%s...%s` (range selected before this run: %s).\n", scope.Scope, scope.BaseCommit, run.HeadCommit, scope.Reason)
		}
		if run.ReviewRange != nil && run.ReviewRange.Scope == "incremental" {
			summary.WriteString("\nIncremental reviews cover only the listed changes; earlier findings are not reassessed or resolved.\n\n")
		}
	}
	fmt.Fprintf(&summary, "Run `%s` · PR #%d\n\n", req.RunID, req.PullNumber)
	fmt.Fprintf(&summary, "[Other reviewed commits and their Checks](https://github.com/%s/pull/%d/commits) · each commit may have a separate run.\n\n", req.Repository, req.PullNumber)
	if execution.StartDate != nil {
		check.StartedAt = execution.StartDate.UTC().Format(time.RFC3339)
		fmt.Fprintf(&summary, "Workflow admitted: %s. This clock includes preparation and task startup. Each admitted run finishes against its own reviewed commit, even after updates or merge.\n\n", check.StartedAt)
	}
	if check.Head == "" {
		summary.WriteString("Preparation failed before a review snapshot was recorded. This Check is attached to the PR's current head; it does not indicate that this commit was reviewed.\n\n")
	} else {
		fmt.Fprintf(&summary, "Review snapshot: `%s`\n\n", check.Head)
	}
	failures, action := 0, false
	add := func(label, class string) {
		level := slog.LevelInfo
		if class != "success" && class != "pending" && class != "running" && class != "not_started" {
			level = slog.LevelError
		}
		slog.Log(ctx, level, "review_report_outcome", "run_id", req.RunID, "component", label, "classification", class)
		text := outcomeText(class)
		fmt.Fprintf(&summary, "- **%s:** %s\n", label, text)
		if class != "success" && class != "pending" && class != "running" && class != "not_started" {
			failures++
		}
		if class == "authentication_required" || class == "usage_limit" {
			action = true
		}
	}
	if runRaw != nil {
		add("Preparation", "success")
	} else if terminal {
		add("Preparation", "failed")
	} else {
		add("Preparation", "running")
	}
	successes := 0
	for _, provider := range req.Providers {
		raw, err := read(manifests.ProviderAttemptPath(provider.Provider, provider.ProviderAttemptID))
		class := missingOutcome(states[provider.ReviewerKey()], finished)
		incomplete := false
		detail := ""
		if err != nil {
			evidenceErr = errors.Join(evidenceErr, fmt.Errorf("read reviewer %s: %w", provider.ReviewerKey(), err))
			class = "artifact_transfer_failed"
		} else if raw != nil {
			m, err := manifests.DecodeProviderAttempt(raw)
			if err == nil && runRaw != nil && m.Outcome == "success" {
				err = validateSuccessfulReviewer(run, runRaw, m)
				if err != nil {
					evidenceErr = errors.Join(evidenceErr, fmt.Errorf("reviewer %s: %w", provider.ReviewerKey(), err))
				}
			}
			if err != nil || m.RunID != req.RunID || m.Provider != provider.Provider || m.ProviderAttemptID != provider.ProviderAttemptID || m.ReviewerKey() != provider.ReviewerKey() {
				class = "invalid_manifest"
			} else {
				class = m.Classification
				detail = m.Failure
				incomplete = m.ExecutionEvidence != nil && !m.ExecutionEvidence.Complete
				if m.Outcome == "success" {
					successes++
				}
			}
		}
		label := provider.ReviewerKey()
		if runRaw != nil {
			label = normalize.EscapeMarkdown(run.ReviewerDisplay(provider.ReviewerKey()))
		}
		add(label, class)
		if detail != "" {
			fmt.Fprintf(&summary, "  Diagnostic: %s\n", detail)
		}
		if incomplete {
			fmt.Fprintf(&summary, "- **%s diagnostics:** incomplete capture; inspect the private evidence index for this attempt.\n", label)
		}
	}
	if successes > 0 && runRaw != nil && run.Admission != nil && r.Progress != nil {
		phase := telemetry.Start(ctx, "record_review_checkpoint")
		err := r.Progress.Complete(ctx, run.Repository.ID, run.PullRequest, *run.Admission)
		phase(err)
		if err != nil {
			checkpointErr = errors.Join(checkpointErr, fmt.Errorf("record reviewed commit: %w", err))
		}
	}
	normRaw, err := read(manifests.NormalizationAttemptPath(req.NormalizationAttemptID))
	if err != nil {
		return err
	}
	normSuccess := false
	if normRaw != nil {
		m, err := manifests.DecodeNormalizationAttempt(normRaw)
		if err != nil || m.RunID != req.RunID || m.NormalizationAttemptID != req.NormalizationAttemptID {
			add("Normalization", "invalid_manifest")
		} else {
			normSuccess = m.Outcome == "success"
			add("Normalization", m.Classification)
			if m.Failure != "" {
				fmt.Fprintf(&summary, "  Diagnostic: %s\n", m.Failure)
			}
		}
	} else if successes > 0 || !finished {
		add("Normalization", missingOutcome(states["Normalize"], finished))
	} else {
		add("Normalization", "not_started")
	}
	if states["Finalize"] == "success" {
		if normSuccess {
			add("Publication and history", "success")
		} else {
			summary.WriteString("- **Publication:** no review published because normalization did not succeed.\n- **History:** recorded.\n")
		}
	} else {
		add("Publication and history", missingOutcome(states["Finalize"], finished))
	}
	if checkpointErr != nil {
		add("Reviewed-commit checkpoint", "failed")
		summary.WriteString("  The reviewed commit could not be safely recorded. The operator should inspect the reporting error for this run.\n")
	}
	if finished {
		check.Status = "completed"
		check.Conclusion = "success"
		check.Output.Title = "Review completed"
		if failures > 0 || !normSuccess || event.Failed || execution.Status != types.ExecutionStatusRunning && execution.Status != types.ExecutionStatusSucceeded {
			check.Conclusion = "failure"
			check.Output.Title = "Review incomplete — errors occurred"
		}
		if action {
			check.Conclusion = "action_required"
			check.Output.Title = "Review incomplete — action required"
		}
		if execution.Status == types.ExecutionStatusTimedOut {
			check.Conclusion = "timed_out"
			summary.WriteString("\nThe workflow timed out. Ask the operator to inspect the execution.\n")
		}
		if execution.Status == types.ExecutionStatusAborted {
			check.Conclusion = "cancelled"
			summary.WriteString("\nThe workflow was stopped.\n")
		}
	}
	summary.WriteString("\nThis Check reports execution health, not whether the code should merge. Repository rules control mergeability. For failures, give the run ID above to the operator; retained history and AWS logs contain the diagnostic evidence.\n")
	check.Output.Summary = summary.String()
	*result = Result{RunID: req.RunID, Status: check.Status, Conclusion: check.Conclusion}
	if retentionErr != nil {
		check.Output.Summary += "\nDiagnostics incomplete: workflow timing evidence could not be retained. The operator should inspect the reporting error for this run.\n"
	}
	checkPhase := telemetry.Start(ctx, "github_check_update")
	github, err := r.GitHub(ctx, req.Repository)
	if err != nil {
		checkPhase(err)
		return err
	}
	if check.Head == "" {
		check.Head, err = github.Head(ctx, req.Repository, req.PullNumber)
		if err != nil {
			checkPhase(err)
			return err
		}
	}
	checkErr := github.Upsert(ctx, req.Repository, check)
	checkPhase(checkErr)
	// Acknowledgment is persistent, not a live-running indicator. Do not react
	// to a run that failed before producing a prepared review snapshot.
	var reactionErr error
	if runRaw != nil {
		finish := telemetry.Start(ctx, "github_trigger_reaction")
		reactionErr = github.Eyes(ctx, req.Repository, req.PullNumber)
		finish(reactionErr)
	}
	if checkErr != nil {
		return checkErr
	}
	return reactionErr
}

func missingOutcome(state string, finished bool) string {
	if state == "failed" || state == "timed_out" {
		return state
	}
	if state == "success" {
		return "missing_outcome"
	}
	if finished {
		if state == "" {
			return "not_started"
		}
		return "missing_outcome"
	}
	if state == "" {
		return "pending"
	}
	return "running"
}

func outcomeText(class string) string {
	switch class {
	case "success":
		return "finished successfully"
	case "pending":
		return "waiting to start"
	case "running":
		return "running"
	case "not_started":
		return "did not run"
	case "authentication_required":
		return "login required — ask the operator to reconnect this provider account"
	case "usage_limit":
		return "subscription usage limit reached — wait for the provider allowance to reset or update the subscription"
	case "timed_out":
		return "timed out — ask the operator to inspect the execution"
	case "cancelled":
		return "cancelled"
	case "missing_outcome":
		return "failed to record a completion outcome — ask the operator to inspect the worker and artifact uploads"
	case "invalid_manifest":
		return "invalid completion record — ask the operator to inspect the retained manifest"
	case "launch_failed":
		return "could not start — ask the operator to inspect the worker setup"
	case "artifact_transfer_failed":
		return "artifact transfer failed — ask the operator to inspect S3 access and uploads"
	case "credential_detected":
		return "output rejected by credential protection — ask the operator to investigate"
	case "invalid_output":
		return "provider returned unusable output — ask the operator to inspect the retained diagnostics"
	case "native_failed":
		return "provider process failed — ask the operator to inspect its logs"
	default:
		return "failed — ask the operator to inspect the execution logs"
	}
}

// Walk event ancestry rather than relying on interleaved Map event order.
func taskStates(events []types.HistoryEvent, selected ...[]cloudstage.ProviderWork) map[string]string {
	byID := make(map[int64]types.HistoryEvent, len(events))
	states := map[string]string{}
	instanceName := func(event types.HistoryEvent, name string) string {
		if len(selected) == 0 {
			return name
		}
		for prior := event.PreviousEventId; prior > 0; {
			parent, ok := byID[prior]
			if !ok {
				break
			}
			if detail := parent.MapIterationStartedEventDetails; detail != nil {
				i := int(detail.Index)
				if i >= 0 && i < len(selected[0]) && selected[0][i].Provider == name {
					return selected[0][i].ReviewerKey()
				}
				break
			}
			if parent.PreviousEventId >= prior {
				break
			}
			prior = parent.PreviousEventId
		}
		return name
	}
	for _, event := range events {
		byID[event.Id] = event
		if event.Type == types.HistoryEventTypeTaskStateEntered && event.StateEnteredEventDetails != nil {
			if name := stageName(aws.ToString(event.StateEnteredEventDetails.Name)); name != "" {
				states[instanceName(event, name)] = "running"
			}
		}
		status := ""
		switch event.Type {
		case types.HistoryEventTypeTaskSucceeded:
			status = "success"
		case types.HistoryEventTypeTaskFailed, types.HistoryEventTypeTaskStartFailed, types.HistoryEventTypeTaskSubmitFailed:
			status = "failed"
		case types.HistoryEventTypeTaskTimedOut:
			status = "timed_out"
		}
		if status == "" {
			continue
		}
		for prior := event.PreviousEventId; prior > 0; {
			parent, ok := byID[prior]
			if !ok {
				break
			}
			if parent.Type == types.HistoryEventTypeTaskStateEntered && parent.StateEnteredEventDetails != nil {
				if name := stageName(aws.ToString(parent.StateEnteredEventDetails.Name)); name != "" {
					states[instanceName(parent, name)] = status
				}
				break
			}
			if parent.PreviousEventId >= prior {
				break
			}
			prior = parent.PreviousEventId
		}
	}
	return states
}

func stageName(name string) string {
	for _, stage := range []string{"Admission", "Prepare", "Normalize", "Finalize"} {
		if strings.HasSuffix(name, stage) {
			return stage
		}
	}
	for _, provider := range []string{"Codex", "Claude", "Grok", "Antigravity"} {
		for _, suffix := range []string{"Review1", "Review2", "Review3", "Review"} {
			if strings.HasSuffix(name, provider+suffix) || strings.HasSuffix(name, provider+"LaunchFixture"+suffix) {
				return strings.ToLower(provider)
			}
		}
	}
	return ""
}
