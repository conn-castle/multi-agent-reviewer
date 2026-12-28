// Package reviewstatus projects canonical execution and artifact state onto a
// GitHub Check. It does not schedule reviews or persist a second status model.
package reviewstatus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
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
	// ReadProviderManifest is required when reporting reviewer outcomes.
	ReadProviderManifest func(context.Context, string, stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error)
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
	// FixtureJoin reports only the join verdict of a fixture execution. The
	// execution's frozen provider outcomes must all be fixture outcomes.
	FixtureJoin bool `json:"fixture_join,omitempty"`
	// Normalization requests one branch's typed normalization result instead of a
	// Check update. It never reaches the native-provider reconciler.
	Normalization *NormalizationReport `json:"extraction,omitempty"`
	// Preparation probes preparation startup without writing a Check.
	Preparation *PreparationRetryProbe `json:"preparation,omitempty"`
	// Consolidation probes aggregate startup without writing a Check.
	Consolidation *ConsolidationRetryProbe `json:"normalization,omitempty"`
	// Publication only proves startup safety; it never reports publication.
	Publish *PublicationRetryProbe `json:"finalization,omitempty"`
	// ProviderBranch names the branch whose native review this Check update
	// follows; the result then also carries that branch's verified native
	// outcome, so the workflow need not launch normalization to skip a failure.
	ProviderBranch *BranchIdentity `json:"provider_branch,omitempty"`
	// StageStartedAt is overwritten by SFN from a once-captured host timestamp.
	StageStartedAt    string `json:"stage_started_at,omitempty"`
	ExecutionDeadline string `json:"execution_deadline,omitempty"`
}

// stageProbes counts the startup probes of stages that no branch report covers.
func (e Event) stageProbes() (n int) {
	for _, probe := range []*ConsolidationRetryProbe{e.Preparation, e.Consolidation, e.Publish} {
		if probe != nil {
			n++
		}
	}
	return n
}

// writesCheck reports a request that only the Check-writing reporter serves.
func (e Event) writesCheck() bool {
	return e.CheckAction != nil || e.ProviderBranch != nil || e.Join != nil || e.Failed || e.WorkflowFailure != nil || e.FixtureJoin
}

// CredentialFree reports exactly one branch report or startup probe, the only
// work of the reporter that has no GitHub credentials or Check permissions.
func (e Event) CredentialFree() bool {
	reports := e.stageProbes()
	if e.Normalization != nil {
		reports++
	}
	return reports == 1 && !e.writesCheck()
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
	PreparationRetry   *bool          `json:"preparation_retry,omitempty"`
	NormalizationRetry *bool          `json:"extraction_retry,omitempty"`
	ConsolidationRetry *bool          `json:"normalization_retry,omitempty"`
	PublicationRetry   *bool          `json:"finalization_retry,omitempty"`
	Native             *NativeOutcome `json:"native,omitempty"`
}

// ServiceFailureClass is the report classification of an unclassified AWS
// service failure; its Lambda error type is ReportFailed.service.
const ServiceFailureClass = "service"

// NewReporter checks the required manifest reader when wiring the handler.
func NewReporter(config Reporter) (Reporter, error) {
	if err := config.validate(); err != nil {
		return Reporter{}, err
	}
	return config, nil
}

func (r Reporter) validate() error {
	if r.ReadProviderManifest == nil {
		return failure.New("provider manifest reader is not configured")
	}
	return nil
}

func (r Reporter) ReportResult(ctx context.Context, event Event) (Result, error) {
	ctx = telemetry.Logs(ctx, "report")
	result := Result{Status: "unknown"}
	if err := r.validate(); err != nil {
		return result, err
	}
	err := r.report(ctx, event, &result)
	return result, err
}

func (r Reporter) report(ctx context.Context, event Event, result *Result) (retErr error) {
	arn := event.ExecutionARN
	prefix := r.ExecutionPrefix
	if prefix == "" || !strings.HasPrefix(arn, prefix) || strings.TrimPrefix(arn, prefix) == "" {
		logUnretainedJoin(ctx, arn, event.Join, "outside_workflow")
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "reporting execution is outside the configured workflow"}
	}
	// Records logged by shared code (service_failure) join this execution.
	ctx = logctx.ReviewExecution(ctx, arn)
	execution, err := r.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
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
		// A carried join's record names the rejection; one line per event.
		if event.Join == nil {
			slog.InfoContext(ctx, "review_report_canary_target_rejected", "execution_arn", arn)
		}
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
		logctx.ConsolidationAttemptID, req.ConsolidationAttemptID)
	probes := event.stageProbes()
	if probes > 0 && (probes > 1 || event.Normalization != nil || event.writesCheck()) {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "stage retry probe cannot be combined with a Check update or branch report"}
	}
	if event.ProviderBranch != nil {
		branch, found := branchOf(req, *event.ProviderBranch)
		if !found || event.Normalization != nil || event.Join != nil || event.Failed {
			return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "provider report does not name a branch of this execution"}
		}
		// Deciding the branch's route never fails or replaces the Check update.
		defer func() {
			if retErr == nil {
				result.Native = r.nativeOutcome(ctx, req, branch)
				if result.Native != nil && result.Native.Outcome == "failed" {
					// The workflow decides the normalization skip after this callback;
					// this records only the failure the reporter verified.
					slog.DebugContext(ctx, "native_outcome_verified", "operation", "report_native_outcome", "outcome", "failed",
						logctx.Provider, branch.Provider, logctx.ReviewerID, logctx.Token(branch.ReviewerKey()), logctx.ProviderAttemptID, branch.ProviderAttemptID)
				}
			}
		}()
	}
	// Extraction/join evidence stays with its own generation. Superseded
	// executions cannot create Checks or overwrite the latest attempt.
	knownCheckID := int64(0)
	var previousExecutionARN string
	if event.Normalization == nil && probes == 0 && r.Recovery != nil {
		var superseded bool
		knownCheckID, previousExecutionARN, superseded, err = r.latestAttempt(ctx, arn, req, event.Join, result)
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
	if event.Normalization != nil && (event.Join != nil || event.Failed) {
		logUnretainedJoin(ctx, arn, event.Join, "combined_with_extraction")
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "normalization report cannot be combined with a Check update"}
	}
	if event.Join != nil {
		joinErr := r.logJoin(ctx, arn, req, *event.Join)
		defer func() { retErr = joinFailures(retErr, joinErr) }()
	}

	switch {
	case event.Preparation != nil:
		return r.preparationRetry(ctx, req, *event.Preparation, result)
	case event.Publish != nil:
		return r.publicationRetry(ctx, req, *event.Publish, result)
	case event.Consolidation != nil:
		return r.consolidationRetry(ctx, req, *event.Consolidation, result)
	case event.Normalization != nil:
		return r.reportBranch(ctx, arn, req, *event.Normalization, result)
	}
	owner, name, _ := prepare.ParseRepository(req.Repository) // DecodePrepare validated it.
	req.Repository = owner + "/" + name
	return r.reportCheck(ctx, arn, execution, event.Failed, req, knownCheckID, previousExecutionARN, result)
}

