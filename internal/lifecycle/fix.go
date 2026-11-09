package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// heldFix is authority to prepare against the validated protected source while
// retaining the original recovery copies. It never authorizes release mutation.
func (o Operation) heldFix() bool {
	return o.Native["held-fix"] == "true" && o.Hold && !o.RecoveryRequired && (!controllerStarted(o) || o.controllerFixPreparing()) && (!o.ApplyStarted || (o.Native["fix-base-key"] != "" && o.Native["fix-base-hash"] != "")) && o.Backup != nil && o.Backup.Hold && o.Backup.Operation == o.ID && o.Backup.Usable() == nil && o.BaselineKey == o.Backup.BaselineKey
}

func (o Operation) canPrepare() bool {
	return o.heldFix() || !o.ApplyStarted && !o.Hold
}

func controllerStarted(o Operation) bool {
	for key := range o.Native {
		if strings.HasPrefix(key, "controller/") || key == "installed-controller-digest" {
			return true
		}
	}
	return false
}

// Retained A pins alone are allowed while preparing a controller-stage fix.
// Target effects are deliberately excluded; this does not change controllerStarted.
func (o Operation) controllerFixPreparing() bool {
	if o.Native["fix-controller-base"] == "" {
		return false
	}
	for key := range o.Native {
		if key == "installed-controller-digest" {
			return false
		}
		if strings.HasPrefix(key, "controller/") {
			allowed := false
			for name := range controllerModes {
				allowed = allowed || key == "controller/"+name+"/source" || key == "controller/"+name+"/function"
			}
			if !allowed {
				return false
			}
		}
	}
	for name := range controllerModes {
		if !publishedVersion.MatchString(o.Native["controller/"+name+"/source"]) || o.Native["controller/"+name+"/function"] == "" {
			return false
		}
	}
	return true
}

func (o Operation) controllerFixEntry() bool {
	if o.Phase != "checks_failed" || !o.ApplyStarted || o.Native["held-fix"] != "" || o.Native["installed-controller-digest"] != o.Target.Compatibility.ControllerDigest || o.Native["execution-worker"] == "" || o.Native["execution-failure"] == "" {
		return false
	}
	if _, err := operationInput(&o); err != nil {
		return false
	}
	for name := range controllerModes {
		prefix := "controller/" + name + "/"
		if !publishedVersion.MatchString(o.Native[prefix+"source"]) || !publishedVersion.MatchString(o.Native[prefix+"installed"]) || o.Native[prefix+"function"] == "" {
			return false
		}
		if o.Native[prefix+"accepted"] != "" && o.Native[prefix+"accepted"] != o.Native[prefix+"installed"] {
			return false
		}
		if o.Source.ControllerDigest != o.Target.Compatibility.ControllerDigest && o.Native[prefix+"accepted"] != o.Native[prefix+"installed"] {
			return false
		}
		if o.Source.ControllerDigest == o.Target.Compatibility.ControllerDigest && o.Native[prefix+"accepted"] == "" && o.Native[prefix+"installed"] != o.Native[prefix+"source"] {
			return false
		}
	}
	return true
}

func fixSupported(st State) error {
	o := st.Operation
	if o == nil || o.Cancel || o.RecoveryRequired || !o.Hold || st.AdmissionOpen || st.WritersOpen || fingerprint(st.Binding) != fingerprint(o.Source) {
		return errors.New("choosing a fix requires original source binding, closed review gates, held recovery copies and no pending recovery")
	}
	if controllerStarted(*o) || o.Native["fix-controller-base"] != "" {
		if !o.controllerFixEntry() && !((o.Phase == "prepare_failed" || o.Phase == "plan_failed") && o.heldFix() && o.controllerFixPreparing()) {
			return errors.New("a newer fix requires all six controllers fully installed with failed final checks, or held preparation/planning failure before release writes with original controller pins; retry this release's current stage")
		}
	} else {
		if o.ApplyStarted && o.Phase != "apply_failed" && !((o.Phase == "prepare_failed" || o.Phase == "plan_failed") && o.heldFix()) {
			return errors.New("choosing a fix is unavailable after controller activity or outside a held fix failure")
		}
		if o.Phase != "plan_failed" && o.Phase != "apply_failed" && !(o.Phase == "prepare_failed" && o.heldFix()) {
			return errors.New("choosing a fix is unavailable in this update stage")
		}
	}
	if o.Backup == nil || !o.Backup.Hold || o.Backup.Operation != o.ID || o.Backup.Account != o.Source.Account || o.Backup.Region != o.Source.Region || o.BaselineKey == "" || o.BaselineKey != o.Backup.BaselineKey {
		return errors.New("choosing a fix requires the original held backup and preservation baseline")
	}
	return o.Backup.Usable()
}

// Only overwritten diagnostics/cursors and the OLD accepted immutable target
// belong here. The row remains true even when the subsequent control CAS loses.
type failedTarget struct {
	Target                                                         Candidate
	Attempt                                                        int
	Execution, Phase, Subphase, Failure, PlanHash, VerificationKey string
	Progress                                                       map[string]string
}

