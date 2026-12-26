package recovery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type Executions interface {
	reviewstatus.Executions
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

// Controller is called only by the serialized reporting Lambda. Claims are
// conditional too, so process retries or other callers cannot fork lineage.
type Controller struct {
	Store                    artifacts.Store
	Progress                 reviewprogress.RecoveryStore
	SFN                      Executions
	Tasks                    Tasks
	Cluster, Machine, Bucket string
	CanaryMachine            string
	AppID, InstallationID    int64
	Authorize                func(context.Context, int64) (bool, error)
	GitHub                   func(context.Context, string) (reviewstatus.GitHub, error)
	Deployment               func(context.Context) (deployment.Snapshot, error)
	// StartManualReview durably accepts a waiting manual review request.
	StartManualReview func(context.Context, lifecycle.Intent) error
}

func (c Controller) Offer(ctx context.Context, req cloudstage.PrepareRequest, arn string) (bool, error) {
	if req.StoredInput == nil {
		return false, nil
	}
	// Non-success is not resumable and must not fail a later terminal report.
	described, err := c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	if err != nil {
		return false, artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", arn, err)
	}
	if described.Status != st.ExecutionStatusSucceeded {
		return false, nil
	}
	evidence, err := Inspect(ctx, c.Store, req)
	if err != nil {
		if ineligible(err) {
			return false, nil
		}
		return false, err
	}
	if err := Stopped(ctx, c.SFN, c.Tasks, c.Cluster, arn, req.RunID, StopEvidence{Store: c.Store, Bucket: c.Bucket, AllowNoECS: evidence.LicenseBlocked != nil}); err != nil {
		return false, err
	}
	root, err := c.Progress.Recovery(ctx, req.RunID)
	if err != nil {
		return false, err
	}
	if root.RunID == "" {
		if req.Recovery != nil {
			return false, failure.New("recovery root record is missing")
		}
		run, e := stageRun(ctx, c.Store, c.Bucket, req.RunID)
		if e != nil {
			return false, e
		}
		gh, e := c.GitHub(ctx, req.Repository)
		if e != nil {
			return false, e
		}
		var check *reviewstatus.CheckIdentity
		if checkID := reviewstatus.KnownCheckID(ctx); checkID > 0 {
			read, e := gh.ReadCheck(ctx, req.Repository, checkID)
			if e != nil {
				return false, e
			}
			if read.ID != checkID || read.App.ID != c.AppID || read.RunID != reviewstatus.CheckExternalID(req.RunID, 0) || read.Head != run.HeadCommit {
				return false, failure.New("recorded Check differs from this run")
			}
			check = &read
		} else {
			check, e = gh.FindCheck(ctx, req.Repository, run.HeadCommit, req.RunID)
			if e != nil {
				return false, e
			}
		}
		if check == nil {
			// This report creates the Check after Offer returns when called without
			// KnownCheckID. The error makes a direct caller retry.
			return false, failure.New("original Check identity has not been recorded yet")
		}
		root = reviewprogress.Recovery{CheckID: check.ID, RunID: req.RunID, OriginalExecution: arn, Execution: arn, Input: manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: req.StoredInput.SizeBytes, SHA256: req.StoredInput.SHA256}}
		if err := c.Progress.RegisterRecovery(ctx, root); err != nil {
			return false, err
		}
	}
	if root.Execution != arn {
		return false, nil
	}
	return true, nil
}

// After the workflow finishes, missing results will never appear. A missing
// bucket is a storage failure and says nothing about the results.
func ineligible(err error) bool {
	if api, ok := errors.AsType[smithy.APIError](err); ok && api.ErrorCode() == "NoSuchBucket" {
		return false
	}
	return errors.Is(err, ErrIneligible) || errors.Is(err, stage.ErrMissing) || artifacts.IsNotFound(err)
}

func unresumable(status st.ExecutionStatus, inspected error) bool {
	switch status {
	case st.ExecutionStatusFailed, st.ExecutionStatusTimedOut, st.ExecutionStatusAborted:
		return true
	case st.ExecutionStatusSucceeded:
		return ineligible(inspected) || errors.Is(inspected, stage.ErrSnapshotUnavailable)
	default:
		return false
	}
}