// latestAttempt returns this generation's known Check ID, or settles a superseded report.
func (r Reporter) latestAttempt(ctx context.Context, arn string, req cloudstage.PrepareRequest, join *JoinObservation, result *Result) (knownCheckID int64, previousExecutionARN string, superseded bool, err error) {
	latest, err := r.Recovery(ctx, req.RunID)
	if err != nil {
		return 0, "", false, err
	}
	if latest.Execution != "" && latest.Execution != arn {
		if join != nil {
			if err := r.logJoin(ctx, arn, req, *join); err != nil {
				return 0, "", true, err
			}
		}
		stale := logctx.With(ctx, "latest_execution_arn", logctx.ExecutionARN(latest.Execution))
		var id int64
		if req.Recovery == nil {
			id = latest.CheckID
		}
		checkReceipt(stale, "skipped", CheckIdentity{ID: id}, "execution_superseded")
		*result = Result{RunID: req.RunID, Status: "superseded"}
		return 0, "", true, nil
	}
	if req.Recovery != nil && latest.Generation == req.Recovery.Generation {
		previousExecutionARN = logctx.ExecutionARN(latest.OriginalExecution)
		if latest.Generation > 1 {
			if colon := strings.LastIndexByte(arn, ':'); colon >= 0 {
				previousExecutionARN = logctx.ExecutionARN(fmt.Sprintf("%s:resume-%s-%d", arn[:colon], req.RunID, latest.Generation-1))
			}
		}
		return latest.LatestCheckID, previousExecutionARN, false, nil
	}
	if req.Recovery == nil && latest.Generation == 0 && latest.Execution == arn && latest.CheckID > 0 {
		return latest.CheckID, "", false, nil
	}
	return 0, "", false, nil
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
	if !fixture || event.Join == nil || event.Normalization != nil {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "join", Message: "fixture join request does not match a fixture execution"}
	}
	if err := r.logJoin(ctx, arn, req, *event.Join); err != nil {
		return err
	}
	result.Status = "recorded"
	return nil
}

