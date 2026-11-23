// Package reviewstatus projects canonical execution and artifact state onto a
// GitHub Check. It does not schedule reviews or persist a second status model.
package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/release"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type Executions interface {
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
	GetExecutionHistory(context.Context, *sfn.GetExecutionHistoryInput, ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error)
}

type Reporter struct {
	Published           func(context.Context, cloudstage.PrepareRequest) (bool, error)
	Recovery            func(context.Context, string) (reviewprogress.Recovery, error)
	RecordRecoveryCheck func(context.Context, string, int64, int64) error
	OfferResume         func(context.Context, cloudstage.PrepareRequest, string) (bool, error)
	ManagementURL       string
	Progress            reviewprogress.Store
	Evidence            artifacts.Store
	SFN                 Executions
	ExecutionPrefix     string
	Bucket              string
	// Read returns nil only for a missing object, never for an access/transport error.
	Read   func(context.Context, string) ([]byte, error)
	GitHub func(context.Context, string) (GitHub, error)
}

type Event struct {
	CheckAction     *CheckActionRequest `json:"check_action,omitempty"`
	ExecutionARN    string              `json:"execution_arn"`
	Failed          bool                `json:"failed,omitempty"`
	WorkflowFailure *WorkflowFailure    `json:"workflow_failure,omitempty"`
	Join            *JoinObservation    `json:"join,omitempty"`
	// FixtureJoin retains only the join verdict of a fixture execution. The
	// execution's frozen provider outcomes must all be fixture outcomes.
	FixtureJoin bool `json:"fixture_join,omitempty"`
	// Extraction requests one branch's typed extraction result instead of a
	// Check update. It never reaches the native-provider reconciler.
	Extraction *ExtractionReport `json:"extraction,omitempty"`
	// Normalization probes aggregate startup without writing a Check.
	Normalization *NormalizationRetryProbe `json:"normalization,omitempty"`
	// Finalization only proves startup safety; it never reports publication.
	Finalization *FinalizationRetryProbe `json:"finalization,omitempty"`
	// ProviderBranch names the branch whose native review this Check update
	// follows; the result then also carries that branch's verified native
	// outcome, so the workflow need not launch extraction to skip a failure.
	ProviderBranch *BranchIdentity `json:"provider_branch,omitempty"`
	// StageStartedAt is overwritten by SFN from a once-captured host timestamp.
	StageStartedAt    string `json:"stage_started_at,omitempty"`
	ExecutionDeadline string `json:"execution_deadline,omitempty"`
	Detail            struct {
		ExecutionARN string `json:"executionArn"`
	} `json:"detail"`
}

// WorkflowFailure is the safe part of a caught Admission or Prepare task
// failure. The workflow never forwards the task's free-form Cause.
type WorkflowFailure struct {
	Stage string `json:"stage"`
	Error string `json:"error"`
}

var workflowErrorCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,95}$`)

// Report always reloads current execution state, including for delayed events.
// The deployed function consumes one FIFO message group to serialize Check upserts.
func (r Reporter) Report(ctx context.Context, event Event) error {
	_, err := r.ReportResult(ctx, event)
	return err
}

// Result is the same artifact-derived health projection sent to GitHub, not a
// second persisted status. Unknown remains explicit when reporting cannot finish.
type Result struct {
	RunID              string         `json:"run_id,omitempty"`
	Status             string         `json:"status,omitempty"`
	Conclusion         string         `json:"conclusion,omitempty"`
	Branch             *BranchResult  `json:"branch,omitempty"`
	ExtractionRetry    *bool          `json:"extraction_retry,omitempty"`
	NormalizationRetry *bool          `json:"normalization_retry,omitempty"`
	FinalizationRetry  *bool          `json:"finalization_retry,omitempty"`
	Native             *NativeOutcome `json:"native,omitempty"`
}

// ServiceFailureClass is the report classification of an unclassified AWS
// service failure; its Lambda error type is ReportFailed.service.
const ServiceFailureClass = "service"

// reportCompletion carries observations for logging only.
type reportCompletion struct {
	previousExecutionARN             string
	executionARN, latestExecutionARN string
	executionStatus                  types.ExecutionStatus
	failureNotification              *bool
	reason                           string
	diagnosticsIncomplete            bool
}

func (r Reporter) ReportResult(ctx context.Context, event Event) (Result, error) {
	ctx = telemetry.Local(ctx, "report", "")
	started := time.Now()
	finish := telemetry.Start(ctx, "report_invocation")
	result := Result{Status: "unknown"}
	var completion reportCompletion
	err := r.report(ctx, event, &result, &completion)
	finish(err)
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelError
	}
	attrs := []any{"run_id", result.RunID, "status", result.Status,
		"conclusion", result.Conclusion, "reporting_failed", err != nil, "failure", reviewer.FailureMessage(PrimaryFailure(err)),
		"diagnostics_incomplete", completion.diagnosticsIncomplete, "duration_ms", time.Since(started).Milliseconds()}
	if completion.executionARN != "" {
		attrs = append(attrs, "execution_arn", completion.executionARN)
	}
	if completion.executionStatus != "" {
		attrs = append(attrs, "execution_status", completion.executionStatus)
	}
	if completion.failureNotification != nil {
		attrs = append(attrs, "failure_notification", *completion.failureNotification)
	}
	if completion.latestExecutionARN != "" {
		attrs = append(attrs, "latest_execution_arn", completion.latestExecutionARN)
	}
	if completion.reason != "" {
		attrs = append(attrs, "reason", completion.reason)
	}
	slog.Log(ctx, level, "review_report_completed", attrs...)
	return result, err
}

// report sets diagnosticsIncomplete when the report's own timing evidence
// could not be retained after its work finished, or the workflow's control
// history could not be retained; neither fails the report.
func (r Reporter) report(ctx context.Context, event Event, result *Result, completion *reportCompletion) (retErr error) {
	arn := event.ExecutionARN
	if arn == "" {
		arn = event.Detail.ExecutionARN
	}
	prefix := r.ExecutionPrefix
	if prefix == "" || !strings.HasPrefix(arn, prefix) || strings.TrimPrefix(arn, prefix) == "" {
		logUnretainedJoin(ctx, arn, event.Join, "outside_workflow")
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "reporting execution is outside the configured workflow"}
	}
	// Records logged by shared code (service_failure) join this execution.
	ctx = logctx.ReviewExecution(ctx, arn)
	phase := telemetry.StartRequest(ctx, telemetry.Event{Name: "describe_execution", Resource: arn})
	execution, err := r.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	phase(telemetry.Event{}, err)
	if err != nil {
		logUnretainedJoin(ctx, arn, event.Join, "describe_failed")
		return artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", arn, err)
	}
	// The canary rejects another repository, or an automatic start, before
	// admission writes preparation or head records. That input repository may
	// not be the canary repository, so this is not a preparation failure and
	// must not open a Check on its current head. The execution stays failed.
	// This rejection is not an admitted review, so the result names no run.
	// Status ignored is this skip; leaving the initial unknown status would
	// look like a report that did not finish.
	if aws.ToString(execution.Error) == "resume_canary_target_rejected" {
		slog.InfoContext(ctx, "review_report_canary_target_rejected", "execution_arn", arn)
		logUnretainedJoin(ctx, arn, event.Join, "canary_target_rejected")
		result.Status = "ignored"
		return nil
	}
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(execution.Input)))
	if err != nil || req.Bucket != r.Bucket {
		logUnretainedJoin(ctx, arn, event.Join, "invalid_input")
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "review execution input is invalid"}
	}
	generation := int64(0)
	if req.Recovery != nil {
		generation = req.Recovery.Generation
	}
	ctx = logctx.With(ctx, logctx.RunID, req.RunID, logctx.Generation, generation,
		logctx.NormalizationAttemptID, req.NormalizationAttemptID)
	if (event.Normalization != nil || event.Finalization != nil) && (event.Normalization != nil && event.Finalization != nil || event.Extraction != nil || event.CheckAction != nil || event.ProviderBranch != nil || event.Join != nil || event.Failed || event.WorkflowFailure != nil || event.FixtureJoin || event.Detail.ExecutionARN != "") {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "aggregate retry probe cannot be combined with a Check update or branch report"}
	}
	if event.ProviderBranch != nil {
		branch, found := branchOf(req, *event.ProviderBranch)
		if !found || event.Extraction != nil || event.Join != nil || event.Failed {
			return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "provider report does not name a branch of this execution"}
		}
		// Deciding the branch's route never fails or replaces the Check update.
		defer func() {
			if retErr == nil {
				result.Native = r.nativeOutcome(ctx, req, branch)
				if result.Native != nil && result.Native.Outcome == "failed" {
					// The workflow decides the extraction skip after this callback;
					// this records only the failure the reporter verified.
					slog.InfoContext(ctx, "native_outcome_verified", "operation", "report_native_outcome", "outcome", "failed",
						logctx.Provider, branch.Provider, logctx.ReviewerID, logctx.Token(branch.ReviewerKey()), logctx.ProviderAttemptID, branch.ProviderAttemptID)
				}
			}
		}()
	}
	// Extraction/join evidence stays with its own generation. Superseded
	// executions cannot create Checks or overwrite the latest attempt.
	knownCheckID := int64(0)
	if event.Extraction == nil && event.Normalization == nil && event.Finalization == nil && r.Recovery != nil {
		var superseded bool
		knownCheckID, superseded, err = r.latestAttempt(ctx, arn, req, event.Join, result, completion)
		if superseded || err != nil {
			return err
		}
	}
	result.RunID = req.RunID
	ctx = telemetry.BindRun(ctx, req.RunID)
	if event.WorkflowFailure != nil {
		if err := logWorkflowFailure(ctx, *event.WorkflowFailure, event.Failed); err != nil {
			return err
		}
	}
	if event.FixtureJoin {
		return r.recordFixtureJoin(ctx, arn, req, event, result)
	}
	completion.executionARN = arn
	completion.executionStatus = execution.Status
	completion.failureNotification = &event.Failed
	if event.Extraction != nil && (event.Join != nil || event.Failed) {
		logUnretainedJoin(ctx, arn, event.Join, "combined_with_extraction")
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "extraction report cannot be combined with a Check update"}
	}
	if event.Join != nil {
		// Capture before other reporting I/O so a later GitHub or artifact failure
		// cannot hide the gate decision. This evidence never decides review health.
		joinErr := r.retainJoin(ctx, arn, req, *event.Join)
		defer func() { retErr = joinFailures(retErr, joinErr) }()
	}
	if r.Evidence != nil {
		var trace *telemetry.Trace
		ctx, trace, err = telemetry.With(ctx, r.Evidence, r.Bucket, "runs/"+req.RunID+"/status/timing")
		if err != nil {
			defer func(e error) { retErr = joinFailures(retErr, timingFailure(e)) }(err)
		} else {
			// Timing evidence lost after the report's work finished never
			// fails or replaces the report's own result: the trace already
			// logged the ERROR stage_timing_storage_failed record, and a
			// failed report keeps its primary failure. Failing a committed
			// result (a recorded extraction, an updated Check) would
			// misreport it.
			defer func() {
				if trace.Finish(ctx) != nil {
					completion.diagnosticsIncomplete = true
				}
			}()
		}
	}
	switch {
	case event.Finalization != nil:
		return r.finalizationRetry(ctx, req, *event.Finalization, result)
	case event.Normalization != nil:
		return r.normalizationRetry(ctx, req, *event.Normalization, result)
	case event.Extraction != nil:
		return r.reportBranch(ctx, arn, req, *event.Extraction, result)
	}
	owner, name, _ := prepare.ParseRepository(req.Repository) // DecodePrepare validated it.
	req.Repository = owner + "/" + name
	return r.reportCheck(ctx, arn, execution, event.Failed, req, knownCheckID, result, completion)
}

// latestAttempt returns this generation's known Check ID, or settles a superseded report.
func (r Reporter) latestAttempt(ctx context.Context, arn string, req cloudstage.PrepareRequest, join *JoinObservation, result *Result, completion *reportCompletion) (knownCheckID int64, superseded bool, err error) {
	latest, err := r.Recovery(ctx, req.RunID)
	if err != nil {
		return 0, false, err
	}
	if latest.Execution != "" && latest.Execution != arn {
		if join != nil {
			if err := r.retainJoin(ctx, arn, req, *join); err != nil {
				return 0, true, err
			}
		}
		stale := logctx.With(ctx, "latest_execution_arn", logctx.ExecutionARN(latest.Execution))
		var id int64
		if req.Recovery == nil {
			id = latest.CheckID
		}
		checkReceipt(stale, "skipped", CheckIdentity{ID: id}, "execution_superseded")
		completion.executionARN, completion.latestExecutionARN = arn, latest.Execution
		*result = Result{RunID: req.RunID, Status: "superseded"}
		return 0, true, nil
	}
	if req.Recovery != nil && latest.Generation == req.Recovery.Generation {
		completion.previousExecutionARN = logctx.ExecutionARN(latest.OriginalExecution)
		if latest.Generation > 1 {
			if colon := strings.LastIndexByte(arn, ':'); colon >= 0 {
				completion.previousExecutionARN = logctx.ExecutionARN(fmt.Sprintf("%s:resume-%s-%d", arn[:colon], req.RunID, latest.Generation-1))
			}
		}
		return latest.LatestCheckID, false, nil
	}
	return 0, false, nil
}

func logWorkflowFailure(ctx context.Context, failure WorkflowFailure, failed bool) error {
	if !failed || (failure.Stage != "admission" && failure.Stage != "prepare") {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "workflow failure notification is invalid"}
	}
	code := failure.Error
	if !workflowErrorCode.MatchString(code) {
		code = "unclassified"
	}
	slog.ErrorContext(ctx, "workflow_stage_failure", "failed_stage", failure.Stage, "reason", "caught_task_failure", "error_code", code)
	return nil
}

func (r Reporter) recordFixtureJoin(ctx context.Context, arn string, req cloudstage.PrepareRequest, event Event, result *Result) error {
	fixture := len(req.Providers) > 0
	for _, provider := range req.Providers {
		fixture = fixture && provider.ProductOutcome != ""
	}
	if !fixture || event.Join == nil || event.Extraction != nil {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "join", Message: "fixture join request does not match a fixture execution"}
	}
	if err := r.retainJoin(ctx, arn, req, *event.Join); err != nil {
		return err
	}
	result.Status = "recorded"
	return nil
}

// reportCheck reports a Check-path execution. Along the way it retains history, records the
// review checkpoint and offers Resume; it returns early, without a Check, when there is none to publish yet.
func (r Reporter) reportCheck(ctx context.Context, arn string, execution *sfn.DescribeExecutionOutput, failed bool, req cloudstage.PrepareRequest, knownCheckID int64, result *Result, completion *reportCompletion) (retErr error) {
	if aws.ToString(execution.Output) == `"duplicate_head"` {
		return nil
	}
	prepared, settled, err := r.preparationPolicy(ctx, req, result, completion)
	if settled || err != nil {
		return err
	}
	history, err := r.executionHistory(ctx, arn)
	if err != nil {
		return err
	}
	states := taskStates(history, req.Providers)
	// Admission must resolve before any visible Check or reaction. During
	// preparation there is no completed snapshot yet; its entered task plus
	// successful admission prove that the workflow took the accepted route.
	// A retained head alone never proves admission (including capped/no-diff
	// starts). Task-start events can now show preparation while it is running.
	if !prepared && execution.Status == types.ExecutionStatusRunning && !failed &&
		(states["Admission"] != "success" || states["Prepare"] != "running") {
		return nil
	}
	retentionErr := r.retainHistory(ctx, arn, req, history)
	if retentionErr != nil {
		// Workflow timing evidence is diagnostics: losing it never fails or
		// replaces the report's result. The Check says diagnostics are
		// incomplete, retainHistory's ERROR record names the loss, and the
		// completion record carries diagnostics_incomplete; failing a report
		// whose Check was already updated would misreport it.
		completion.diagnosticsIncomplete = true
	}
	terminal := execution.Status != types.ExecutionStatusRunning || failed
	finished := terminal || states["Finalize"] == "success"
	generation := int64(0)
	if req.Recovery != nil {
		generation = req.Recovery.Generation
	}
	check := Check{Name: CheckName, RunID: CheckExternalID(req.RunID, generation), Status: "in_progress", Output: Output{Title: "Review in progress"}}
	// An omitted details URL defaults to the App's homepage, which can be an
	// obsolete installation callback. Keep the Check linked to the actual PR.
	check.DetailsURL = pullRequestURL(req.Repository, req.PullNumber)
	run, runRaw, head, err := r.reviewSnapshot(ctx, req)
	if err != nil {
		return err
	}
	check.Head = head
	// No Check on a guessed head while preparation is still resolving it.
	if check.Head == "" && !terminal {
		return nil
	}
	// The trusted reporter also observes failed/unreconciled workflows, which
	// may never reach finalization. A committed reviewer success still counts.
	var checkpointErr, evidenceErr error
	defer func() { retErr = joinFailures(retErr, checkpointErr, evidenceErr) }()
	if execution.StartDate != nil {
		check.StartedAt = execution.StartDate.UTC().Format(time.RFC3339)
	}
	s := &checkSummary{runID: req.RunID}
	s.writeHeader(req, run, runRaw != nil, check.StartedAt, check.Head)
	switch {
	case runRaw != nil:
		s.add(ctx, "Preparation", "success")
	case terminal:
		s.add(ctx, "Preparation", "failed")
	default:
		s.add(ctx, "Preparation", "running")
	}
	// Decode the verified aggregate record before extraction accounting.
	normPresent, norm, err := r.normalizationRecord(ctx, req)
	if err != nil {
		return err
	}
	var successes int
	successes, evidenceErr = r.reviewerOutcomes(ctx, s, req, run, runRaw, states, finished)
	checkpointErr = r.recordCheckpoint(ctx, successes, run, runRaw != nil)
	normSuccess := false
	if normPresent {
		var normErr error
		normSuccess, normErr = r.normalizationOutcome(ctx, s, req, run, norm)
		evidenceErr = joinFailures(evidenceErr, normErr)
	} else if successes > 0 || !finished {
		s.add(ctx, "Normalization", missingOutcome(states["Normalize"], finished))
	} else {
		s.add(ctx, "Normalization", "not_started")
	}
	if states["Finalize"] == "success" {
		if normSuccess {
			s.add(ctx, "Publication and history", "success")
		} else {
			s.WriteString("- **Publication:** no review published because normalization did not succeed.\n- **History:** recorded.\n")
		}
	} else {
		s.add(ctx, "Publication and history", missingOutcome(states["Finalize"], finished))
	}
	if checkpointErr != nil {
		s.add(ctx, "Reviewed-commit checkpoint", "failed")
		s.WriteString("  The reviewed commit could not be safely recorded. The operator should inspect the reporting error for this run.\n")
	}
	if finished {
		conclude(&check, s, execution, history, failed, normSuccess)
	}
	published := false
	if r.Published != nil && runRaw != nil {
		if published, err = r.Published(ctx, req); err != nil {
			return err
		}
	}
	if published {
		check.Status = "completed"
		check.Conclusion = "success"
		check.Output.Title = "Review published"
		s.WriteString("\nGitHub publication was verified for this original run and pinned commit. No further recovery work will start.\n")
	}
	if !published && s.action && !normSuccess && finished && terminal && r.OfferResume != nil {
		evidenceErr = joinFailures(evidenceErr, r.offerResume(ctx, s, &check, req, arn))
	}
	if r.ManagementURL != "" {
		s.writeReconnectLinks(r.ManagementURL)
	}
	s.WriteString("\nThis Check reports execution health, not whether the code should merge. Repository rules control mergeability. For failures, give the run ID above to the operator; retained history and AWS logs contain the diagnostic evidence.\n")
	check.Output.Summary = s.String()
	*result = Result{RunID: req.RunID, Status: check.Status, Conclusion: check.Conclusion}
	if retentionErr != nil {
		check.Output.Summary += "\nDiagnostics incomplete: workflow timing evidence could not be retained. The operator should inspect the review_control_history_retention_failed log record for this run.\n"
	}
	return r.publishCheck(ctx, req, check, knownCheckID, generation, runRaw != nil, completion.previousExecutionARN, result)
}

// readRunArtifact reads runs/<runID>/<path>; a missing object is nil, not an error.
func (r Reporter) readRunArtifact(ctx context.Context, runID, path string) ([]byte, error) {
	key := "runs/" + runID + "/" + path
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "read_status_artifact", Resource: key})
	body, err := r.Read(ctx, key)
	var response telemetry.Event
	if body != nil && err == nil {
		response.ResponseBytes, response.ResponseSHA256 = artifacts.HashBytes(body)
	}
	finish(response, err)
	// The finished read span carries the key, result and digest (including
	// for an empty object). Only a reader returning bytes with an error needs
	// a separate record: that span has no digest.
	if body != nil && err != nil {
		slog.InfoContext(ctx, "review_report_artifact", "run_id", runID, "key", key, "present", true, "read_failed", true)
	}
	if err != nil {
		if detail := failure.Message(err); detail != "" {
			return nil, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "evidence", Message: detail, Cause: err}
		}
		return nil, evidenceFailure("reporting artifact "+key+" could not be read", err)
	}
	return body, nil
}

// preparationPolicy reports whether preparation is recorded and whether its policy settled the report.
func (r Reporter) preparationPolicy(ctx context.Context, req cloudstage.PrepareRequest, result *Result, completion *reportCompletion) (prepared, settled bool, err error) {
	preparation, err := r.readRunArtifact(ctx, req.RunID, "preparation.json")
	if err != nil || preparation == nil {
		return false, false, err
	}
	var policy struct {
		Duplicate  bool            `json:"duplicate_head"`
		Limit      bool            `json:"review_limit_reached"`
		NoChanges  bool            `json:"no_changes"`
		Checkpoint json.RawMessage `json:"checkpoint"`
	}
	if json.Unmarshal(preparation, &policy) != nil {
		return true, true, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "preparation result is invalid"}
	}
	switch {
	case policy.Duplicate:
		return true, true, nil
	case policy.NoChanges:
		*result = Result{RunID: req.RunID, Status: "skipped"}
		return true, true, nil
	case policy.Limit:
		err := r.reportLimit(ctx, req, policy.Checkpoint, result)
		if err == nil {
			completion.reason = "review_limit_reached"
		}
		return true, true, err
	}
	return true, false, nil
}

func (r Reporter) executionHistory(ctx context.Context, arn string) ([]types.HistoryEvent, error) {
	var history []types.HistoryEvent
	var next *string
	for {
		finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "execution_history_page", Resource: arn})
		page, err := r.SFN.GetExecutionHistory(ctx, &sfn.GetExecutionHistoryInput{ExecutionArn: aws.String(arn), NextToken: next, MaxResults: 1000, IncludeExecutionData: aws.Bool(false)})
		finish(telemetry.Event{}, err)
		if err != nil {
			return nil, artifacts.ServiceFailure(ctx, "StepFunctions", "GetExecutionHistory", arn, err)
		}
		history = append(history, page.Events...)
		next = page.NextToken
		if next == nil || *next == "" {
			return history, nil
		}
	}
}

// retainHistory retains the workflow's control history and logs its loss.
func (r Reporter) retainHistory(ctx context.Context, arn string, req cloudstage.PrepareRequest, history []types.HistoryEvent) error {
	if r.Evidence == nil {
		return nil
	}
	finish := telemetry.Start(ctx, "retain_control_history")
	// Losing control history is tolerated; its storage failures remain errors.
	retainCtx := logctx.With(ctx, "execution_arn", arn, "run_id", req.RunID)
	err := retainControlHistory(retainCtx, r.Evidence, r.Bucket, req.RunID, history, req.Providers)
	finish(err)
	if err != nil {
		attrs := []any{"run_id", req.RunID, "execution_arn", arn, "reason", "control_history_retention_failed",
			"detail", reviewer.FailureMessage(err), "error_type", fmt.Sprintf("%T", err)}
		if service, ok := artifacts.ServiceDetails(err); ok {
			attrs = append(attrs, service.LogAttr())
		}
		slog.ErrorContext(ctx, "review_control_history_retention_failed", attrs...)
	}
	return err
}

// reviewSnapshot loads the run manifest, or else the head record; head is empty when neither exists.
func (r Reporter) reviewSnapshot(ctx context.Context, req cloudstage.PrepareRequest) (run prepare.Manifest, runRaw []byte, head string, err error) {
	runRaw, err = r.readRunArtifact(ctx, req.RunID, "run-manifest.json")
	if err != nil {
		return run, nil, "", err
	}
	if runRaw != nil {
		if json.Unmarshal(runRaw, &run) != nil || prepare.ValidateStandaloneManifest(run) != nil || run.RunID != req.RunID || run.PullRequest != req.PullNumber || !strings.EqualFold(run.Repository.Owner+"/"+run.Repository.Name, req.Repository) {
			return run, runRaw, "", &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review run manifest is invalid"}
		}
		return run, runRaw, run.HeadCommit, nil
	}
	headRaw, err := r.readRunArtifact(ctx, req.RunID, "head.json")
	if err != nil || headRaw == nil {
		return run, nil, "", err
	}
	head, ok := decodeHead(headRaw)
	if !ok {
		return run, nil, "", &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review head record is invalid"}
	}
	return run, nil, head, nil
}

func decodeHead(raw []byte) (string, bool) {
	var head struct {
		Head string `json:"head_commit"`
	}
	if json.Unmarshal(raw, &head) != nil || !validHead(head.Head) {
		return "", false
	}
	return head.Head, true
}

func pullRequestURL(repository string, pullNumber int) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", repository, pullNumber)
}

// normalizationRecord reads the aggregate record; norm is nil when it is invalid or another attempt's.
func (r Reporter) normalizationRecord(ctx context.Context, req cloudstage.PrepareRequest) (present bool, norm *manifests.NormalizationAttempt, err error) {
	raw, err := r.readRunArtifact(ctx, req.RunID, manifests.NormalizationAttemptPath(req.NormalizationAttemptID))
	if err != nil || raw == nil {
		return false, nil, err
	}
	if m, err := manifests.DecodeNormalizationAttempt(raw); err == nil && m.RunID == req.RunID && m.NormalizationAttemptID == req.NormalizationAttemptID {
		return true, &m, nil
	}
	return true, nil, nil
}

// checkSummary builds a Check summary and tallies the outcomes behind its conclusion.
type checkSummary struct {
	strings.Builder
	runID    string
	failures int
	action   bool
	blocked  map[string]bool // providers whose account needs action
}

func (s *checkSummary) block(provider string) {
	if s.blocked == nil {
		s.blocked = map[string]bool{}
	}
	s.blocked[provider] = true
}

func (s *checkSummary) addText(ctx context.Context, label, class, text string) {
	failed := class != "success" && class != "pending" && class != "running" && class != "not_started"
	level := slog.LevelInfo
	if failed {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "review_report_outcome", "run_id", s.runID, "label", label, "classification", class)
	fmt.Fprintf(s, "- **%s:** %s\n", label, text)
	if failed {
		s.failures++
	}
	if class == "authentication_required" || class == "usage_limit" {
		s.action = true
	}
}

func (s *checkSummary) add(ctx context.Context, label, class string) {
	s.addText(ctx, label, class, reviewer.OutcomeText(class))
}

func (s *checkSummary) writeHeader(req cloudstage.PrepareRequest, run prepare.Manifest, prepared bool, startedAt, head string) {
	if prepared {
		if scope := run.ReviewRange; scope != nil {
			fmt.Fprintf(s, "%s review `%s...%s` (range selected before this run: %s).\n", scope.Scope, scope.BaseCommit, run.HeadCommit, scope.Reason)
		}
		if run.ReviewRange != nil && run.ReviewRange.Scope == "incremental" {
			s.WriteString("\nIncremental reviews cover only the listed changes; earlier findings are not reassessed or resolved. " + prepare.SharedCheckpointNote + "\n\n")
		}
	}
	fmt.Fprintf(s, "Run `%s` · PR #%d\n\n", req.RunID, req.PullNumber)
	fmt.Fprintf(s, "[Other reviewed commits and their Checks](%s/commits) · each commit may have a separate run.\n\n", pullRequestURL(req.Repository, req.PullNumber))
	if startedAt != "" {
		fmt.Fprintf(s, "Workflow admitted: %s. This clock includes preparation and task startup. Each admitted run finishes against its own reviewed commit, even after updates or merge.\n\n", startedAt)
	}
	if head == "" {
		s.WriteString("Preparation failed before a review snapshot was recorded. This Check is attached to the PR's current head; it does not indicate that this commit was reviewed.\n\n")
		return
	}
	fmt.Fprintf(s, "Review snapshot: `%s`\n\n", head)
	if req.Recovery != nil {
		fmt.Fprintf(s, "**Recovery attempt %d** uses this original pinned commit and the currently deployed release.\n\n", req.Recovery.Generation)
		for _, p := range req.Providers {
			if p.ReuseNative {
				fmt.Fprintf(s, "- Reused native review: %s; extraction runs again in this recovery.\n", p.ReviewerKey())
			}
		}
	}
}

func (s *checkSummary) writeReconnectLinks(managementURL string) {
	for _, provider := range reviewsettings.Providers {
		if s.blocked[provider] {
			name := normalize.ProviderHeading(provider)
			fmt.Fprintf(s, "\n[Reconnect or switch %s account](%s/connections/%s). Management shows identity from last sign-in, not live quota. You may instead wait for the provider reset.\n", name, strings.TrimSuffix(managementURL, "/"), provider)
		}
	}
}

// reviewerOutcomes adds each reviewer's outcome (and a native success's extraction) and counts successes.
func (r Reporter) reviewerOutcomes(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, run prepare.Manifest, runRaw []byte, states map[string]string, finished bool) (successes int, evidenceErr error) {
	loadedRun := stage.LoadedRun{Manifest: run}
	loadedRun.Size, loadedRun.SHA256 = artifacts.HashBytes(runRaw)
	for _, provider := range req.Providers {
		raw, err := r.readRunArtifact(ctx, req.RunID, manifests.ProviderAttemptPath(provider.Provider, provider.ProviderAttemptID))
		class := missingOutcome(states[provider.ReviewerKey()], finished)
		incomplete, nativeSuccess := "", false
		detail := ""
		if err != nil {
			evidenceErr = joinFailures(evidenceErr, evidenceFailure("reviewer "+provider.ReviewerKey()+" completion record could not be read", err))
			class = "artifact_transfer_failed"
		} else if raw != nil {
			m, err := manifests.DecodeProviderAttempt(raw)
			if err == nil && runRaw != nil && m.Outcome == "success" {
				err = validateSuccessfulReviewer(run, runRaw, m)
				if err != nil {
					evidenceErr = joinFailures(evidenceErr, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report",
						Message: "reviewer " + provider.ReviewerKey() + " completion does not match the run: " + failure.Message(err), Cause: err})
				}
			}
			if err != nil || m.RunID != req.RunID || m.Provider != provider.Provider || m.ProviderAttemptID != provider.ProviderAttemptID || m.ReviewerKey() != provider.ReviewerKey() {
				class = "invalid_manifest"
			} else {
				class = m.Classification
				detail = m.Failure
				incomplete = incompleteCapture(m.ExecutionEvidence)
				if m.Outcome == "success" {
					successes++
					nativeSuccess = runRaw != nil
				}
			}
		}
		label := provider.ReviewerKey()
		if runRaw != nil {
			label = normalize.EscapeMarkdown(run.ReviewerDisplay(provider.ReviewerKey()))
		}
		if class == "usage_limit" || class == "authentication_required" {
			s.block(provider.Provider)
		}
		s.add(ctx, label, class)
		if detail != "" {
			fmt.Fprintf(s, "  Diagnostic: %s\n", normalize.LiteralMarkdown(detail))
		}
		if incomplete != "" {
			fmt.Fprintf(s, "- **%s diagnostics:** incomplete capture; inspect the private %s for this attempt.\n", label, incomplete)
		}
		if nativeSuccess {
			missing := missingOutcome(states[provider.ReviewerKey()+extractSuffix], finished)
			evidenceErr = joinFailures(evidenceErr, r.extractionOutcome(ctx, s, req, loadedRun, provider, label, missing))
		}
	}
	return successes, evidenceErr
}

// extractionOutcome adds a native success's extraction outcome; missing applies while no record exists.
func (r Reporter) extractionOutcome(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, loadedRun stage.LoadedRun, provider cloudstage.ProviderWork, label, missing string) (evidenceErr error) {
	// Extraction status is derived from its verified artifacts, never
	// from task exit or a workflow flag. A missing record is not empty.
	state, err := r.deriveExtraction(ctx, req.Bucket, loadedRun, provider, req.NormalizationAttemptID)
	class := state.class
	if err != nil {
		evidenceErr = evidenceFailure("reviewer "+provider.ReviewerKey()+" extraction record could not be verified", err)
		class = "artifact_transfer_failed"
	} else if class == "missing" {
		class = missing
		if class == "not_started" {
			class = "missing_outcome" // A successful native review always requires extraction.
		}
	}
	text := reviewer.OutcomeText(class)
	if m := state.manifest; m != nil && m.RecordedBy == "orchestration" && class == string(reviewer.LaunchFailed) {
		// The workflow records every non-timeout task end without a
		// completion record as launch_failed, including a task that
		// started and then crashed, so the Check does not claim which.
		text = "ended without a completion record"
	}
	if class == "usage_limit" || class == "authentication_required" {
		s.block(stage.NormalizationSelection(loadedRun.Manifest).Agent)
	}
	s.addText(ctx, label+" extraction", class, text)
	if m := state.manifest; m != nil {
		if m.Failure != "" {
			fmt.Fprintf(s, "  Diagnostic: %s\n", normalize.LiteralMarkdown(m.Failure))
		}
		if m.RecordedBy == "orchestration" {
			s.WriteString("  Recorded by the workflow after the extraction task ended without a completion record; inspect the retained launch evidence.\n")
		}
		if incomplete := incompleteCapture(m.ExecutionEvidence); incomplete != "" {
			fmt.Fprintf(s, "- **%s extraction diagnostics:** incomplete capture; inspect the private %s for this attempt.\n", label, incomplete)
		}
	}
	return evidenceErr
}

func incompleteCapture(ref *reviewer.EvidenceReference) string {
	if ref == nil || ref.Complete {
		return ""
	}
	if strings.Contains(ref.Path, "/"+agentoutput.Folder) {
		return "agent output parts"
	}
	return "evidence index"
}

// recordCheckpoint advances the PR's reviewed-commit checkpoint when a reviewer succeeded on a prepared,
// admitted run and a progress store is configured; otherwise it does nothing.
func (r Reporter) recordCheckpoint(ctx context.Context, successes int, run prepare.Manifest, prepared bool) error {
	if successes == 0 || !prepared || run.Admission == nil || r.Progress == nil {
		return nil
	}
	phase := telemetry.Start(ctx, "record_review_checkpoint")
	err := r.Progress.Complete(ctx, run.Repository.ID, run.PullRequest, *run.Admission)
	phase(err)
	if err != nil {
		return checkpointFailure(err)
	}
	return nil
}

// normalizationOutcome adds a present aggregate record's outcome; a nil norm means it is invalid.
func (r Reporter) normalizationOutcome(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, run prepare.Manifest, norm *manifests.NormalizationAttempt) (normSuccess bool, evidenceErr error) {
	if norm == nil {
		s.add(ctx, "Normalization", "invalid_manifest")
		return false, nil
	}
	m := *norm
	normSuccess = m.Outcome == "success"
	if m.Classification == "usage_limit" || m.Classification == "authentication_required" {
		s.block(m.Agent)
	}
	s.add(ctx, "Normalization", m.Classification)
	if m.Failure != "" {
		fmt.Fprintf(s, "  Diagnostic: %s\n", normalize.LiteralMarkdown(m.Failure))
	}
	if normSuccess && m.Warnings != nil {
		warnings, class, err := r.fidelityWarnings(ctx, req.Bucket, m)
		if err != nil {
			evidenceErr = evidenceFailure("fidelity warnings record could not be read", err)
		}
		if class != "success" {
			s.add(ctx, "Fidelity warnings record", class)
		} else {
			writeWarnings(&s.Builder, run, req.RunID, warnings)
		}
	}
	return normSuccess, evidenceErr
}

// conclude sets the Check's status, conclusion and title for an execution that is terminal or whose
// finalization succeeded while still running, and appends any timeout, stop or release notice.
func conclude(check *Check, s *checkSummary, execution *sfn.DescribeExecutionOutput, history []types.HistoryEvent, failed, normSuccess bool) {
	check.Status = "completed"
	check.Conclusion = "success"
	check.Output.Title = "Review completed"
	if s.failures > 0 || !normSuccess || failed || execution.Status != types.ExecutionStatusRunning && execution.Status != types.ExecutionStatusSucceeded {
		check.Conclusion = "failure"
		check.Output.Title = "Review incomplete — errors occurred"
	}
	if s.action {
		check.Conclusion = "action_required"
		check.Output.Title = "Review incomplete — action required"
	}
	if execution.Status == types.ExecutionStatusTimedOut || originalExecutionTimedOut(history, aws.ToString(execution.Error), execution.StartDate) {
		check.Conclusion = "timed_out"
		s.WriteString("\nThe workflow timed out. Ask the operator to inspect the execution.\n")
	}
	if execution.Status == types.ExecutionStatusAborted {
		check.Conclusion = "cancelled"
		if aws.ToString(execution.Error) == release.Interrupted {
			check.Conclusion = "failure"
			check.Output.Title = "Release interrupted review"
			s.WriteString("\nRelease interrupted review: an application update stopped this workflow. Start a new review after the release finishes. Already published reviews and saved credentials are unchanged.\n")
		} else {
			s.WriteString("\nThe workflow was stopped.\n")
		}
	}
}

// offerResume offers Resume review when eligible and returns any eligibility failure.
func (r Reporter) offerResume(ctx context.Context, s *checkSummary, check *Check, req cloudstage.PrepareRequest, arn string) error {
	var evidenceErr error
	eligible, err := r.OfferResume(ctx, req, arn)
	if err != nil {
		evidenceErr = evidenceFailure("recovery eligibility could not be established", err)
		slog.ErrorContext(ctx, "review_resume_unavailable", "run_id", req.RunID, "execution_arn", arn, "detail", reviewer.FailureMessage(err), "error_type", fmt.Sprintf("%T", err))
		fmt.Fprintf(s, "\nResume unavailable: %s\n", reviewer.FailureMessage(err))
	}
	if eligible {
		check.Actions = []Action{{Label: "Resume review", Description: "Retry after restoring provider capacity", Identifier: ResumeAction}}
		s.WriteString("\nNo combined review was published. Restore provider capacity, then choose **Resume review**. Only the MAR owner or a management administrator may start this paid action.\n")
	}
	return evidenceErr
}

// mintCheckClient is shared by normal Check reporting and automatic limit reporting.
func (r Reporter) mintCheckClient(ctx context.Context, repository string) (GitHub, error) {
	logctx.Phase(ctx, "mint_github_token")
	return r.GitHub(ctx, repository)
}

// publishCheck upserts the Check, confirms a recovery Check, then reacts to a prepared run's trigger.
func (r Reporter) publishCheck(ctx context.Context, req cloudstage.PrepareRequest, check Check, knownCheckID, generation int64, prepared bool, previousExecution string, result *Result) error {
	checkPhase := telemetry.Start(ctx, "github_check_update")
	github, err := r.mintCheckClient(ctx, req.Repository)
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
	if req.Recovery != nil {
		current, err := github.Head(ctx, req.Repository, req.PullNumber)
		if err != nil {
			return err
		}
		if current != check.Head {
			check.Output.Summary = "**The PR head has changed. This recovery reviews the original pinned commit, not the current head.**\n\n" + check.Output.Summary
		}
	}
	current, checkErr := github.Upsert(ctx, req.Repository, check, knownCheckID)
	if checkErr == nil && generation > 0 {
		if (current.Status != check.Status && !(check.Status == "in_progress" && current.Status == "completed")) || (check.Status == "completed" && current.Conclusion != check.Conclusion) {
			checkErr = failure.New("recovery Check state was not confirmed by GitHub")
		}
		if checkErr == nil && r.RecordRecoveryCheck != nil {
			checkErr = r.RecordRecoveryCheck(ctx, req.RunID, generation, current.ID)
		}
		if checkErr == nil {
			checkErr = github.SupersedePrevious(logctx.With(ctx, "previous_execution_arn", previousExecution, "previous_generation", generation-1, "replacement_check_id", current.ID), req.Repository, check.Head, req.RunID, generation, current.ID)
		}
	}
	if checkErr == nil {
		result.Status = current.Status
		result.Conclusion = current.Conclusion
	}
	checkPhase(checkErr)
	// Acknowledgment is persistent, not a live-running indicator. Do not react
	// to a run that failed before producing a prepared review snapshot.
	var reactionErr error
	if prepared {
		finish := telemetry.Start(ctx, "github_trigger_reaction")
		reactionErr = github.Eyes(ctx, req.Repository, req.PullNumber)
		finish(reactionErr)
	}
	if checkErr != nil {
		return checkErr
	}
	return reactionErr
}

const limitTitle = "Not reviewed — automatic review limit reached"

// reportLimit makes an automatic-review cap visible on the resolved head
// without starting review work or offering recovery. Repeated reports and
// other triggers for the same capped head reuse its one skipped Check.
func (r Reporter) reportLimit(ctx context.Context, req cloudstage.PrepareRequest, rawCheckpoint json.RawMessage, result *Result) error {
	invalid := func(message string) error {
		return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: message}
	}
	raw, err := r.readRunArtifact(ctx, req.RunID, "head.json")
	if err != nil {
		return err
	}
	head, ok := decodeHead(raw)
	if !ok {
		return invalid("review limit head record is missing or invalid")
	}
	// The checkpoint admission saw; absent, partial or unknown fields are
	// invalid evidence, and null means no reviewer had succeeded.
	var checkpoint *reviewprogress.Checkpoint
	decoder := json.NewDecoder(bytes.NewReader(rawCheckpoint))
	decoder.DisallowUnknownFields()
	if len(rawCheckpoint) == 0 || decoder.Decode(&checkpoint) != nil || decoder.More() ||
		checkpoint != nil && (checkpoint.Ordinal < 1 || !validHead(checkpoint.Head) || !validHead(checkpoint.Base)) {
		return invalid("review limit checkpoint record is missing or invalid")
	}
	// Statements describe this automatic trigger's admission-time snapshot;
	// a later manual review of the same commit is reported by its own Check.
	var summary strings.Builder
	fmt.Fprintf(&summary, "**Not reviewed by this automatic trigger.** When commit `%s` was evaluated, the automatic review limit for PR #%d had been reached, so no reviewer ran and no allowance was used.\n\n", head, req.PullNumber)
	if checkpoint == nil {
		summary.WriteString("At that time no reviewer had succeeded on this pull request, so there was no shared review checkpoint.\n\n")
	} else {
		fmt.Fprintf(&summary, "Shared review checkpoint at that time: `%s`. This trigger reviewed no changes after it; a review still running then, or a later manual review, may cover them. %s\n\n", checkpoint.Head, prepare.SharedCheckpointNote)
	}
	fmt.Fprintf(&summary, "To review newer changes, an operator can start a manual review of PR #%d, or raise the automatic follow-up limit in review settings and push a new commit; raising the limit does not review commits already skipped. GitHub **Re-run** does not start a review.\n\n", req.PullNumber)
	fmt.Fprintf(&summary, "Run `%s` · PR #%d\n\nThis Check records a skipped automatic review. It does not certify review coverage or whether the code should merge.\n", req.RunID, req.PullNumber)
	check := Check{Name: CheckName, RunID: CheckExternalID(req.RunID, 0), Head: head, Status: "completed", Conclusion: "skipped",
		DetailsURL: pullRequestURL(req.Repository, req.PullNumber),
		Output:     Output{Title: limitTitle, Summary: summary.String()}}
	finish := telemetry.Start(ctx, "github_check_update")
	github, err := r.mintCheckClient(ctx, req.Repository)
	if err == nil {
		var skipped []CheckIdentity
		// Another trigger for this PR's capped head already reported it; a
		// skipped Check for another PR on the same commit does not count.
		skipped, err = github.checks(ctx, req.Repository, head, func(c CheckIdentity) bool {
			return c.Status == "completed" && c.Conclusion == "skipped" && c.Output.Title == limitTitle && c.DetailsURL == check.DetailsURL
		})
		if err == nil && len(skipped) == 0 {
			_, err = github.Upsert(ctx, req.Repository, check, 0)
		} else if err == nil {
			checkReceipt(ctx, "skipped", skipped[0], "automatic_limit_check_reused")
		}
	}
	finish(err)
	if err != nil {
		return err
	}
	*result = Result{RunID: req.RunID, Status: "completed", Conclusion: "skipped"}
	return nil
}

// timingFailure classifies a reporting timing-evidence failure.
func timingFailure(err error) error {
	return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "report timing evidence could not be retained", Cause: err}
}

// evidenceFailure classifies a failed reporting read. A proven-missing or
// integrity-failed object is evidence MAR cannot accept, even when the
// service response that proved it rides along; any other storage, service or
// deadline failure says nothing about the evidence and is an artifact
// transfer failure; anything else is invalid. message is MAR-authored, and the
// cause's own MAR-authored text (which object, what failed) is appended.
func evidenceFailure(message string, err error) error {
	class := reviewer.InvalidOutput
	_, service := artifacts.ServiceDetails(err)
	switch {
	case errors.Is(err, stage.ErrMissing) || artifacts.IsNotFound(err) || errors.Is(err, artifacts.ErrIntegrity):
	case service || errors.Is(err, reviewprogress.ErrStorage) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		class = reviewer.ArtifactTransfer
	}
	if detail := failure.Message(err); detail != "" {
		message += ": " + detail
	} else if detail, ok := artifacts.ServiceMessage(err); ok {
		message += ": " + detail
	}
	return &reviewer.Error{Classification: class, Phase: "evidence", Message: message, Cause: err}
}

// checkpointFailure classifies a failed reviewed-commit checkpoint. A storage
// failure or a write that stayed busy is a transient transfer failure; a run
// without a matching accepted admission is a deterministic invalid request;
// anything else (a missing or corrupt progress record) is invalid output.
// The progress store's own MAR-authored text names what failed.
func checkpointFailure(err error) error {
	class, message := reviewer.InvalidOutput, "reviewed commit checkpoint could not be recorded"
	switch {
	case errors.Is(err, reviewprogress.ErrNoMatchingAdmission):
		class, message = reviewer.InvalidRequest, "reviewed commit checkpoint has no matching accepted admission for this run"
	case errors.Is(err, reviewprogress.ErrBusy):
		class, message = reviewer.ArtifactTransfer, "reviewed commit checkpoint stayed busy under concurrent review progress updates"
	case errors.Is(err, reviewprogress.ErrStorage):
		class = reviewer.ArtifactTransfer
		fallthrough
	default:
		if detail := failure.Message(err); detail != "" {
			message += ": " + detail
		}
	}
	return &reviewer.Error{Classification: class, Phase: "checkpoint", Message: message, Cause: err}
}

// failures is a failed report's primary failure followed by the independent
// failures that also happened. errors.Is/As reach every one; the first names
// the report's failure.
type failures struct{ errs []error }

func (f *failures) Error() string   { return errors.Join(f.errs...).Error() }
func (f *failures) Unwrap() []error { return f.errs }

// joinFailures keeps errs in order without nils; the first is primary.
func joinFailures(errs ...error) error {
	var out []error
	for _, err := range errs {
		if nested, ok := err.(*failures); ok {
			out = append(out, nested.errs...)
		} else if err != nil {
			out = append(out, err)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return &failures{errs: out}
}

// Failures lists the independent failures of a failed report, primary
// first: a workflow read or GitHub failure precedes a checkpoint, evidence,
// join or timing failure. It is nil for a nil err.
func Failures(err error) []error {
	if f, ok := err.(*failures); ok {
		return f.errs
	}
	if err == nil {
		return nil
	}
	return []error{err}
}

// PrimaryFailure is the one failure that names a failed report, the first of
// Failures. A caller derives both the failure's classification and its
// message from it, so the two always describe the same failure.
func PrimaryFailure(err error) error {
	if all := Failures(err); len(all) > 0 {
		return all[0]
	}
	return nil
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

// extractSuffix keys an instance's extraction task state apart from its review.
const extractSuffix = "/extract"

// mapIterations attributes events to their Map iteration by ancestry rather
// than interleaved event order. Parents always precede children in history.
// Events after an iteration or the Map state ends belong to no iteration.
func mapIterations(events []types.HistoryEvent) map[int64]int {
	index := make(map[int64]int, len(events))
	for _, event := range events {
		switch event.Type {
		case types.HistoryEventTypeMapIterationStarted:
			if detail := event.MapIterationStartedEventDetails; detail != nil {
				index[event.Id] = int(detail.Index)
			}
			continue
		case types.HistoryEventTypeMapIterationSucceeded, types.HistoryEventTypeMapIterationFailed, types.HistoryEventTypeMapIterationAborted,
			types.HistoryEventTypeMapStateExited, types.HistoryEventTypeMapStateSucceeded, types.HistoryEventTypeMapStateFailed, types.HistoryEventTypeMapStateAborted:
			continue
		}
		if i, ok := index[event.PreviousEventId]; ok && event.PreviousEventId < event.Id {
			index[event.Id] = i
		}
	}
	return index
}

// iterationReviewer names the selected instance of an event inside a Map iteration.
func iterationReviewer(iterations map[int64]int, event types.HistoryEvent, selected []cloudstage.ProviderWork) (cloudstage.ProviderWork, bool) {
	i, ok := iterations[event.Id]
	if !ok || i < 0 || i >= len(selected) {
		return cloudstage.ProviderWork{}, false
	}
	return selected[i], true
}

func taskStates(events []types.HistoryEvent, selected ...[]cloudstage.ProviderWork) map[string]string {
	byID := make(map[int64]types.HistoryEvent, len(events))
	states := map[string]string{}
	iterations := mapIterations(events)
	instanceName := func(event types.HistoryEvent, name string) string {
		if len(selected) == 0 {
			return name
		}
		p, ok := iterationReviewer(iterations, event, selected[0])
		switch {
		case ok && name == "extract":
			return p.ReviewerKey() + extractSuffix
		case ok && p.Provider == name:
			return p.ReviewerKey()
		}
		return name
	}
	for _, event := range events {
		byID[event.Id] = event
		if (event.Type == types.HistoryEventTypeTaskStateEntered || event.Type == types.HistoryEventTypeWaitStateEntered) && event.StateEnteredEventDetails != nil {
			if name := stageName(aws.ToString(event.StateEnteredEventDetails.Name)); name != "" {
				states[instanceName(event, name)] = "running"
			}
		}
		status := ""
		switch event.Type {
		case types.HistoryEventTypeTaskScheduled:
			// An ASL retry schedules a new attempt without entering the task
			// state again. Do not retain the previous attempt's failure while
			// the retry is launching or running.
			status = "running"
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
	if strings.HasSuffix(name, "PrepareCapacityFallback") {
		return "Prepare"
	}
	for _, stage := range []string{"Normalize", "Finalize"} {
		for _, suffix := range []string{"Retry2", "Retry3", "RetryWait1", "RetryWait2"} {
			if strings.HasSuffix(name, stage+suffix) {
				return stage
			}
		}
	}
	for _, stage := range []string{"Admission", "Prepare", "Normalize", "Finalize"} {
		if strings.HasSuffix(name, stage) {
			return stage
		}
	}
	// One extraction task per Map branch; its instance comes from the iteration.
	// A retry wait is entered only after the recovery guard approves it.
	// Probe tasks must not overwrite the failed extraction while deciding.
	for _, suffix := range []string{"Extract", "ExtractRetry2", "ExtractRetry3", "ExtractRetryWait1", "ExtractRetryWait2"} {
		if strings.HasSuffix(name, suffix) {
			return "extract"
		}
	}
	for _, provider := range []string{"Codex", "Claude", "Grok", "Antigravity", "Muse"} {
		for _, suffix := range []string{"Review1", "Review2", "Review3", "Review"} {
			if strings.HasSuffix(name, provider+suffix) || strings.HasSuffix(name, provider+"LaunchFixture"+suffix) {
				return strings.ToLower(provider)
			}
		}
	}
	return ""
}

// A caught deadline failure can end redrive control flow as FAILED/SUCCEEDED.
// Keep its explicit timeout truthful; publication verification still overrides.
func originalExecutionTimedOut(history []types.HistoryEvent, terminalError string, started *time.Time) bool {
	if terminalError == cloudstage.ExecutionDeadlineFailure {
		return true
	}
	for _, event := range history {
		if failed := event.TaskFailedEventDetails; failed != nil && aws.ToString(failed.Error) == cloudstage.ExecutionDeadlineFailure {
			return true
		}
		// ECS .sync exposes a nonzero host exit as States.TaskFailed. It
		// cannot transport the host's typed deadline error. Use AWS's task
		// failure timestamp and original execution start, never reporter time
		// or RedriveDate, to retain exhaustion of the original hour.
		failed := event.TaskFailedEventDetails
		if started != nil && event.Type == types.HistoryEventTypeTaskFailed &&
			failed != nil && aws.ToString(failed.ResourceType) == "ecs" &&
			aws.ToString(failed.Error) == "States.TaskFailed" &&
			event.Timestamp != nil && !event.Timestamp.Before(started.Add(time.Hour)) {
			return true
		}
	}
	return false
}