func (c Controller) Handle(ctx context.Context, a reviewstatus.CheckActionRequest) (string, error) {
	if !c.validAction(a) {
		return "", failure.New("invalid resume action identity")
	}
	allowed, err := c.Authorize(ctx, a.SenderID)
	if err != nil {
		return "", err
	}
	if !allowed {
		return "", nil
	}
	root, err := c.Progress.Recovery(ctx, a.RunID)
	if err != nil {
		return "", err
	}
	if root.RunID == "" {
		return "", c.withoutRoot(ctx, a)
	}
	if a.Identifier == reviewstatus.RunReviewAction {
		return "", failure.New("Run review does not apply to a recoverable review")
	}
	r, err := c.verify(ctx, a, root)
	if err != nil {
		return "", err
	}
	return r.handle(ctx)
}

func (c Controller) validAction(a reviewstatus.CheckActionRequest) bool {
	return a.InstallationID == c.InstallationID && a.AppID == c.AppID &&
		a.SenderID > 0 && a.CheckID > 0 && a.Generation >= 0 &&
		artifacts.ValidID(a.RunID) && artifacts.ValidSHA256(a.Delivery) &&
		(a.Action == "requested_action" || a.Action == "rerequested") &&
		(a.Action != "requested_action" || a.Identifier == reviewstatus.ResumeAction || a.Identifier == reviewstatus.RunReviewAction)
}

func (c Controller) withoutRoot(ctx context.Context, a reviewstatus.CheckActionRequest) error {
	// A capped head's skipped Check never gets a root: nothing ran. Re-run or
	// Run review on it requests a manual review instead.
	admission, err := c.readAdmission(ctx, a.RunID)
	if err != nil {
		return err
	}
	if admission != nil && admission.Admission.Rejection == "review_limit_reached" {
		if a.Action == "requested_action" && a.Identifier == reviewstatus.ResumeAction {
			slog.InfoContext(ctx, "review_resume_ineligible", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "reason", "review_limit_reached")
			return nil
		}
		if a.Generation != 0 || admission.RepositoryID != a.RepositoryID || admission.Admission.Head != a.Head {
			return failure.New("skipped Check event differs from its admission")
		}
		return c.manualReviewFromCheck(ctx, a, true)
	}
	if a.Action == "rerequested" && a.Generation == 0 {
		ended, err := c.endedWithoutRoot(ctx, a.RunID)
		if err != nil {
			return err
		}
		if ended {
			return c.manualReviewFromCheck(ctx, a, false)
		}
	}
	// Leave the delivery unspent so a retry can resume once Offer registers the root.
	slog.InfoContext(ctx, "review_resume_stale_check", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "reason", "no_recovery_root")
	return failure.New("recovery root is not registered yet")
}

// Only a terminal execution on the live workflow can start a fresh review.
// A succeeded workflow may still have recoverable usage or licensing failures.
func (c Controller) endedWithoutRoot(ctx context.Context, run string) (bool, error) {
	// Every original execution is named by its run ID.
	arn := executionARN(c.Machine, run)
	ex, err := c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	if _, absent := errors.AsType[*st.ExecutionDoesNotExist](err); absent {
		return false, nil
	}
	if err != nil {
		return false, artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", arn, err)
	}
	var inspected error
	if ex.Status == st.ExecutionStatusSucceeded {
		req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(ex.Input)))
		if err != nil {
			return false, err
		}
		if req.RunID != run || req.Bucket != c.Bucket {
			return false, failure.New("original execution input differs from this run")
		}
		_, inspected = Inspect(ctx, c.Store, req)
	}
	if unresumable(ex.Status, inspected) {
		return true, nil
	}
	return false, inspected
}