// reportCheck reports a Check-path execution. It reads live history, records the
// review checkpoint and offers Resume; it returns early, without a Check, when there is none to publish yet.
func (r Reporter) reportCheck(ctx context.Context, arn string, execution *sfn.DescribeExecutionOutput, failed bool, req cloudstage.PrepareRequest, knownCheckID int64, previousExecutionARN string, result *Result) (retErr error) {
	if aws.ToString(execution.Output) == `"duplicate_head"` {
		return nil
	}
	admission, err := r.readAdmission(ctx, req)
	if err != nil {
		return err
	}
	settled, err := r.preparationPolicy(ctx, req, result, admission)
	if settled || err != nil {
		return err
	}
	snapshot, err := r.readRunCommit(ctx, req.RunID)
	if err != nil {
		return err
	}
	generation := int64(0)
	if req.Recovery != nil {
		generation = req.Recovery.Generation
	}
	if execution.Status == types.ExecutionStatusSucceeded {
		switch aws.ToString(execution.Output) {
		case `"no_changes"`:
			_, _, head, err := r.reviewSnapshot(req, admission, snapshot)
			if err != nil {
				return err
			}
			return r.reportPreAgentNoChanges(ctx, req, generation, head, knownCheckID, previousExecutionARN, result)
		case `"license_blocked"`:
			return r.reportLicenseBlocked(ctx, arn, execution, req, admission, snapshot, knownCheckID, generation, previousExecutionARN, result)
		}
	}
	history, err := r.executionHistory(ctx, arn)
	if err != nil {
		return err
	}
	states := taskStates(history, req.Providers)
	prepareSucceeded := states["Prepare"] == "success"
	if snapshot.Raw == nil && prepareSucceeded {
		// Prepare may have committed after the first read, before history
		// recorded its success. Refresh once before treating it as missing.
		snapshot, err = r.readRunCommit(ctx, req.RunID)
		if err != nil {
			return err
		}
	}
	prepared := snapshot.Raw != nil
	// Admission must resolve before any visible Check or reaction. During
	// preparation there is no completed snapshot yet; its entered task plus
	// successful admission prove that the workflow took the accepted route.
	// A retained head alone never proves admission (including capped/no-diff
	// starts). Task-start events can now show preparation while it is running.
	if !prepared && !prepareSucceeded && execution.Status == types.ExecutionStatusRunning && !failed &&
		(states["Admission"] != "success" || states["Prepare"] != "running") {
		return nil
	}
	terminal := execution.Status != types.ExecutionStatusRunning || failed
	finished := terminal || states["Publish"] == "success"
	check := Check{Name: CheckName, RunID: CheckExternalID(req.RunID, generation), Status: "in_progress", Output: Output{Title: "Review in progress"}}
	// An omitted details URL defaults to the App's homepage, which can be an
	// obsolete installation callback. Keep the Check linked to the actual PR.
	check.DetailsURL = pullRequestURL(req.Repository, req.PullNumber)
	if snapshot.Raw == nil && (prepareSucceeded || req.Recovery != nil) {
		return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: stage.ErrPreparationMissing.Error(), Cause: stage.ErrPreparationMissing}
	}
	run, runRaw, head, err := r.reviewSnapshot(req, admission, snapshot)
	if err != nil {
		return err
	}
	check.Head = head
	// No Check on a guessed head while preparation is still resolving it.
	if check.Head == "" && !terminal {
		return nil
	}
	// The trusted reporter also observes failed/unreconciled workflows, which
	// may never reach Publish. A committed reviewer success still counts.
	var checkpointErr, evidenceErr error
	defer func() { retErr = joinFailures(retErr, checkpointErr, evidenceErr) }()
	if execution.StartDate != nil {
		check.StartedAt = execution.StartDate.UTC().Format(time.RFC3339)
	}
	s := &checkSummary{ended: execution.Status != types.ExecutionStatusRunning}
	s.writeHeader(req, run, runRaw != nil, check.StartedAt, check.Head)
	if err := r.appendLicenseWarning(ctx, req.RunID, generation, s); err != nil {
		return err
	}
	switch {
	case runRaw != nil:
		s.add("Prepare", "success")
	case terminal:
		s.add("Prepare", "failed")
	default:
		s.add("Prepare", "running")
	}
	// Decode the verified aggregate record before normalization accounting.
	normPresent, norm, err := r.consolidationRecord(ctx, req)
	if err != nil {
		return err
	}
	var successes int
	successes, evidenceErr = r.reviewerOutcomes(ctx, s, req, run, runRaw, states, finished)
	checkpointErr = r.recordCheckpoint(ctx, successes, run, runRaw != nil)
	normSuccess := false
	if normPresent {
		var normErr error
		normSuccess, normErr = r.consolidationOutcome(ctx, s, req, run, norm)
		evidenceErr = joinFailures(evidenceErr, normErr)
	} else if successes > 0 || !finished {
		s.add("Consolidate", missingOutcome(states["Consolidate"], finished))
	} else {
		s.add("Consolidate", "not_started")
	}
	if states["Publish"] == "success" {
		if normSuccess {
			s.add("Publish", "success")
		} else {
			s.WriteString("- **Publish:** no review published because Consolidate did not succeed.\n- **History:** recorded.\n")
		}
	} else {
		s.add("Publish", missingOutcome(states["Publish"], finished))
	}
	if checkpointErr != nil {
		s.add("Reviewed-commit checkpoint", "failed")
		s.WriteString("  MAR could not save which commit was reviewed. Ask the operator to check the logs for this run.\n")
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
	if !published && terminal {
		snapshotUnavailable := slices.ContainsFunc(history, func(event types.HistoryEvent) bool {
			failed := event.TaskFailedEventDetails
			return failed != nil && aws.ToString(failed.Error) == stage.SnapshotUnavailableFailure
		})
		// ECS reports a generic task failure. Recheck the pinned key only
		// when Prepare failed and had previously committed its result.
		if !snapshotUnavailable && states["Prepare"] == "failed" && snapshot.Raw != nil {
			snapshotUnavailable = errors.Is(snapshot.CheckSnapshotAvailable(ctx, r.Evidence, req.Bucket), stage.ErrSnapshotUnavailable)
		}
		if snapshotUnavailable {
			fmt.Fprintf(s, "\n%s\n", stage.ErrSnapshotUnavailable)
		} else if s.action && !normSuccess && r.OfferResume != nil {
			if req.Recovery == nil && knownCheckID == 0 && r.GitHub != nil {
				var checkErr error
				knownCheckID, check.Head, checkErr = r.ensureTerminalCheck(ctx, req, check, s)
				if checkErr != nil {
					return checkErr
				}
			}
			evidenceErr = joinFailures(evidenceErr, r.offerResume(WithKnownCheckID(ctx, knownCheckID), s, &check, req, arn))
		}
	}
	if r.ManagementURL != "" {
		s.writeReconnectLinks(r.ManagementURL)
	}
	s.WriteString(checkFooter)
	check.Output.Summary = s.String()
	*result = Result{RunID: req.RunID, Status: check.Status, Conclusion: check.Conclusion}
	return r.publishCheck(ctx, req, check, knownCheckID, generation, runRaw != nil, previousExecutionARN, result)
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
		slog.WarnContext(ctx, "review_report_artifact", "run_id", runID, "key", key, "present", true, "read_failed", true, logctx.CauseOf(err).Attr())
	}
	if err != nil {
		if detail := failure.Message(err); detail != "" {
			return nil, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "evidence", Message: detail, Cause: err}
		}
		return nil, evidenceFailure("reporting artifact "+key+" could not be read", err)
	}
	return body, nil
}

func (r Reporter) readAdmission(ctx context.Context, req cloudstage.PrepareRequest) (*cloudstage.AdmissionHandoff, error) {
	raw, err := r.readRunArtifact(ctx, req.RunID, cloudstage.AdmissionPath)
	if err != nil || raw == nil {
		return nil, err
	}
	admission, err := cloudstage.DecodeAdmissionRecord(raw, req.RunID)
	if err != nil {
		return nil, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review admission is invalid", Cause: err}
	}
	if admission.Admission.Automatic != req.Automatic || req.Settings != nil && admission.RepositoryID != req.Settings.RepositoryID {
		return nil, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review admission differs from the execution input"}
	}
	return &admission, nil
}

// preparationPolicy reports whether admission settled the report.
func (r Reporter) preparationPolicy(ctx context.Context, req cloudstage.PrepareRequest, result *Result, admission *cloudstage.AdmissionHandoff) (settled bool, err error) {
	if admission == nil {
		return false, nil
	}
	a := admission.Admission
	switch a.Rejection {
	case "duplicate_head":
		return true, nil
	case "no_changes":
		*result = Result{RunID: req.RunID, Status: "skipped"}
		return true, nil
	case "review_limit_reached":
		return true, r.reportLimit(ctx, req, a.Head, a.Checkpoint, result)
	default:
		return false, nil
	}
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

func (r Reporter) readRunCommit(ctx context.Context, runID string) (stage.LoadedRun, error) {
	loaded, err := stage.ReadRunCommit(runID, func() (io.ReadCloser, error) {
		path := artifacts.PrepareResultPath
		stream, canStream := r.Evidence.(artifacts.ObjectOpener)
		if canStream {
			key, err := artifacts.RunKey(runID, path)
			if err != nil {
				return nil, err
			}
			finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "open_status_artifact", Resource: key})
			found, probed, err := artifacts.ProbeExists(ctx, r.Evidence, r.Bucket, key)
			var body io.ReadCloser
			if err == nil && (!probed || found) {
				body, err = stream.OpenObject(ctx, r.Bucket, key, stage.MaxPrepareResultBytes)
			}
			finish(telemetry.Event{}, err)
			if !probed && artifacts.IsNotFound(err) {
				return nil, nil
			}
			if err != nil {
				return nil, evidenceFailure("reporting artifact "+key+" could not be opened", err)
			}
			return body, nil
		}
		body, err := r.readRunArtifact(ctx, runID, path)
		if body == nil || err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(body)), nil
	})
	if errors.Is(err, stage.ErrPreparationMissing) {
		return stage.LoadedRun{}, nil
	}
	if err != nil {
		var classified *reviewer.Error
		if errors.As(err, &classified) {
			return stage.LoadedRun{}, err
		}
		return stage.LoadedRun{}, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: reviewer.FailureMessage(err), Cause: err}
	}
	return loaded, nil
}

