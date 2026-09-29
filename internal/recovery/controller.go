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
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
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
	AppID, InstallationID    int64
	Authorize                func(context.Context, int64) (bool, error)
	GitHub                   func(context.Context, string) (reviewstatus.GitHub, error)
	Deployment               func(context.Context) (deployment.Snapshot, error)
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
	if _, err := Inspect(ctx, c.Store, req); err != nil {
		// A missing reviewer record after the workflow has finished will not appear later.
		if errors.Is(err, ErrIneligible) || errors.Is(err, stage.ErrMissing) || artifacts.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if err := Stopped(ctx, c.SFN, c.Tasks, c.Cluster, arn, req.RunID); err != nil {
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
		check, e := gh.FindCheck(ctx, req.Repository, run.HeadCommit, req.RunID)
		if e != nil {
			return false, e
		}
		if check == nil {
			// This report creates the Check after Offer returns. The error makes
			// that invocation retry; the retry finds the Check and can attach
			// Resume. Success here would publish the Check with no action and
			// no further attempt.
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

func (c Controller) Handle(ctx context.Context, a reviewstatus.CheckActionRequest) (string, error) {
	if a.InstallationID != c.InstallationID || a.AppID != c.AppID || a.SenderID <= 0 || a.CheckID <= 0 || a.Generation < 0 || !artifacts.ValidID(a.RunID) || !artifacts.ValidSHA256(a.Delivery) || (a.Action != "requested_action" && a.Action != "rerequested") || (a.Action == "requested_action" && a.Identifier != reviewstatus.ResumeAction) {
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
		// A capped head's skipped Check never gets a root: nothing ran.
		if capped, err := c.limitReached(ctx, a.RunID); err != nil || capped {
			if capped {
				slog.InfoContext(ctx, "review_resume_ineligible", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "reason", "review_limit_reached")
			}
			return "", err
		}
		// The completed Check can exist before Offer registers a root. Do not
		// record this delivery: success would drop the click, and a receipt
		// would stop the asynchronous retry from spending it once the root
		// exists. The same applies to requested_action. A Check that never
		// gets a root exhausts those retries unused.
		slog.InfoContext(ctx, "review_resume_stale_check", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "reason", "no_recovery_root")
		return "", failure.New("recovery root is not registered yet")
	}
	if !strings.Contains(root.OriginalExecution, ":execution:") {
		return "", failure.New("original workflow identity is invalid")
	}
	// A recovery runs on its original execution's workflow, so it never moves
	// a review between the live and resume-canary workflows; IAM limits the
	// workflows it can start. A configured Machine must match. machine stays
	// local: reporting serves both workflows, and storing it on Controller
	// would pin the first request if Handle had a pointer receiver.
	machine := strings.Replace(root.OriginalExecution[:strings.LastIndex(root.OriginalExecution, ":")], ":execution:", ":stateMachine:", 1)
	if c.Machine != "" && machine != c.Machine {
		return "", failure.New("original execution is not on the configured recovery workflow")
	}
	req, raw, err := c.input(ctx, root)
	if err != nil {
		return "", err
	}
	run, err := stageRun(ctx, c.Store, c.Bucket, a.RunID)
	if err != nil {
		return "", err
	}
	if a.Generation > root.Generation || (a.Generation == 0 && a.CheckID != root.CheckID) || (a.Generation > 0 && a.Generation == root.Generation && a.CheckID != root.LatestCheckID) {
		return "", failure.New("requested Check does not match root Check record")
	}
	if a.Repository != req.Repository || a.RepositoryID != run.Repository.ID || a.Head != run.HeadCommit {
		return "", failure.New("resume event differs from canonical run")
	}
	gh, err := c.GitHub(ctx, req.Repository)
	if err != nil {
		return "", err
	}
	check, err := gh.ReadCheck(ctx, req.Repository, a.CheckID)
	if err != nil {
		return "", err
	}
	if check.ID != a.CheckID || check.App.ID != c.AppID || check.RunID != reviewstatus.CheckExternalID(a.RunID, a.Generation) || check.Head != run.HeadCommit || check.Name != reviewstatus.CheckName {
		return "", failure.New("GitHub Check differs from canonical run")
	}
	seen, err := c.Progress.RecoveryDelivery(ctx, a.RunID, a.Delivery)
	if err != nil {
		return "", err
	}
	// Until its successor Check is recorded, the predecessor can finish or
	// join that already-claimed attempt. It can never allocate another generation.
	if a.Generation < root.Generation && !(a.Generation == root.Generation-1 && root.LatestCheckID == 0) {
		if err := c.Progress.RememberRecoveryDelivery(ctx, root, a.Delivery); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "review_resume_stale_check", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "latest_generation", root.Generation)
		return "", nil
	}
	published, err := gh.Published(ctx, req.Repository, req.PullNumber, finalize.MarkerLine(a.RunID), run.HeadCommit, check.App.Slug+"[bot]")
	if err != nil {
		return "", err
	}
	if published {
		return root.Execution, nil
	}
	ex, err := c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(root.Execution)})
	var absent *st.ExecutionDoesNotExist
	if errors.As(err, &absent) && root.Generation > 0 && root.LatestCheckID == 0 {
		if e := c.Progress.RememberRecoveryDelivery(ctx, root, a.Delivery); e != nil {
			return "", e
		}
		// The claim may have succeeded before launch response was lost. Never
		// allocate another generation; start this exact immutable input again.
		if err := c.predecessorStopped(ctx, machine, req, root); err != nil {
			return "", err
		}
		if allowed, e := c.Authorize(ctx, a.SenderID); e != nil {
			return "", e
		} else if !allowed {
			return "", nil
		}
		return root.Execution, c.start(ctx, machine, root, raw)
	}
	if err != nil {
		return "", artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", root.Execution, err)
	}
	if ex.Status == st.ExecutionStatusRunning {
		if err := c.Progress.RememberRecoveryDelivery(ctx, root, a.Delivery); err != nil {
			return "", err
		}
		return root.Execution, nil
	}
	if seen || a.Generation < root.Generation {
		return root.Execution, nil
	}
	evidence, err := Inspect(ctx, c.Store, req)
	if err != nil {
		if errors.Is(err, ErrIneligible) {
			if e := c.Progress.RememberRecoveryDelivery(ctx, root, a.Delivery); e != nil {
				return "", e
			}
			slog.InfoContext(ctx, "review_resume_ineligible", "run_id", a.RunID, "check_id", a.CheckID, "generation", a.Generation, "reason", reviewer.FailureMessage(err))
			return "", nil
		}
		return "", err
	}
	if err := Stopped(ctx, c.SFN, c.Tasks, c.Cluster, root.Execution, a.RunID); err != nil {
		return "", err
	}
	// Every new generation uses the deployed release with the original settings.
	if err := cloudstage.HydrateExecution(ctx, c.Store, &req); err != nil {
		return "", err
	}
	generation := root.Generation + 1
	original := manifests.FixedObjectIdentity{SizeBytes: root.Input.SizeBytes, SHA256: root.Input.SHA256}
	if req.Recovery != nil {
		original = req.Recovery.OriginalInput
	}
	req.Recovery = &cloudstage.RecoveryReference{RequestedBy: a.SenderID, Generation: generation, OriginalInput: original, PreviousInput: root.Input}
	req.StoredInputPath = cloudstage.RecoveryInputPath(generation)
	req.NormalizationAttemptID = attemptID(a.RunID, generation, "normalization")
	for i := range req.Providers {
		p := &req.Providers[i]
		p.ReuseNative = evidence.Providers[i].Manifest.Outcome == "success"
		if !p.ReuseNative {
			p.ProviderAttemptID = attemptID(a.RunID, generation, p.ReviewerKey())
		}
	}
	snap, err := c.Deployment(ctx)
	if err != nil {
		return "", err
	}
	req.Deployment, err = deployment.Retain(ctx, c.Store, c.Bucket, snap)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return "", failure.New("recovery input exceeds immutable manifest limit")
	}
	key, _ := artifacts.RunKey(a.RunID, req.StoredInputPath)
	err = c.Store.PutImmutable(ctx, c.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		// An interrupted pre-claim write pins this generation's deployment too.
		var b bytes.Buffer
		size, sum, err = c.Store.GetExact(ctx, c.Bucket, key, &b, artifacts.MaxManifestBytes)
		if err != nil {
			return "", err
		}
		var previous cloudstage.PrepareRequest
		if err = manifests.DecodeJSON(b.Bytes(), &previous); err != nil {
			return "", err
		}
		if previous.Recovery == nil || previous.Recovery.Generation != generation || previous.Recovery.PreviousInput != root.Input || previous.RunID != a.RunID || previous.Bucket != c.Bucket {
			return "", failure.New("recovery generation input conflicts")
		}
		req = previous
	}
	if err != nil {
		return "", err
	}
	next := reviewprogress.Recovery{CheckID: root.CheckID, RunID: a.RunID, Generation: generation, OriginalExecution: root.OriginalExecution, Execution: executionARN(machine, fmt.Sprintf("resume-%s-%d", a.RunID, generation)), Input: manifests.ObjectIdentity{Path: req.StoredInputPath, SizeBytes: size, SHA256: sum}}
	claimed, err := c.Progress.ClaimRecovery(ctx, next, a.Delivery)
	if err != nil {
		return "", err
	}
	if !claimed {
		winner, e := c.Progress.Recovery(ctx, a.RunID)
		if e != nil {
			return "", e
		}
		if winner.Generation < next.Generation {
			return "", failure.New("recovery claim conflict has no winning generation")
		}
		if e := c.Progress.RememberRecoveryDelivery(ctx, winner, a.Delivery); e != nil {
			return "", e
		}
		return c.Handle(ctx, a)
	}
	_, raw, err = c.input(ctx, next)
	if err != nil {
		return "", err
	}
	if allowed, e := c.Authorize(ctx, a.SenderID); e != nil {
		return "", e
	} else if !allowed {
		return "", nil
	}
	return next.Execution, c.start(ctx, machine, next, raw)
}