// Verify the PR and Check independently of the webhook before spending the request.
func (c Controller) manualReviewFromCheck(ctx context.Context, a reviewstatus.CheckActionRequest, skipped bool) error {
	key, err := artifacts.RunKey(a.RunID, cloudstage.StoredInputPath)
	if err != nil {
		return err
	}
	var raw bytes.Buffer
	if _, _, err := c.Store.GetExact(ctx, c.Bucket, key, &raw, artifacts.MaxManifestBytes); err != nil {
		return err
	}
	input, err := cloudstage.DecodeExecutionInput(raw.Bytes())
	if err != nil {
		return err
	}
	if input.RunID != a.RunID || input.Bucket != c.Bucket || input.Repository != a.Repository || input.PullNumber < 1 ||
		!skipped && (input.Settings == nil || input.Settings.RepositoryID != a.RepositoryID) {
		return failure.New("Check event differs from its canonical review request")
	}
	gh, err := c.GitHub(ctx, input.Repository)
	if err != nil {
		return err
	}
	check, err := gh.ReadCheck(ctx, input.Repository, a.CheckID)
	if err != nil {
		return err
	}
	if check.ID != a.CheckID || check.App.ID != c.AppID || check.Head != a.Head || check.RunID != reviewstatus.CheckExternalID(a.RunID, a.Generation) {
		return failure.New("GitHub Check differs from its event")
	}
	if skipped {
		if !reviewstatus.ReviewLimitCheck(check, a.RunID) {
			return failure.New("GitHub Check differs from canonical skipped review")
		}
		return c.requestManualReview(ctx, a, input.PullNumber, check)
	}
	if !reviewstatus.FailedCheck(check, a.RunID, a.Generation) {
		slog.InfoContext(ctx, "review_rerun_ignored", "run_id", a.RunID, "check_id", a.CheckID, "reason", "check_not_failed")
		return nil
	}
	// The workflow can fail after GitHub accepted its review.
	published, err := gh.Published(ctx, input.Repository, input.PullNumber, publish.MarkerLine(a.RunID), check.Head, check.App.Slug+"[bot]")
	if err != nil {
		return err
	}
	if published {
		slog.InfoContext(ctx, "review_rerun_ignored", "run_id", a.RunID, "check_id", a.CheckID, "reason", "already_published")
		return nil
	}
	return c.requestManualReview(ctx, a, input.PullNumber, check)
}

// Key the permanent receipt by the verified Check, across clicks and senders.
func (c Controller) requestManualReview(ctx context.Context, a reviewstatus.CheckActionRequest, pull int, check reviewstatus.CheckIdentity) error {
	if c.StartManualReview == nil {
		return failure.New("manual review submission is unavailable")
	}
	var delivery string
	if check.Conclusion == "skipped" {
		delivery = reviewstatus.SkippedCheckDelivery(a.RunID)
	} else {
		_, delivery = artifacts.HashBytes([]byte("rerun-check-review:" + check.RunID))
	}
	err := c.StartManualReview(ctx, lifecycle.Intent{RepositoryID: a.RepositoryID, Repository: a.Repository, Pull: pull, SenderID: a.SenderID, InstallationID: a.InstallationID, Delivery: delivery, Kind: "manual"})
	if errors.Is(err, lifecycle.ErrDeliveryConflict) {
		// Another administrator already spent this Check's one request.
		slog.InfoContext(ctx, "review_check_manual_reused", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "conclusion", check.Conclusion)
		return nil
	}
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "review_check_manual_requested", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "pull_number", pull, "action", a.Action, "conclusion", check.Conclusion)
	return nil
}

// resume holds one verified delivery for an existing recovery root.
type resume struct {
	c       Controller
	a       reviewstatus.CheckActionRequest
	root    reviewprogress.Recovery
	machine string
	req     cloudstage.PrepareRequest
	raw     []byte
	run     stage.LoadedRun
	gh      reviewstatus.GitHub
	check   reviewstatus.CheckIdentity
}

func (c Controller) verify(ctx context.Context, a reviewstatus.CheckActionRequest, root reviewprogress.Recovery) (*resume, error) {
	if !strings.Contains(root.OriginalExecution, ":execution:") {
		return nil, failure.New("original workflow identity is invalid")
	}
	// Recovery stays on the original live or canary workflow.
	machine := strings.Replace(root.OriginalExecution[:strings.LastIndex(root.OriginalExecution, ":")], ":execution:", ":stateMachine:", 1)
	if machine != c.Machine && machine != c.CanaryMachine {
		return nil, failure.New("original execution is not on the configured recovery workflow")
	}
	req, raw, err := c.input(ctx, root)
	if err != nil {
		return nil, err
	}
	run, err := stage.LoadRunManifest(ctx, c.Store, c.Bucket, a.RunID)
	if err != nil {
		return nil, err
	}
	if a.Generation > root.Generation || (a.Generation == 0 && a.CheckID != root.CheckID) || (a.Generation > 0 && a.Generation == root.Generation && a.CheckID != root.LatestCheckID) {
		return nil, failure.New("requested Check does not match root Check record")
	}
	if a.Repository != req.Repository || a.RepositoryID != run.Manifest.Repository.ID || a.Head != run.Manifest.HeadCommit {
		return nil, failure.New("resume event differs from canonical run")
	}
	gh, err := c.GitHub(ctx, req.Repository)
	if err != nil {
		return nil, err
	}
	check, err := gh.ReadCheck(ctx, req.Repository, a.CheckID)
	if err != nil {
		return nil, err
	}
	if check.ID != a.CheckID || check.App.ID != c.AppID || check.RunID != reviewstatus.CheckExternalID(a.RunID, a.Generation) || check.Head != run.Manifest.HeadCommit || check.Name != reviewstatus.CheckName {
		return nil, failure.New("GitHub Check differs from canonical run")
	}
	return &resume{c: c, a: a, root: root, machine: machine, req: req, raw: raw, run: run, gh: gh, check: check}, nil
}