// reviewSnapshot uses the admitted head while preparation is running or failed.
func (r Reporter) reviewSnapshot(req cloudstage.PrepareRequest, admission *cloudstage.AdmissionHandoff, loaded stage.LoadedRun) (run prepare.Manifest, runRaw []byte, head string, err error) {
	if loaded.Raw != nil {
		run = loaded.Manifest
		if run.PullRequest != req.PullNumber || !strings.EqualFold(run.Repository.Owner+"/"+run.Repository.Name, req.Repository) ||
			admission != nil && (run.HeadCommit != admission.Admission.Head || run.BaseCommit != admission.Admission.Base || run.Repository.ID != admission.RepositoryID) {
			return run, loaded.Raw, "", &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "review run manifest is invalid"}
		}
		return run, loaded.Raw, run.HeadCommit, nil
	}
	if admission != nil {
		return run, nil, admission.Admission.Head, nil
	}
	return run, nil, "", nil
}

func pullRequestURL(repository string, pullNumber int) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", repository, pullNumber)
}

// normalizationRecord reads the aggregate record; norm is nil when it is invalid or another attempt's.
func (r Reporter) consolidationRecord(ctx context.Context, req cloudstage.PrepareRequest) (present bool, norm *manifests.ConsolidationAttempt, err error) {
	if r.Evidence != nil {
		commit, _, err := stage.LoadConsolidateManifest(ctx, r.Evidence, req.Bucket, req.RunID, req.ConsolidationAttemptID)
		switch {
		case errors.Is(err, stage.ErrMissing):
			return false, nil, nil
		case errors.Is(err, stage.ErrInvalidFindingsCommit), errors.Is(err, artifacts.ErrSizeLimit), errors.Is(err, artifacts.ErrIntegrity):
			return true, nil, nil
		case err != nil:
			return false, nil, evidenceFailure("Consolidate result could not be read", err)
		default:
			return true, &commit.Manifest, nil
		}
	}
	return false, nil, nil
}

// checkSummary builds a Check summary and tallies the outcomes behind its conclusion.
type checkSummary struct {
	strings.Builder
	failures int
	action   bool
	blocked  map[string]bool // providers whose account needs action
	// ended is set when the execution is no longer running: that report,
	// not the workflow's own report step, logs lost evidence.
	ended bool
}

func (s *checkSummary) block(provider string) {
	if s.blocked == nil {
		s.blocked = map[string]bool{}
	}
	s.blocked[provider] = true
}

func (s *checkSummary) addText(label, class, text string) {
	failed := class != "success" && class != "pending" && class != "running" && class != "not_started"
	fmt.Fprintf(s, "- **%s:** %s\n", label, text)
	if failed {
		s.failures++
	}
	if class == "authentication_required" || class == "usage_limit" {
		s.action = true
	}
}

// lostEvidence names, on the report made after the execution ended, a stored
// record that failed verification or a fidelity-warnings record that committed
// consolidation referenced but is missing. Other missing records are not logged: a
// step that a stopped, failed or timed-out execution cut short has its own
// failure lines. A returned error is reported by review_status_update_failed.
func (s *checkSummary) lostEvidence(ctx context.Context, runID, evidence, reviewerID, class string) {
	if !s.ended {
		return
	}
	attrs := []any{"run_id", runID, "evidence", evidence, "classification", class}
	if reviewerID != "" {
		attrs = append(attrs, logctx.ReviewerID, logctx.Token(reviewerID))
	}
	slog.ErrorContext(ctx, "review_evidence_unavailable", attrs...)
}

func (s *checkSummary) add(label, class string) {
	s.addText(label, class, reviewer.OutcomeText(class))
}

// checkLFSNoteLimit leaves most of the Check summary for reviewer outcomes. The
// published review lists as many paths as fit in its own body.
const checkLFSNoteLimit = 8 << 10

func (s *checkSummary) writeHeader(req cloudstage.PrepareRequest, run prepare.Manifest, prepared bool, startedAt, head string) {
	if prepared {
		if scope := run.ReviewRange; scope != nil {
			fmt.Fprintf(s, "%s review `%s...%s` (range selected before this run: %s).\n", scope.Scope, scope.BaseCommit, run.HeadCommit, scope.Reason)
		}
		if run.ReviewRange != nil && run.ReviewRange.Scope == "incremental" {
			s.WriteString("\nIncremental reviews cover only the listed changes; earlier findings are not reassessed or resolved. " + prepare.SharedCheckpointNote + "\n\n")
		}
		if note := run.LFSNote(checkLFSNoteLimit); note != "" {
			s.WriteString("\n" + note)
		}
	}
	fmt.Fprintf(s, "Run `%s` · PR #%d\n\n", req.RunID, req.PullNumber)
	fmt.Fprintf(s, "[Other reviewed commits and their Checks](%s/commits) · each commit may have a separate run.\n\n", pullRequestURL(req.Repository, req.PullNumber))
	if startedAt != "" {
		fmt.Fprintf(s, "Workflow admitted: %s. This clock includes preparation and task startup. Each admitted run finishes against its own reviewed commit, even after updates or merge.\n\n", startedAt)
	}
	if head == "" {
		s.WriteString("The review failed before MAR recorded which commit to review. This Check is shown on the PR's latest commit, but that commit was not reviewed.\n\n")
		return
	}
	fmt.Fprintf(s, "Review snapshot: `%s`\n\n", head)
	if req.Recovery != nil {
		fmt.Fprintf(s, "**Recovery attempt %d** uses this original pinned commit and the currently deployed release.\n\n", req.Recovery.Generation)
		for _, p := range req.Providers {
			if p.ReuseNative {
				fmt.Fprintf(s, "- Reused native review: %s; Normalize runs again in this recovery.\n", p.ReviewerKey())
			}
		}
	}
}