func fixProgress(key string) bool {
	if strings.HasPrefix(key, "controller/") {
		for name := range controllerModes {
			for _, suffix := range []string{"accepted", "installed", "code-attempt", "publish-sha"} {
				if key == "controller/"+name+"/"+suffix {
					return true
				}
			}
		}
	}
	return strings.HasPrefix(key, "fixture-") || key == "retry-fixture" || key == "prepare-index" || key == "prepare-start" || strings.HasPrefix(key, "prepare-try/") || strings.HasPrefix(key, "plan-") || key == "image-index" || key == "assets-complete" || strings.HasPrefix(key, "installed-") || strings.HasPrefix(key, "resume-") || strings.HasPrefix(key, "verified-") || key == "verify-storage-batch"
}

func (a *AWS) ReviewFix(ctx context.Context, st State) (Candidate, error) {
	if err := fixSupported(st); err != nil {
		return Candidate{}, err
	}
	rows, err := a.Store.query(ctx, "failed-target/"+st.Operation.ID+"/")
	if err != nil {
		return Candidate{}, err
	}
	excluded := map[string]bool{}
	for _, row := range rows {
		var old failedTarget
		raw, ok := row["data"].(*dt.AttributeValueMemberS)
		if !ok || json.Unmarshal([]byte(raw.Value), &old) != nil || !hashPattern.MatchString(old.Target.Compatibility.BundleID) {
			return Candidate{}, errors.New("saved failed target is invalid")
		}
		excluded[old.Target.Compatibility.BundleID] = true
	}
	return a.Catalog.Forward(ctx, st.Operation.Source, st.Operation.Target, excluded)
}

// AcceptFix re-reads the catalog on the owner click. GET offers and cached
// release bytes never authorize a change of accepted target.
func (c Controller) AcceptFix(ctx context.Context, owner int64, revision int64, readiness string) error {
	st, err := c.Store.Read(ctx)
	if err != nil {
		return err
	}
	if owner != st.Binding.OwnerID {
		return errors.New("only the numeric installation owner can choose a fix")
	}
	if revision != st.Revision {
		return ErrStale
	}
	if err = fixSupported(st); err != nil {
		return err
	}
	if c.FixTarget == nil || c.CheckSource == nil || c.CheckFixNative == nil || c.SFN == nil || replaceMachine(c.Machine) == "" {
		return errors.New("qualified fix checks are not configured")
	}
	target, err := c.FixTarget(ctx, st)
	if err != nil {
		return err
	}
	if readiness != Readiness(st, target) {
		return ErrStale
	}
	if target.Compatibility.BundleID == st.Operation.Target.Compatibility.BundleID || target.Compatibility.BundleID == st.Operation.Source.Installed {
		return errors.New("choose a distinct forward fix")
	}
	if err = target.Ready(st.Operation.Source.Installed, st.Operation.Source.Schema); err != nil {
		return err
	}
	if !st.Operation.ApplyStarted {
		if err = c.CheckSource(ctx, st.Operation.Source); err != nil {
			return err
		}
	}
	// Trusted terminal receipts remain authoritative after SFN expires its
	// execution record. Source identities are checked freshly before acceptance:
	// unchanged sources above, or the held partial source below.
	input, err := operationInput(st.Operation)
	if err != nil {
		return err
	}
	d, err := c.describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(st.Operation.Execution)})
	if err != nil || d == nil {
		return errors.New("previous execution termination is unconfirmed")
	}
	if d.Status != types.ExecutionStatusSucceeded && d.Status != types.ExecutionStatusFailed && d.Status != types.ExecutionStatusTimedOut && d.Status != types.ExecutionStatusAborted {
		return errors.New("previous update attempt is still active")
	}
	if aws.ToString(d.ExecutionArn) != st.Operation.Execution || aws.ToString(d.Input) != input {
		return errors.New("previous execution identity differs from the accepted operation")
	}
	if err = c.Store.taskFree(ctx, st.Operation.Execution); err != nil {
		return err
	}
	var o Operation
	if err = json.Unmarshal(mustJSON(st.Operation), &o); err != nil {
		return err
	}
	if o.ApplyStarted {
		if c.CheckHeldSource == nil {
			return errors.New("held fix source verification is not configured")
		}
		if err = c.CheckHeldSource(ctx, &o); err != nil {
			return err
		}
		// A held target has not crossed its first release-write boundary. Its
		// inspected plan cannot replace the previously applied target's anchor.
		if o.Native["held-fix"] != "true" && o.PlanHash != "" {
			o.Native["fix-base-key"], o.Native["fix-base-hash"] = o.Native["plan-inspected"], o.PlanHash
		}
	}
	reconcile := "retry this release's current stage to reconcile it"
	if !o.ApplyStarted {
		reconcile += ", or cancel safely"
	}
	ready, err := c.CheckFixNative(ctx, &o)
	if err != nil {
		diagnostic := SafeDiagnostic(err)
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			diagnostic = "native evidence check timed out"
		case errors.Is(err, context.Canceled):
			diagnostic = "native evidence check was canceled"
		case strings.HasPrefix(diagnostic, "dependency failure ("):
			diagnostic = "dependency failure"
		}
		return &install.Error{Reason: "native_evidence_unconfirmed", Message: "native evidence cannot be confirmed; " + reconcile + ": " + diagnostic, Cause: err}
	}
	if !ready {
		return errors.New("previous native work has no retained terminal or no-launch proof; " + reconcile + ", then reload before choosing a fix")
	}
	controllerEntry := o.controllerFixEntry()
	old := failedTarget{Target: o.Target, Attempt: o.Attempt, Execution: o.Execution, Phase: o.Phase, Subphase: o.Subphase, Failure: o.Failure, PlanHash: o.PlanHash, VerificationKey: o.VerificationKey, Progress: map[string]string{}}
	for key, value := range o.Native {
		if fixProgress(key) {
			old.Progress[key] = value
			delete(o.Native, key)
		}
	}
	key := fmt.Sprintf("failed-target/%s/%d/%d", o.ID, o.Attempt, st.Revision)
	if err = c.Store.Record(ctx, key, old, nil); err != nil {
		if !errors.Is(err, ErrStale) {
			return err
		}
		var saved failedTarget
		if read := c.Store.get(ctx, key, &saved); read != nil {
			return read
		}
		if fingerprint(saved) != fingerprint(old) {
			return ErrStale
		}
	}
	if controllerEntry {
		o.Native["fix-controller-base"] = key
	}
	o.Target = target.Pinned()
	o.Predecessor = o.Execution
	o.Attempt++
	o.Execution = executionARN(c.Machine, o.ID, o.Attempt)
	o.Phase, o.Subphase, o.Failure = "prepare", "Preparing review tools", ""
	o.PlanHash, o.VerificationKey = "", ""
	o.Readiness, o.Updated = readiness, c.now()
	if o.Native == nil {
		o.Native = map[string]string{}
	}
	o.Native["held-fix"] = "true"
	next := st
	next.Operation = &o
	// Retain original backup/baseline and FixtureKeys preservation evidence.
	// Native checks are read-only; these copies never certify the new target's
	// preparation, plan or verification.
	if err = c.Store.Save(ctx, st, next); err != nil {
		return err
	}
	return c.EnsureExecution(ctx, o.ID)
}