func (r *resume) handle(ctx context.Context) (string, error) {
	seen, err := r.c.Progress.RecoveryDelivery(ctx, r.a.RunID, r.a.Delivery)
	if err != nil {
		return "", err
	}
	// Until its successor Check is recorded, the predecessor can finish or
	// join that already-claimed attempt. It can never allocate another generation.
	if r.a.Generation < r.root.Generation && !(r.a.Generation == r.root.Generation-1 && r.root.LatestCheckID == 0) {
		if err := r.remember(ctx); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "review_resume_stale_check", "run_id", r.a.RunID, "check_id", r.a.CheckID, "generation", r.a.Generation, "latest_generation", r.root.Generation)
		return "", nil
	}
	published, err := r.gh.Published(ctx, r.req.Repository, r.req.PullNumber, publish.MarkerLine(r.a.RunID), r.check.Head, r.check.App.Slug+"[bot]")
	if err != nil {
		return "", err
	}
	if published {
		return r.root.Execution, nil
	}
	ex, describeErr := r.c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(r.root.Execution)})
	var absent *st.ExecutionDoesNotExist
	missing := errors.As(describeErr, &absent)
	if describeErr != nil && !missing {
		return "", artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", r.root.Execution, describeErr)
	}
	if !missing && ex.Status == st.ExecutionStatusRunning {
		if err := r.remember(ctx); err != nil {
			return "", err
		}
		return r.root.Execution, nil
	}
	expired, err := r.c.Progress.RecoveryDelivery(ctx, r.a.RunID, r.expiryDelivery())
	if err != nil || expired {
		return "", err
	}
	if missing {
		if err := r.run.CheckSnapshotAvailable(ctx, r.c.Store, r.c.Bucket); err != nil {
			if errors.Is(err, stage.ErrSnapshotUnavailable) {
				return r.snapshotUnavailable(ctx)
			}
			return "", err
		}
		if r.root.Generation > 0 && r.root.LatestCheckID == 0 {
			return r.relaunch(ctx)
		}
		return "", artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", r.root.Execution, describeErr)
	}
	if seen || r.a.Generation < r.root.Generation {
		return r.root.Execution, nil
	}
	return r.launchNext(ctx, ex.Status)
}

func (r *resume) remember(ctx context.Context) error {
	return r.c.Progress.RememberRecoveryDelivery(ctx, r.root, r.a.Delivery)
}

// Expiry gets a separate receipt because a claim may already have consumed the
// original delivery before there was any confirmation of snapshot expiry.
func (r *resume) expiryDelivery() string {
	sum := sha256.Sum256([]byte("snapshot-unavailable:" + r.a.Delivery))
	return hex.EncodeToString(sum[:])
}

// Only a live attempt's failed Check can request a fresh review. The stored
// request and GitHub Check were verified before handling this delivery.
func (r *resume) rerunOfLiveFailure() bool {
	return r.machine == r.c.Machine && r.a.Action == "rerequested" && reviewstatus.FailedCheck(r.check, r.a.RunID, r.a.Generation)
}

func (r *resume) snapshotUnavailable(ctx context.Context) (string, error) {
	if r.rerunOfLiveFailure() {
		return "", r.c.requestManualReview(ctx, r.a, r.req.PullNumber, r.check)
	}
	if err := r.gh.MarkSnapshotUnavailable(ctx, r.req.Repository, r.check); err != nil {
		return "", err
	}
	return "", r.c.Progress.RememberRecoveryDelivery(ctx, r.root, r.expiryDelivery())
}