func (s *checkSummary) writeReconnectLinks(managementURL string) {
	for _, provider := range reviewsettings.Providers {
		if s.blocked[provider] {
			name := findings.ProviderHeading(provider)
			fmt.Fprintf(s, "\n[Reconnect or switch %s account](%s/connections/%s). That page shows the account from the last sign-in, not how much usage is left. If the usage limit was reached, you can instead wait for it to reset.\n", name, strings.TrimSuffix(managementURL, "/"), provider)
		}
	}
}

func (r Reporter) readProviderResult(ctx context.Context, runID string, p cloudstage.ProviderWork) (stage.LoadedProviderAttempt, error) {
	id := stage.ProviderAttemptIdentity{Provider: p.Provider, ReviewerID: p.ReviewerID, AttemptID: p.ProviderAttemptID}
	key := artifacts.RunPrefix(runID) + "/" + manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "read_status_artifact", Resource: key})
	attempt, err := r.ReadProviderManifest(ctx, runID, id)
	finish(telemetry.Event{ResponseSHA256: attempt.ManifestSHA256, ResponseBytes: attempt.ManifestSize}, err)
	return attempt, err
}

// reviewerOutcomes adds each reviewer's outcome (and a native success's normalization) and counts successes.
func (r Reporter) reviewerOutcomes(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, run prepare.Manifest, runRaw []byte, states map[string]string, finished bool) (successes int, evidenceErr error) {
	loadedRun := stage.LoadedRun{Manifest: run}
	loadedRun.Size, loadedRun.SHA256 = artifacts.HashBytes(runRaw)
	for _, provider := range req.Providers {
		loaded, err := r.readProviderResult(ctx, req.RunID, provider)
		class := missingOutcome(states[provider.ReviewerKey()], finished)
		incomplete, nativeSuccess, returned := "", false, false
		detail := ""
		if errors.Is(err, stage.ErrInvalidProviderCommit) {
			class = "invalid_manifest"
		} else if err != nil && !errors.Is(err, stage.ErrMissing) {
			evidenceErr = joinFailures(evidenceErr, evidenceFailure("reviewer "+provider.ReviewerKey()+" completion record could not be read", err))
			class = "artifact_transfer_failed"
		} else if err == nil {
			m := loaded.Manifest
			if err == nil && runRaw != nil && m.Outcome == "success" {
				err = validateSuccessfulReviewer(run, runRaw, m)
				if err != nil {
					returned = true
					evidenceErr = joinFailures(evidenceErr, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report",
						Message: "reviewer " + provider.ReviewerKey() + " result does not match this run: " + failure.Message(err), Cause: err})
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
			label = findings.EscapeMarkdown(run.ReviewerDisplay(provider.ReviewerKey()))
		}
		if class == "usage_limit" || class == "authentication_required" {
			s.block(provider.Provider)
		}
		if class == "invalid_manifest" && !returned {
			s.lostEvidence(ctx, req.RunID, "review", provider.ReviewerKey(), class)
		}
		s.addText(label, class, reviewer.ProviderOutcomeText(provider.Provider, class, detail))
		if detail != "" {
			fmt.Fprintf(s, "  Diagnostic: %s\n", findings.LiteralMarkdown(detail))
		}
		if incomplete != "" {
			fmt.Fprintf(s, "- **%s logs:** some logs from this run were not saved; the operator can check the private %s for this attempt.\n", label, incomplete)
		}
		if nativeSuccess {
			missing := missingOutcome(states[provider.ReviewerKey()+normalizeSuffix], finished)
			evidenceErr = joinFailures(evidenceErr, r.normalizationOutcome(ctx, s, req, loadedRun, provider, label, missing))
		}
	}
	return successes, evidenceErr
}

// normalizationOutcome adds a native success's normalization outcome; missing applies while no record exists.
func (r Reporter) normalizationOutcome(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, loadedRun stage.LoadedRun, provider cloudstage.ProviderWork, label, missing string) (evidenceErr error) {
	// Normalization status is derived from its verified artifacts, never
	// from task exit or a workflow flag. A missing record is not empty.
	state, err := r.deriveNormalization(ctx, req.Bucket, loadedRun, provider, req.ConsolidationAttemptID)
	class := state.class
	if err != nil {
		evidenceErr = evidenceFailure("reviewer "+provider.ReviewerKey()+" normalization record could not be verified", err)
		class = "artifact_transfer_failed"
	} else if class == "missing" {
		class = missing
		if class == "not_started" {
			class = "missing_outcome" // A successful native review always requires Normalize.
		}
	}
	heading, text := "Normalize", reviewer.OutcomeText(class)
	if m := state.manifest; m != nil && m.Outcome == "failed" {
		heading, text = findings.StageHeading(heading, m.Agent), stage.NormalizeOutcomeText(*m)
	}
	if class == "usage_limit" || class == "authentication_required" {
		s.block(stage.NormalizeSelection(loadedRun.Manifest).Agent)
	}
	if class == "invalid_manifest" {
		s.lostEvidence(ctx, req.RunID, "extraction", provider.ReviewerKey(), class)
	}
	s.addText(label+" "+heading, class, text)
	if m := state.manifest; m != nil {
		if m.Failure != "" {
			fmt.Fprintf(s, "  Diagnostic: %s\n", findings.LiteralMarkdown(m.Failure))
		}
		if m.RecordedBy == "orchestration" {
			s.WriteString("  The Normalize task stopped before it could report what went wrong. Ask the operator to check the logs for this run.\n")
		}
		if incomplete := incompleteCapture(m.ExecutionEvidence); incomplete != "" {
			fmt.Fprintf(s, "- **%s Normalize logs:** some logs from this run were not saved; the operator can check the private %s for this attempt.\n", label, incomplete)
		}
	}
	return evidenceErr
}

func incompleteCapture(ref *reviewer.EvidenceReference) string {
	if ref == nil || ref.Complete {
		return ""
	}
	if strings.HasPrefix(ref.Path, "normalize/") {
		return "Normalize result"
	}
	if strings.HasSuffix(ref.Path, "/"+manifests.ReviewResultFile) {
		return "Review result"
	}
	return ""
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

// consolidationOutcome adds a present aggregate record's outcome; a nil norm means it is invalid.
func (r Reporter) consolidationOutcome(ctx context.Context, s *checkSummary, req cloudstage.PrepareRequest, run prepare.Manifest, norm *manifests.ConsolidationAttempt) (normSuccess bool, evidenceErr error) {
	if norm == nil {
		s.lostEvidence(ctx, req.RunID, "normalization", "", "invalid_manifest")
		s.add("Consolidate", "invalid_manifest")
		return false, nil
	}
	m := *norm
	normSuccess = m.Outcome == "success"
	agent, text := stage.ConsolidateOutcome(m)
	if agent != "" && (m.Classification == "usage_limit" || m.Classification == "authentication_required") {
		s.block(agent)
	}
	s.addText(findings.StageHeading("Consolidate", agent), m.Classification, text)
	if m.Failure != "" {
		fmt.Fprintf(s, "  Diagnostic: %s\n", findings.LiteralMarkdown(m.Failure))
	}
	if normSuccess && m.Warnings != nil {
		warnings, class, err := r.fidelityWarnings(ctx, req.Bucket, m)
		if err != nil {
			evidenceErr = evidenceFailure("fidelity warnings record could not be read", err)
		}
		// Committed consolidation referenced this record, so a missing one is lost.
		if class == "invalid_manifest" || class == "missing_outcome" {
			s.lostEvidence(ctx, req.RunID, "fidelity_warnings", "", class)
		}
		if class != "success" {
			s.add("Fidelity warnings record", class)
		} else {
			writeWarnings(&s.Builder, run, req.RunID, warnings)
		}
	}
	return normSuccess, evidenceErr
}

// conclude sets the Check's status, conclusion and title for an execution that is terminal or whose
// publication succeeded while still running, and appends any timeout, stop or release notice.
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
		s.WriteString("\nThe workflow timed out. Ask the operator to check the logs for this run.\n")
	}
	if execution.Status == types.ExecutionStatusAborted {
		check.Conclusion = "cancelled"
		s.WriteString("\nThe workflow was stopped.\n")
	}
}