// fixNativeReady trusts only retained native and completed-backup evidence.
// HTTP cannot call worker-only APIs; unknown effects require worker reconciliation.
func (a *AWS) fixNativeReady(ctx context.Context, o *Operation) (bool, error) {
	if o.Backup == nil || o.Backup.Usable() != nil {
		return false, nil
	}
	for field, value := range o.Native {
		kind, key, _ := strings.Cut(field, "/")
		switch {
		case kind == "build-request", kind == "build-id":
			if o.Native["build-request/"+key] != key {
				return false, nil
			}
			if o.Native["build-id/"+key] == "" {
				if strings.HasPrefix(key, "prepare-") && o.Native["build-fenced/"+key] == "UNREGISTERED_FENCED" {
					continue
				}
				return false, nil
			}
			if o.Native["build-ended/"+key] != "true" {
				return false, nil
			}
			switch o.Native["build-status/"+key] {
			case "SUCCEEDED", "FAILED", "FAULT", "STOPPED", "TIMED_OUT":
			default:
				return false, nil
			}
		case kind == "sql-request", kind == "sql-arn":
			token, raw := o.Native["sql-request/"+key], o.Native["sql-input/"+key]
			if token == "" {
				return false, nil
			}
			if _, err := retainedSQLTask(raw, token); err != nil {
				return false, err
			}
			if o.Native["sql-arn/"+key] != "" {
				if o.Native["sql-ended/"+key] != "true" {
					return false, nil
				}
			} else if rejected, err := a.taskLaunchRejected(ctx, raw); err != nil || !rejected {
				return false, err
			}
		case field == "fixture-execution" && value != "":
			r, found, err := a.receipt(ctx, value)
			if err != nil || !found {
				return false, err
			}
			switch r.Status {
			case "SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED":
			default:
				return false, nil
			}
			if done, err := a.executionTasksStopped(ctx, r, false); err != nil || !done {
				return false, err
			}
		}
	}
	rows, err := a.Store.query(ctx, "provision/")
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		raw, ok := row["data"].(*dt.AttributeValueMemberS)
		var task provisionTask
		if !ok || json.Unmarshal([]byte(raw.Value), &task) != nil {
			return false, errors.New("schema provision ownership record is invalid")
		}
		if task.Stack == o.Source.AppStack && !task.Terminated && task.Rejection == "" {
			return false, nil
		}
	}
	return true, nil
}