// limitReached reports whether admission recorded this run as a capped head.
// An absent policy result is not a cap.
func (c Controller) limitReached(ctx context.Context, run string) (bool, error) {
	key, err := artifacts.RunKey(run, "preparation.json")
	if err != nil {
		return false, err
	}
	if found, probed, err := artifacts.ProbeExists(ctx, c.Store, c.Bucket, key); err != nil || probed && !found {
		return false, err
	}
	var body bytes.Buffer
	if _, _, err := c.Store.GetExact(ctx, c.Bucket, key, &body, artifacts.MaxManifestBytes); err != nil {
		if absent, absentErr := artifacts.Absent(ctx, c.Store, c.Bucket, key, err); absent || absentErr != nil {
			return false, absentErr
		}
		return false, err
	}
	var policy struct {
		Limit bool `json:"review_limit_reached"`
	}
	if json.Unmarshal(body.Bytes(), &policy) != nil {
		return false, failure.New("preparation result is invalid")
	}
	return policy.Limit, nil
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
		previous = executionARN(machine, fmt.Sprintf("resume-%s-%d", r.RunID, r.Generation-1))
	}
	return Stopped(ctx, c.SFN, c.Tasks, c.Cluster, previous, r.RunID)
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
	return gh.Published(ctx, req.Repository, req.PullNumber, finalize.MarkerLine(req.RunID), run.HeadCommit, check.App.Slug+"[bot]")
}