// ensureTerminalCheck guarantees the original Check exists on GitHub before
// OfferResume runs so a first-time terminal Check is never stranded without
// Resume, while avoiding patching/clobbering an already-existing Check.
func (r Reporter) ensureTerminalCheck(ctx context.Context, req cloudstage.PrepareRequest, check Check, s *checkSummary) (int64, string, error) {
	github, err := r.mintCheckClient(ctx, req.Repository)
	if err != nil {
		return 0, check.Head, err
	}
	if check.Head == "" {
		check.Head, err = github.Head(ctx, req.Repository, req.PullNumber)
		if err != nil {
			return 0, "", err
		}
	}
	existing, err := github.FindCheck(ctx, req.Repository, check.Head, check.RunID)
	if err != nil {
		return 0, check.Head, err
	}
	if existing != nil {
		return existing.ID, check.Head, nil
	}
	var summary checkSummary
	summary.blocked = s.blocked
	summary.WriteString(s.String())
	if r.ManagementURL != "" {
		summary.writeReconnectLinks(r.ManagementURL)
	}
	summary.WriteString(checkFooter)
	provisional := check
	provisional.Actions = nil
	provisional.Output.Summary = summary.String()
	created, err := github.Upsert(ctx, req.Repository, provisional, 0)
	if err != nil {
		return 0, check.Head, err
	}
	return created.ID, check.Head, nil
}

type resumeCopy struct {
	description  string
	instructions string
}

// offerResume offers Resume review when eligible and returns any eligibility failure.
func (r Reporter) offerResume(ctx context.Context, s *checkSummary, check *Check, req cloudstage.PrepareRequest, arn string) error {
	return r.offerResumeWithCopy(ctx, s, check, req, arn, resumeCopy{
		description:  "Retry once provider usage is available",
		instructions: resumeInstructions,
	})
}

func (r Reporter) offerResumeWithCopy(ctx context.Context, s *checkSummary, check *Check, req cloudstage.PrepareRequest, arn string, copyText resumeCopy) error {
	var evidenceErr error
	eligible, err := r.OfferResume(ctx, req, arn)
	if errors.Is(err, stage.ErrSnapshotUnavailable) {
		fmt.Fprintf(s, "\n%s\n", stage.ErrSnapshotUnavailable)
		return nil
	}
	if err != nil {
		evidenceErr = evidenceFailure("recovery eligibility could not be established", err)
		slog.WarnContext(ctx, "review_resume_unavailable", "run_id", req.RunID, "execution_arn", arn, "detail", reviewer.FailureMessage(err), "error_type", fmt.Sprintf("%T", err))
		fmt.Fprintf(s, "\nResume unavailable: %s\n", findings.LiteralMarkdown(reviewer.FailureMessage(err)))
		if !eligible {
			check.PreserveActions = true
		}
	}
	if eligible {
		check.Actions = []Action{{Label: "Resume review", Description: copyText.description, Identifier: ResumeAction}}
		s.WriteString("\n" + copyText.instructions + "\n")
	}
	return evidenceErr
}

func (r Reporter) reportPreAgentNoChanges(ctx context.Context, req cloudstage.PrepareRequest, generation int64, head string, knownCheckID int64, previousExecutionARN string, result *Result) error {
	check := Check{
		Name:       CheckName,
		RunID:      CheckExternalID(req.RunID, generation),
		Head:       head,
		Status:     "completed",
		Conclusion: "skipped",
		DetailsURL: pullRequestURL(req.Repository, req.PullNumber),
		Output: Output{
			Title:   "Not reviewed — no changes",
			Summary: fmt.Sprintf("No review was started because PR #%d has no code changes to review.\n\nRun `%s` · PR #%d\n", req.PullNumber, req.RunID, req.PullNumber),
		},
	}
	*result = Result{RunID: req.RunID, Status: check.Status, Conclusion: check.Conclusion}
	return r.publishCheck(ctx, req, check, knownCheckID, generation, false, previousExecutionARN, result)
}