func (r *resume) relaunch(ctx context.Context) (string, error) {
	if err := r.remember(ctx); err != nil {
		return "", err
	}
	// The claim may have succeeded before launch response was lost. Never
	// allocate another generation; start this exact immutable input again.
	if err := r.c.predecessorStopped(ctx, r.machine, r.req, r.root); err != nil {
		return "", err
	}
	return r.c.authorizedStart(ctx, r.a.SenderID, r.machine, r.root, r.raw)
}

func (r *resume) launchNext(ctx context.Context, status st.ExecutionStatus) (string, error) {
	evidence, err := Inspect(ctx, r.c.Store, r.req)
	if r.rerunOfLiveFailure() && unresumable(status, err) {
		return "", r.c.requestManualReview(ctx, r.a, r.req.PullNumber, r.check)
	}
	if err != nil {
		if errors.Is(err, stage.ErrSnapshotUnavailable) {
			return r.snapshotUnavailable(ctx)
		}
		if ineligible(err) {
			if e := r.remember(ctx); e != nil {
				return "", e
			}
			slog.InfoContext(ctx, "review_resume_ineligible", "run_id", r.a.RunID, "check_id", r.a.CheckID, "generation", r.a.Generation, "reason", reviewer.FailureMessage(err))
			return "", nil
		}
		return "", err
	}
	if err := Stopped(ctx, r.c.SFN, r.c.Tasks, r.c.Cluster, r.root.Execution, r.a.RunID, StopEvidence{Store: r.c.Store, Bucket: r.c.Bucket, AllowNoECS: evidence.LicenseBlocked != nil}); err != nil {
		return "", err
	}
	generation := r.root.Generation + 1
	req, err := r.nextRequest(ctx, r.req, evidence, generation)
	if err != nil {
		return "", err
	}
	input, err := r.writeInput(ctx, req, generation)
	if err != nil {
		return "", err
	}
	next := reviewprogress.Recovery{CheckID: r.root.CheckID, RunID: r.a.RunID, Generation: generation, OriginalExecution: r.root.OriginalExecution, Execution: resumeExecution(r.machine, r.a.RunID, generation), Input: input}
	logctx.Phase(logctx.With(logctx.ReviewExecution(ctx, next.Execution), "delivery_sha256", logctx.Token(r.a.Delivery)), "claim_recovery")
	claimed, err := r.c.Progress.ClaimRecovery(ctx, next, r.a.Delivery)
	if err != nil {
		return "", err
	}
	if !claimed {
		winner, e := r.c.Progress.Recovery(ctx, r.a.RunID)
		if e != nil {
			return "", e
		}
		if winner.Generation < next.Generation {
			return "", failure.New("recovery claim conflict has no winning generation")
		}
		if e := r.c.Progress.RememberRecoveryDelivery(ctx, winner, r.a.Delivery); e != nil {
			return "", e
		}
		return r.c.Handle(ctx, r.a)
	}
	_, raw, err := r.c.input(ctx, next)
	if err != nil {
		return "", err
	}
	return r.c.authorizedStart(ctx, r.a.SenderID, r.machine, next, raw)
}

func (r *resume) nextRequest(ctx context.Context, req cloudstage.PrepareRequest, evidence Evidence, generation int64) (cloudstage.PrepareRequest, error) {
	// Every new generation uses the deployed release with the original settings.
	if err := cloudstage.HydrateExecution(ctx, r.c.Store, &req); err != nil {
		return cloudstage.PrepareRequest{}, err
	}
	original := manifests.FixedObjectIdentity{SizeBytes: r.root.Input.SizeBytes, SHA256: r.root.Input.SHA256}
	if req.Recovery != nil {
		original = req.Recovery.OriginalInput
	}
	req.Recovery = &cloudstage.RecoveryReference{RequestedBy: r.a.SenderID, Generation: generation, OriginalInput: original, PreviousInput: r.root.Input}
	req.StoredInputPath = cloudstage.RecoveryInputPath(generation)
	req.ConsolidationAttemptID = attemptID(r.a.RunID, generation, "normalization")
	for i := range req.Providers {
		p := &req.Providers[i]
		if evidence.LicenseBlocked != nil {
			p.ReuseNative = len(evidence.ReuseNative) == len(req.Providers) && evidence.ReuseNative[i]
		} else {
			p.ReuseNative = evidence.Providers[i].Manifest.Outcome == "success"
		}
		if !p.ReuseNative {
			p.ProviderAttemptID = attemptID(r.a.RunID, generation, p.ReviewerKey())
		}
	}
	snap, err := r.c.Deployment(ctx)
	if err != nil {
		return cloudstage.PrepareRequest{}, err
	}
	req.Deployment, err = deployment.Retain(ctx, r.c.Store, r.c.Bucket, snap)
	if err != nil {
		return cloudstage.PrepareRequest{}, err
	}
	return req, nil
}

