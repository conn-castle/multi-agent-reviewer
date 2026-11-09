package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// PhaseTasks performs bounded native effects. Each method returns pending while
// AWS owns long work; Standard Step Functions, not a Lambda loop, owns waiting.
type PhaseTasks interface {
	Prepare(context.Context, *Operation) (bool, error)
	Drain(context.Context, State) (bool, error)
	Backup(context.Context, *Operation) (bool, error)
	Plan(context.Context, *Operation) (bool, error)
	Apply(context.Context, *Operation) (bool, error)
	Verify(context.Context, *Operation) (bool, error)
	Reconcile(context.Context, *Operation) (bool, error)
}
type Tick struct {
	Operation string `json:"operation"`
	Execution string `json:"execution"`
}
type TickResult struct {
	Operation string `json:"operation"`
	Done      bool   `json:"done"`
	Failed    bool   `json:"failed"`
}
type Worker struct {
	Controller Controller
	Tasks      PhaseTasks
}

// Tick serializes phase ownership with cancellation on the control revision.
// An old execution, including a delayed retry, can never act for a newer attempt.
func (w Worker) Tick(ctx context.Context, in Tick) (TickResult, error) {
	result := TickResult{Operation: in.Operation}
	if w.Tasks == nil {
		return result, errors.New("native lifecycle phase adapters are not configured; maintenance was not changed")
	}
	st, e := w.Controller.Store.Read(ctx)
	if e != nil {
		return result, e
	}
	if st.Operation == nil || st.Operation.ID != in.Operation || in.Execution == "" || st.Operation.Execution != in.Execution {
		return result, errors.New("lifecycle task does not own this operation attempt")
	}
	var o Operation
	if e = json.Unmarshal(mustJSON(st.Operation), &o); e != nil {
		return result, e
	}
	o.PersistedRevision = st.Revision
	if o.Terminal() {
		result.Done = true
		return result, nil
	}
	if strings.HasSuffix(o.Phase, "_failed") && !o.Cancel {
		result.Failed = true
		return result, nil
	}
	next := st
	next.Operation = &o
	o.Updated = w.Controller.now()
	// Persist cancel/apply contention BEFORE any release/image mutation. A
	// pre-apply cancellation goes through reconciliation before reopening.
	if o.Cancel {
		if o.ApplyStarted {
			return result, errors.New("invalid cancellation after first apply")
		}
		done, e := w.Tasks.Reconcile(ctx, &o)
		if e != nil {
			return result, e
		}
		if !done {
			return result, w.save(ctx, st, next)
		}
		if o.Hold {
			next.AdmissionOpen = o.PreviousAdmission
			next.WritersOpen = o.PreviousWriters
		}
		o.Phase = "canceled"
		o.Hold = false
		if o.Backup != nil {
			o.Backup.Hold = false
		}
		result.Done = true
		return result, w.save(ctx, st, next)
	}
	if o.Phase == "prepare" && (!o.canPrepare() || (o.Hold && (st.AdmissionOpen || st.WritersOpen))) {
		guidance := "preparation authority changed; keep reviews paused and preserve the original recovery copies. Inspect the original held backup, baseline, accepted-plan evidence and closed review gates before arranging separately authorized recovery"
		if !o.ApplyStarted || o.heldFix() {
			guidance = "preparation authority changed; verify the original held backup, baseline and closed review gates before retrying preparation"
			if !o.ApplyStarted {
				guidance += ", or cancel safely"
			}
		}
		e = errors.New(guidance)
	}
	if e == nil && o.Predecessor != "" && o.Native["reconciled-execution"] != o.Execution {
		if o.Phase == "prepare" && o.canPrepare() && o.Native["prepare-start"] == "" {
			o.Native["prepare-start"] = w.Controller.now().Format(time.RFC3339Nano)
		}
		ready, err := w.Tasks.Reconcile(ctx, &o)
		if err != nil {
			if o.Phase == "prepare" && o.canPrepare() && preparationPending(&o, err) {
				logPreparationRetry(ctx, &o, "", err)
				return result, w.save(ctx, st, next)
			}
			return result, err
		}
		if !ready {
			return result, w.save(ctx, st, next)
		}
		o.Native["reconciled-execution"] = o.Execution
	}
	if e == nil && o.Native["retry-backup"] == "true" {
		if o.Backup != nil {
			o.Backup.retryComponents(o.Attempt)
		}
		delete(o.Native, "retry-backup")
	}
	if e == nil && o.Native["retry-fixture"] == "true" {
		for _, key := range []string{"fixture-execution", "fixture-input", "fixture-run", "retry-fixture"} {
			delete(o.Native, key)
		}
	}
	done := false
	switch o.Phase {
	case "prepare":
		if e != nil {
			break
		}
		if w.Controller.CheckSource == nil {
			e = errors.New("source verification is required before maintenance handoff")
			break
		}
		done, e = w.Tasks.Prepare(ctx, &o)
		if e == nil && done {
			if o.ApplyStarted && o.heldFix() {
				if w.Controller.CheckHeldSource == nil {
					e = errors.New("held fix source verification is not configured")
				} else {
					e = w.Controller.CheckHeldSource(ctx, &o)
				}
			} else {
				e = w.Controller.CheckSource(ctx, o.Source)
			}
			if e == nil {
				if o.heldFix() {
					o.Phase = "plan"
					return result, w.save(ctx, st, next)
				}
				o.PreviousAdmission = st.AdmissionOpen
				o.PreviousWriters = st.WritersOpen
				o.Hold = true
				o.Phase = "drain"
				next.AdmissionOpen = false
				next.AdmissionEpoch++
				return result, w.save(ctx, st, next)
			}
		}
	case "drain":
		done, e = w.Tasks.Drain(ctx, st)
		if e == nil && done {
			// Once all admitted native reviews have ended, atomically close the
			// remaining ordinary writer registrations, then prove their completion.
			if st.WritersOpen {
				next.WritersOpen = false
				return result, w.save(ctx, st, next)
			}
			var writers []maintenance.Writer
			writers, e = w.Controller.Store.Barrier().Writers(ctx)
			if e == nil && len(writers) == 0 {
				o.Phase = "backup"
			}
		}
	case "backup":
		done, e = w.Tasks.Backup(ctx, &o)
		if e == nil && done {
			if o.Backup == nil {
				e = errors.New("backup returned no independent manifest")
			} else {
				e = o.Backup.Usable()
			}
			if e == nil {
				o.Phase = "plan"
			}
		}
	case "plan":
		done, e = w.Tasks.Plan(ctx, &o)
		if e == nil && done {
			if o.PlanHash == "" {
				e = errors.New("both-stack plan has no immutable fingerprint")
			} else {
				o.Phase = "apply"
				return result, w.save(ctx, st, next)
			}
		}
	case "apply":
		if o.Backup == nil || o.Backup.Usable() != nil {
			return result, errors.New("release mutation requires a held verified backup and committed apply ownership")
		}
		done, e = w.Tasks.Apply(ctx, &o)
		if e == nil && done {
			o.Phase = "verify"
		}
	case "verify":
		done, e = w.Tasks.Verify(ctx, &o)
		if e == nil && done {
			if o.VerificationKey == "" {
				e = errors.New("verification returned no preservation/health receipt")
			} else {
				o.Phase = "complete"
				o.Hold = false
				o.Backup.Hold = false
				next.AdmissionOpen = o.PreviousAdmission
				next.WritersOpen = o.PreviousWriters
				next.Binding.Installed = o.Target.Compatibility.BundleID
				next.Binding.Version = o.Target.DisplayVersion()
				next.Binding.Schema = o.Target.Compatibility.TargetSchema
				next.Binding.AppRevision = o.Native["installed-app-revision"]
				next.Binding.AssetsRevision = o.Native["installed-assets-revision"]
				next.Binding.ControllerDigest = o.Native["installed-controller-digest"]
				result.Done = true
			}
		}
	default:
		return result, fmt.Errorf("unknown update phase %q; maintenance remains closed", o.Phase)
	}
	if e != nil {
		if o.Phase == "prepare" && preparationPending(&o, e) {
			logPreparationRetry(ctx, &o, "", e)
			return result, w.save(ctx, st, next)
		}
		slog.ErrorContext(ctx, "lifecycle_phase_failed", "operation", o.ID, "phase", o.Phase, "subphase", o.Subphase, "execution", o.Execution, "error_type", fmt.Sprintf("%T", e), "reason", SafeDiagnostic(e))
		switch o.Phase {
		case "prepare":
			o.Phase = "prepare_failed"
			o.Subphase = ""
		case "plan":
			o.Phase = "plan_failed"
		case "drain", "backup":
			o.Phase = "backup_failed"
			if o.ApplyStarted {
				o.Phase = "apply_failed"
			}
		case "apply":
			o.Phase = "apply_failed"
		case "verify":
			o.Phase = "checks_failed"
		}
		// Never put SDK or credential-bearing error text in durable browser status.
		o.Failure = SafeDiagnostic(e)
		var failure *install.Error
		if errors.As(e, &failure) && failure.Reason == "stack_recovery_required" {
			o.RecoveryRequired = true
		}
		result.Failed = true
	}
	if save := w.save(ctx, st, next); save != nil {
		return result, save
	}
	// A phase failure is durably reported before the execution terminates. SFN
	// ends on Failed rather than blindly retrying a potentially mutating phase.
	return result, nil
}

// A native adapter may save its before-effect identity during this tick. Advance
// only over those exact owned saves; a concurrent cancel/retry still wins.
func (w Worker) save(ctx context.Context, before, after State) error {
	if after.Operation.PersistedRevision > before.Revision {
		current, err := w.Controller.Store.Read(ctx)
		if err != nil {
			return err
		}
		if current.Revision != after.Operation.PersistedRevision || current.Operation == nil || current.Operation.ID != before.Operation.ID || current.Operation.Execution != before.Operation.Execution || current.Operation.Cancel != before.Operation.Cancel || current.Operation.Phase != before.Operation.Phase {
			return ErrStale
		}
		before = current
	}
	return w.Controller.Store.Save(ctx, before, after)
}