func (r Reporter) reportLicenseBlocked(ctx context.Context, arn string, execution *sfn.DescribeExecutionOutput, req cloudstage.PrepareRequest, admission *cloudstage.AdmissionHandoff, snapshot stage.LoadedRun, knownCheckID, generation int64, previousExecutionARN string, result *Result) error {
	raw, err := r.readRunArtifact(ctx, req.RunID, cloudstage.LicenseBlockPath(generation))
	if err != nil {
		return err
	}
	if raw == nil {
		return evidenceFailure("licensing block record is missing", stage.ErrMissing)
	}
	block, err := cloudstage.DecodeLicenseBlock(raw, req.RunID, generation)
	if err != nil {
		return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "licensing block record is invalid", Cause: err}
	}
	if snapshot.Raw == nil {
		return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: stage.ErrPreparationMissing.Error(), Cause: stage.ErrPreparationMissing}
	}
	run, runRaw, head, err := r.reviewSnapshot(req, admission, snapshot)
	if err != nil {
		return err
	}
	check := Check{
		Name:       CheckName,
		RunID:      CheckExternalID(req.RunID, generation),
		Head:       head,
		Status:     "completed",
		Conclusion: "action_required",
		DetailsURL: pullRequestURL(req.Repository, req.PullNumber),
		Output:     Output{Title: "Review paused — licensing action required"},
	}
	if execution.StartDate != nil {
		check.StartedAt = execution.StartDate.UTC().Format(time.RFC3339)
	}
	s := &checkSummary{ended: true}
	s.writeHeader(req, run, runRaw != nil, check.StartedAt, check.Head)
	writeLicenseBlockSummary(s, block, r.ManagementURL)
	var evidenceErr error
	if r.OfferResume != nil {
		if req.Recovery == nil && knownCheckID == 0 && r.GitHub != nil {
			var checkErr error
			knownCheckID, check.Head, checkErr = r.ensureTerminalCheck(ctx, req, check, s)
			if checkErr != nil {
				return checkErr
			}
		}
		evidenceErr = joinFailures(evidenceErr, r.offerResumeWithCopy(WithKnownCheckID(ctx, knownCheckID), s, &check, req, arn, resumeCopy{
			description:  licenseResumeDescription,
			instructions: licenseResumeInstructions,
		}))
	}
	s.WriteString(checkFooter)
	check.Output.Summary = s.String()
	*result = Result{RunID: req.RunID, Status: check.Status, Conclusion: check.Conclusion}
	return joinFailures(r.publishCheck(ctx, req, check, knownCheckID, generation, runRaw != nil, previousExecutionARN, result), evidenceErr)
}

// checkFooter ends every review Check summary.
const checkFooter = "\nThis Check shows whether the review ran, not whether the code should merge. Repository rules control merging. If something failed, give the run ID above to the operator, who can find the details in MAR's saved history and AWS logs.\n"

func writeLicenseBlockSummary(s *checkSummary, block cloudstage.LicenseBlock, managementURL string) {
	workspaceURL := strings.TrimSuffix(managementURL, "/")
	accountURL := licensing.Origin + "/account"
	switch block.Reason {
	case "never_connected":
		s.WriteString("**Licensing required:** This installation is not connected to a MAR account yet.\n")
		if workspaceURL != "" {
			fmt.Fprintf(s, "\n[Connect this installation in your MAR workspace](%s/license), then choose **Resume review**.\n", workspaceURL)
		} else {
			s.WriteString("\nConnect this installation in your MAR workspace, then choose **Resume review**.\n")
		}
	case "disconnected":
		switch block.ErrorCode {
		case "installation_scope_required":
			s.WriteString("**Licensing reconnection required:** This installation's connection to its MAR account is out of date and must be renewed.\n")
		case "invalid_installation_key", "invalid_credentials":
			s.WriteString("**Licensing reconnection required:** This installation's connection to its MAR account is no longer valid.\n")
		case "different_account":
			s.WriteString("**Licensing reconnection required:** This installation is connected to a different MAR account than before.\n")
		default:
			s.WriteString("**Installation disconnected:** This installation was disconnected from its MAR account.\n")
		}
		if workspaceURL != "" {
			fmt.Fprintf(s, "\n[Reconnect in your MAR workspace](%s/license) using the same MAR account, then choose **Resume review**.\n", workspaceURL)
		} else {
			s.WriteString("\nReconnect in your MAR workspace using the same MAR account, then choose **Resume review**.\n")
		}
	case "use_required":
		s.WriteString("**Installation use required:** Choose commercial or non-commercial use for this installation before reviews can run.\n")
		fmt.Fprintf(s, "\n[Select installation use in your MAR account](%s)", accountURL)
		if workspaceURL != "" {
			fmt.Fprintf(s, " or check connection status in [your MAR workspace](%s/license)", workspaceURL)
		}
		s.WriteString(", then choose **Resume review**.\n")
	case "trial_expired":
		if block.TrialEndsAt != "" {
			fmt.Fprintf(s, "**Commercial trial ended:** Your 14-day MAR commercial trial ended on `%s`.\n", block.TrialEndsAt)
		} else {
			s.WriteString("**Commercial trial ended:** Your 14-day MAR commercial trial has ended.\n")
		}
		fmt.Fprintf(s, "\n[Purchase a subscription and assign seats in your MAR account](%s), then choose **Resume review**.\n", accountURL)
	case "payment_paused":
		if block.RecoveryEndsAt != "" {
			fmt.Fprintf(s, "**Subscription payment paused:** The payment recovery period ended on `%s`.\n", block.RecoveryEndsAt)
		} else {
			s.WriteString("**Subscription payment paused:** Subscription billing is currently paused.\n")
		}
		fmt.Fprintf(s, "\n[Update billing in your MAR account](%s), then choose **Resume review**.\n", accountURL)
	case "subscription_expired":
		if block.PaidThrough != "" {
			fmt.Fprintf(s, "**Subscription expired:** Your MAR subscription expired on `%s`.\n", block.PaidThrough)
		} else {
			s.WriteString("**Subscription expired:** Your MAR subscription has expired.\n")
		}
		fmt.Fprintf(s, "\n[Renew your subscription in your MAR account](%s), then choose **Resume review**.\n", accountURL)
	case "author_not_licensed":
		if block.AuthorLogin != "" && block.AuthorID > 0 {
			fmt.Fprintf(s, "**Unlicensed PR author:** PR author `%s` (GitHub ID `%d`) is not assigned a licensed seat.\n", findings.LiteralMarkdown(block.AuthorLogin), block.AuthorID)
		} else if block.AuthorID > 0 {
			fmt.Fprintf(s, "**Unlicensed PR author:** PR author GitHub ID `%d` is not assigned a licensed seat.\n", block.AuthorID)
		} else {
			s.WriteString("**Unlicensed PR author:** The pull request author is not assigned a licensed seat.\n")
		}
		fmt.Fprintf(s, "\n[Assign a seat in your MAR account](%s), then choose **Resume review**.\n", accountURL)
	case "author_unavailable":
		s.WriteString("**PR author unavailable:** GitHub did not say who opened this pull request, so MAR could not check their license.\n")
		fmt.Fprintf(s, "\nCheck the pull request and [MAR account](%s), then choose **Resume review**.\n", accountURL)
	default:
		s.WriteString("**Licensing service unavailable:** MAR could not check the license for this installation.\n")
		if workspaceURL != "" {
			fmt.Fprintf(s, "\nCheck [your MAR workspace](%s/license) and [MAR account](%s), then choose **Resume review**.\n", workspaceURL, accountURL)
		} else {
			fmt.Fprintf(s, "\nCheck your [MAR account](%s), then choose **Resume review**.\n", accountURL)
		}
	}
}