func (r *resume) writeInput(ctx context.Context, req cloudstage.PrepareRequest, generation int64) (manifests.ObjectIdentity, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return manifests.ObjectIdentity{}, err
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return manifests.ObjectIdentity{}, failure.New("recovery input exceeds immutable manifest limit")
	}
	key, _ := artifacts.RunKey(r.a.RunID, req.StoredInputPath)
	err = r.c.Store.PutImmutable(ctx, r.c.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		return r.reuseInput(ctx, key, generation)
	}
	if err != nil {
		return manifests.ObjectIdentity{}, err
	}
	return manifests.ObjectIdentity{Path: req.StoredInputPath, SizeBytes: size, SHA256: sum}, nil
}

func (r *resume) reuseInput(ctx context.Context, key string, generation int64) (manifests.ObjectIdentity, error) {
	// An interrupted pre-claim write pins this generation's deployment too.
	var b bytes.Buffer
	size, sum, err := r.c.Store.GetExact(ctx, r.c.Bucket, key, &b, artifacts.MaxManifestBytes)
	if err != nil {
		return manifests.ObjectIdentity{}, err
	}
	var previous cloudstage.PrepareRequest
	if err := manifests.DecodeJSON(b.Bytes(), &previous); err != nil {
		return manifests.ObjectIdentity{}, err
	}
	if previous.Recovery == nil || previous.Recovery.Generation != generation || previous.Recovery.PreviousInput != r.root.Input || previous.RunID != r.a.RunID || previous.Bucket != r.c.Bucket {
		return manifests.ObjectIdentity{}, failure.New("recovery generation input conflicts")
	}
	return manifests.ObjectIdentity{Path: previous.StoredInputPath, SizeBytes: size, SHA256: sum}, nil
}

func (c Controller) authorizedStart(ctx context.Context, sender int64, machine string, r reviewprogress.Recovery, raw []byte) (string, error) {
	allowed, err := c.Authorize(ctx, sender)
	if err != nil {
		return "", err
	}
	if !allowed {
		return "", nil
	}
	return r.Execution, c.start(ctx, machine, r, raw)
}

func resumeExecution(machine, run string, generation int64) string {
	return executionARN(machine, fmt.Sprintf("resume-%s-%d", run, generation))
}