func (r Reporter) appendLicenseWarning(ctx context.Context, runID string, generation int64, s *checkSummary) error {
	if r.Read == nil {
		return nil
	}
	raw, err := r.readRunArtifact(ctx, runID, cloudstage.LicenseStatusPath)
	if err != nil || raw == nil {
		return err
	}
	status, err := cloudstage.DecodeLicenseStatus(raw, runID)
	if err != nil {
		return &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "report", Message: "licensing status record is invalid", Cause: err}
	}
	if status.Status != "payment_recovery" || status.Generation != generation {
		return nil
	}
	if status.RecoveryEndsAt != "" {
		fmt.Fprintf(s, "> **Payment warning:** Your MAR subscription is in payment recovery until `%s`. Update billing at %s/account to avoid paused reviews.\n\n", status.RecoveryEndsAt, licensing.Origin)
	} else {
		fmt.Fprintf(s, "> **Payment warning:** Your MAR subscription is in payment recovery. Update billing at %s/account to avoid paused reviews.\n\n", licensing.Origin)
	}
	return nil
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
			check.Output.Summary = "**The PR has new commits. This recovery reviews the original commit, not the latest one.**\n\n" + check.Output.Summary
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
		if checkErr != nil && reactionErr != nil {
			slog.WarnContext(ctx, "review_trigger_reaction_failed", "operation", "github_trigger_reaction", logctx.CauseOf(reactionErr).Attr())
		}
	}
	if checkErr != nil {
		return checkErr
	}
	return reactionErr
}

const limitTitle = "Not reviewed — automatic review limit reached"

// reportLimit makes a cap visible and reuses the skipped Check for the same head.
func (r Reporter) reportLimit(ctx context.Context, req cloudstage.PrepareRequest, head string, checkpoint *reviewprogress.Checkpoint, result *Result) error {
	// Statements describe this automatic trigger's admission-time snapshot;
	// a later manual review of the same commit is reported by its own Check.
	var summary strings.Builder
	fmt.Fprintf(&summary, "**Not reviewed by this automatic trigger.** When commit `%s` was evaluated, the automatic review limit for PR #%d had been reached, so no reviewer ran and no allowance was used.\n\n", head, req.PullNumber)
	if checkpoint == nil {
		summary.WriteString("At that time no reviewer had succeeded on this pull request, so there was no shared review checkpoint.\n\n")
	} else {
		fmt.Fprintf(&summary, "Shared review checkpoint at that time: `%s`. This trigger reviewed no changes after it; a review still running then, or a later manual review, may cover them. %s\n\n", checkpoint.Head, prepare.SharedCheckpointNote)
	}
	fmt.Fprintf(&summary, "To review newer changes, the MAR owner or a management administrator can choose **Run review** on this Check, re-request this Check through GitHub's Checks API, or start a manual review of PR #%d in the MAR workspace; each reviews the pull request's latest commit. Raising the automatic follow-up limit in review settings and pushing a new commit also works; raising the limit does not review commits already skipped.\n\n", req.PullNumber)
	fmt.Fprintf(&summary, "Run `%s` · PR #%d\n\nThis Check records a skipped automatic review. It does not certify review coverage or whether the code should merge.\n", req.RunID, req.PullNumber)
	check := Check{Name: CheckName, RunID: CheckExternalID(req.RunID, 0), Head: head, Status: "completed", Conclusion: "skipped",
		DetailsURL: pullRequestURL(req.Repository, req.PullNumber),
		Actions:    []Action{{Label: "Run review", Description: runReviewDescription, Identifier: RunReviewAction}},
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
	case errors.Is(err, stage.ErrMissing) || artifacts.IsNotFound(err) || errors.Is(err, artifacts.ErrIntegrity) || errors.Is(err, artifacts.ErrSizeLimit):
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
// or join failure. It is nil for a nil err.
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

// normalizeSuffix keys an instance's Normalize state separately from its Review state.
const normalizeSuffix = "/normalize"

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
		case ok && name == "Normalize":
			return p.ReviewerKey() + normalizeSuffix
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
	// Executions of earlier releases retain this preparation state.
	if strings.HasSuffix(name, "PrepareCapacityFallback") {
		return "Prepare"
	}
	// These suffixes are the deployed state names retained in execution history.
	for _, stage := range []struct{ state, step string }{
		{"Prepare", "Prepare"},
		{"Extract", "Normalize"},
		{"Normalize", "Consolidate"},
		{"Finalize", "Publish"},
	} {
		for _, suffix := range []string{"", "Retry2", "Retry3", "RetryWait1", "RetryWait2"} {
			if strings.HasSuffix(name, stage.state+suffix) {
				return stage.step
			}
		}
	}
	if strings.HasSuffix(name, "Admission") {
		return "Admission"
	}
	for _, provider := range []string{"Codex", "Claude", "Grok", "Antigravity", "Muse"} {
		for _, suffix := range []string{"Review1", "Review2", "Review3"} {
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
		// A task that could not end itself in time is a state timeout instead.
		failed, timedOut := event.TaskFailedEventDetails, event.TaskTimedOutEventDetails
		ended := failed != nil && aws.ToString(failed.ResourceType) == "ecs" && aws.ToString(failed.Error) == "States.TaskFailed" ||
			timedOut != nil && aws.ToString(timedOut.ResourceType) == "ecs"
		if started != nil && ended && event.Timestamp != nil && !event.Timestamp.Before(started.Add(time.Hour)) {
			return true
		}
	}
	return false
}