// readAdmission decodes the run's admission record; nil means none exists.
func (c Controller) readAdmission(ctx context.Context, run string) (*cloudstage.AdmissionHandoff, error) {
	body, err := c.readAdmissionArtifact(ctx, run)
	if err != nil || body == nil {
		return nil, err
	}
	h, err := cloudstage.DecodeAdmissionRecord(body, run)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func (c Controller) readAdmissionArtifact(ctx context.Context, run string) ([]byte, error) {
	key, err := artifacts.RunKey(run, cloudstage.AdmissionPath)
	if err != nil {
		return nil, err
	}
	if found, probed, err := artifacts.ProbeExists(ctx, c.Store, c.Bucket, key); err != nil || probed && !found {
		return nil, err
	}
	var body bytes.Buffer
	if _, _, err := c.Store.GetExact(ctx, c.Bucket, key, &body, artifacts.MaxManifestBytes); err != nil {
		if absent, absentErr := artifacts.Absent(ctx, c.Store, c.Bucket, key, err); absent || absentErr != nil {
			return nil, absentErr
		}
		return nil, err
	}
	return append([]byte{}, body.Bytes()...), nil
}

func attemptID(run string, generation int64, label string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", run, generation, label)))
	return hex.EncodeToString(h[:8])
}
func executionARN(machine, name string) string {
	return strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":" + name
}
func (c Controller) start(ctx context.Context, machine string, r reviewprogress.Recovery, raw []byte) error {
	req, err := cloudstage.DecodeExecutionInput(raw)
	if err != nil {
		return err
	}
	if err := cloudstage.HydrateExecution(ctx, c.Store, &req); err != nil {
		return err
	}
	if req.Deployment == nil {
		return failure.New("recovery deployment snapshot is missing")
	}
	retained, err := deployment.Load(ctx, c.Store, c.Bucket, *req.Deployment)
	if err != nil {
		return err
	}
	current, err := c.Deployment(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(retained, current) {
		return failure.New("release changed after recovery was claimed; old recovery input cannot launch under another deployment; operator investigation required")
	}

	name := r.Execution[strings.LastIndex(r.Execution, ":")+1:]
	logctx.Phase(logctx.ReviewExecution(ctx, r.Execution), "launch_recovery_execution")
	_, err = c.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String(name), Input: aws.String(string(raw))})
	var exists *st.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		ex, e := c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(r.Execution)})
		if e != nil {
			return artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", r.Execution, e)
		}
		if aws.ToString(ex.Input) != string(raw) {
			return failure.New("recovery execution has different immutable input")
		}
		return nil
	}
	if err != nil {
		return artifacts.ServiceFailure(ctx, "StepFunctions", "StartExecution", machine, err)
	}
	return err
}
func (c Controller) input(ctx context.Context, r reviewprogress.Recovery) (cloudstage.PrepareRequest, []byte, error) {
	var req cloudstage.PrepareRequest
	expected := cloudstage.StoredInputPath
	if r.Generation > 0 {
		expected = cloudstage.RecoveryInputPath(r.Generation)
	}
	if r.Input.Path != expected {
		return req, nil, failure.New("recovery input path differs from generation")
	}
	var b bytes.Buffer
	key, err := artifacts.RunKey(r.RunID, r.Input.Path)
	if err != nil {
		return req, nil, err
	}
	if err := c.Store.GetVerified(ctx, c.Bucket, key, &b, r.Input.SizeBytes, r.Input.SHA256); err != nil {
		return req, nil, err
	}
	if err := manifests.DecodeJSON(b.Bytes(), &req); err != nil {
		return req, nil, err
	}
	if req.RunID != r.RunID || req.Bucket != c.Bucket || req.StoredInput != nil {
		return req, nil, failure.New("invalid recovery stored input")
	}
	req.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: r.Input.SizeBytes, SHA256: r.Input.SHA256}
	req.StageAgents = cloudstage.StageAgentsFor(req.Settings)
	req.Settings = nil
	req.Deployment = nil
	if r.Generation > 0 {
		req.StoredInputPath = r.Input.Path
	}
	raw, err := json.Marshal(req)
	return req, raw, err
}
func (c Controller) predecessorStopped(ctx context.Context, machine string, req cloudstage.PrepareRequest, r reviewprogress.Recovery) error {
	if req.Recovery == nil || req.Recovery.Generation != r.Generation {
		return failure.New("missing recovery lineage")
	}
	previous := r.OriginalExecution
	if r.Generation > 1 {
		previous = resumeExecution(machine, r.RunID, r.Generation-1)
	}
	allowNoECS := false
	if blocked, err := loadLicenseBlockEvidence(ctx, c.Store, c.Bucket, r.RunID, r.Generation-1); err != nil {
		return err
	} else if blocked != nil {
		allowNoECS = true
	}
	return Stopped(ctx, c.SFN, c.Tasks, c.Cluster, previous, r.RunID, StopEvidence{Store: c.Store, Bucket: c.Bucket, AllowNoECS: allowNoECS})
}

func stageRun(ctx context.Context, s artifacts.Store, bucket, run string) (prepare.Manifest, error) {
	r, e := stage.LoadRunManifest(ctx, s, bucket, run)
	return r.Manifest, e
}

func (c Controller) Published(ctx context.Context, req cloudstage.PrepareRequest) (bool, error) {
	root, err := c.Progress.Recovery(ctx, req.RunID)
	if err != nil {
		return false, err
	}
	if root.CheckID == 0 {
		return false, nil
	}
	run, err := stageRun(ctx, c.Store, c.Bucket, req.RunID)
	if err != nil {
		return false, err
	}
	gh, err := c.GitHub(ctx, req.Repository)
	if err != nil {
		return false, err
	}
	check, err := gh.ReadCheck(ctx, req.Repository, root.CheckID)
	if err != nil {
		return false, err
	}
	if check.App.ID != c.AppID || check.RunID != req.RunID || check.Head != run.HeadCommit || check.App.Slug == "" {
		return false, failure.New("publication Check identity differs from root run")
	}
	return gh.Published(ctx, req.Repository, req.PullNumber, publish.MarkerLine(req.RunID), run.HeadCommit, check.App.Slug+"[bot]")
}
