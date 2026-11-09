package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

type Executions interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}
type Controller struct {
	Store            Store
	SFN              Executions
	Machine          string
	Now              func() time.Time
	CheckSource      func(context.Context, Binding) error
	ResolveExecution func(context.Context, Binding) (string, string, error)
	CheckHeldSource  func(context.Context, *Operation) error
	FixTarget        func(context.Context, State) (Candidate, error)
	CheckFixNative   func(context.Context, *Operation) (bool, error)
}

func (c Controller) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}
func executionARN(machine, id string, attempt int) string {
	return replaceMachine(machine) + fmt.Sprintf(":%s-%d", id, attempt)
}
func replaceMachine(machine string) string {
	for i := 0; i+14 <= len(machine); i++ {
		if machine[i:i+14] == ":stateMachine:" {
			return machine[:i] + ":execution:" + machine[i+14:]
		}
	}
	return ""
}
func Readiness(st State, target Candidate) string {
	return fingerprint(struct {
		Binding  Binding
		Revision int64
		Target   Candidate
	}{st.Binding, st.Revision, target.Pinned()})
}

// Start persists the accepted target and preparation intent before native start.
// Lost StartExecution responses are reconciled with the deterministic ARN.
func (c Controller) Start(ctx context.Context, owner int64, expected string, target Candidate, id string) error {
	if c.SFN == nil || replaceMachine(c.Machine) == "" {
		return errors.New("independent lifecycle workflow is not configured")
	}
	st, e := c.Store.Read(ctx)
	if e != nil {
		return e
	}
	if st.Binding.Setup {
		return errors.New("installation lifecycle binding is not ready")
	}
	if owner != st.Binding.OwnerID {
		return errors.New("only the numeric installation owner can start an update")
	}
	if !hashPattern.MatchString(id) {
		return errors.New("operation identity is invalid")
	}
	if st.Operation != nil && !st.Operation.Terminal() {
		return errors.New("another update is unresolved; open its progress")
	}
	if expected != Readiness(st, target) {
		return ErrStale
	}
	if c.CheckSource != nil {
		if e = c.CheckSource(ctx, st.Binding); e != nil {
			return e
		}
	}
	if e = target.Ready(st.Binding.Installed, st.Binding.Schema); e != nil {
		return e
	}
	next := st
	next.Operation = &Operation{ID: id, Target: target.Pinned(), Source: st.Binding, Readiness: expected, Created: c.now(), Updated: c.now(), Phase: "prepare", Hold: false, PreviousAdmission: st.AdmissionOpen, PreviousWriters: st.WritersOpen, Attempt: 1, Execution: executionARN(c.Machine, id, 1), Native: map[string]string{}}
	if c.ResolveExecution != nil {
		worker, failure, err := c.ResolveExecution(ctx, st.Binding)
		if err != nil {
			return err
		}
		next.Operation.Native["execution-worker"], next.Operation.Native["execution-failure"] = worker, failure
		if _, err = operationInput(next.Operation); err != nil {
			return err
		}
	}
	if e = c.Store.Save(ctx, st, next); e != nil {
		return e
	}
	return c.EnsureExecution(ctx, id)
}
func (c Controller) EnsureExecution(ctx context.Context, id string) error {
	st, e := c.Store.Read(ctx)
	if e != nil {
		return e
	}
	o := st.Operation
	if o == nil || o.ID != id {
		return ErrStale
	}
	if o.Terminal() {
		return nil
	}
	input, e := operationInput(o)
	if e != nil {
		return e
	}
	d, e := c.describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Execution)})
	var missing *types.ExecutionDoesNotExist
	if e == nil {
		if d == nil {
			return errors.New("empty lifecycle execution response")
		}
		if aws.ToString(d.Input) != input {
			return errors.New("execution identity differs from accepted operation")
		}
		return nil
	}
	if !errors.As(e, &missing) {
		return fmt.Errorf("reconcile update execution: %w", e)
	}
	if o.Predecessor != "" {
		d, e = c.describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Predecessor)})
		if e != nil || d == nil {
			return errors.New("predecessor termination cannot be proved")
		}
		if d.Status == types.ExecutionStatusRunning || d.Status == types.ExecutionStatusPendingRedrive {
			return errors.New("previous update attempt has not terminated")
		}
	}
	name := fmt.Sprintf("%s-%d", id, o.Attempt)
	_, e = c.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(name), Input: aws.String(input)})
	if e != nil {
		return fmt.Errorf("update start is unconfirmed; reload its saved operation: %w", e)
	}
	return nil
}
func (c Controller) Action(ctx context.Context, owner int64, revision int64, action string) error {
	st, e := c.Store.Read(ctx)
	if e != nil {
		return e
	}
	if st.Binding.OwnerID != owner {
		return errors.New("only the numeric installation owner can control updates")
	}
	if st.Revision != revision || st.Operation == nil || st.Operation.Terminal() {
		return ErrStale
	}
	input, e := operationInput(st.Operation)
	if e != nil {
		return e
	}
	next := st
	o := *st.Operation
	o.Native = maps.Clone(st.Operation.Native)
	if o.Native == nil {
		o.Native = map[string]string{}
	}
	next.Operation = &o
	o.Updated = c.now()
	if action == "cancel" {
		if o.ApplyStarted {
			return errors.New("the update has begun; cancellation is no longer available")
		}
		o.Cancel = true
		// A paused failed execution is terminal. Cancellation needs a new,
		// predecessor-bound attempt of the SAME operation to reconcile and reopen.
		if strings.HasSuffix(o.Phase, "_failed") {
			d, describe := c.describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Execution)})
			if describe != nil || d == nil {
				if !o.Hold {
					return errors.New("predecessor termination cannot be proved")
				}
				return errors.New("cancellation cannot prove predecessor termination; maintenance and hold remain")
			}
			if d.Status == types.ExecutionStatusRunning || d.Status == types.ExecutionStatusPendingRedrive {
				return errors.New("previous update attempt is still active; reload before canceling")
			}
			if e = checkPinnedExecution(&o, d, input); e != nil {
				return e
			}
			if e = c.Store.taskFree(ctx, o.Execution); e != nil {
				return e
			}
			o.Predecessor = o.Execution
			o.Attempt++
			o.Execution = executionARN(c.Machine, o.ID, o.Attempt)
		}
		if e = c.Store.Save(ctx, st, next); e != nil {
			return e
		}
		if o.Predecessor != "" {
			return c.EnsureExecution(ctx, o.ID)
		}
		return nil
	}
	if o.Cancel {
		return errors.New("cancellation is pending; only cancellation reconciliation may continue")
	}
	if o.RecoveryRequired {
		return errors.New("this native state requires separately authorized recovery; preserve maintenance and backup holds and inspect the saved AWS diagnostics")
	}
	expected := map[string]string{"retry-prepare": "prepare_failed", "retry-backup": "backup_failed", "retry-plan": "plan_failed", "resume": "apply_failed", "retry-checks": "checks_failed"}[action]
	if expected == "" || o.Phase != expected {
		return errors.New("this action is not available in the current phase")
	}
	if action == "retry-prepare" && o.ApplyStarted && !o.heldFix() {
		return errors.New("preparation authority changed; preserve recovery copies and inspect the saved failure and original evidence before separately authorized recovery")
	}
	d, e := c.describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Execution)})
	if e != nil || d == nil {
		if !o.Hold {
			return errors.New("previous execution termination is unconfirmed")
		}
		return errors.New("previous execution termination is unconfirmed; maintenance and backup hold remain")
	}
	if d.Status == types.ExecutionStatusRunning || d.Status == types.ExecutionStatusPendingRedrive {
		return errors.New("previous execution is still active")
	}
	if e = checkPinnedExecution(&o, d, input); e != nil {
		return e
	}
	if e = c.Store.taskFree(ctx, o.Execution); e != nil {
		return e
	}
	o.Predecessor = o.Execution
	o.Attempt++
	o.Execution = executionARN(c.Machine, o.ID, o.Attempt)
	o.Failure = ""
	switch action {
	case "retry-prepare":
		o.Phase = "prepare"
		o.Native["prepare-index"] = "0"
		o.Subphase = "Preparing review tools"
		delete(o.Native, "prepare-start")
		for key := range o.Native {
			if strings.HasPrefix(key, "prepare-try/") {
				delete(o.Native, key)
			}
		}
	case "retry-backup":
		o.Phase = "drain"
		o.Native["retry-backup"] = "true"
	case "retry-plan":
		o.Phase = "plan"
		o.PlanHash = ""
		delete(o.Native, "plan-prepared")
		delete(o.Native, "plan-prepared-hash")
		delete(o.Native, "plan-inspected")
	case "resume":
		o.Phase = "apply"
		if o.ApplyStarted {
			o.Native["resume-replan"] = "true"
		}
	case "retry-checks":
		o.Native["retry-fixture"] = "true"
		o.Phase = "verify"
		o.VerificationKey = ""
		for key := range o.Native {
			if strings.HasPrefix(key, "verified-") {
				delete(o.Native, key)
			}
		}
	}
	if e = c.Store.Save(ctx, st, next); e != nil {
		return e
	}
	return c.EnsureExecution(ctx, o.ID)
}

func checkPinnedExecution(o *Operation, d *sfn.DescribeExecutionOutput, input string) error {
	if _, pinned := o.Native["execution-worker"]; pinned && (aws.ToString(d.ExecutionArn) != o.Execution || aws.ToString(d.Input) != input) {
		return errors.New("execution identity differs from accepted operation")
	}
	return nil
}

// Trusted terminal receipts outlive SFN's closed-execution retention period.
func (c Controller) describe(ctx context.Context, in *sfn.DescribeExecutionInput) (*sfn.DescribeExecutionOutput, error) {
	var receipt NativeReceipt
	e := c.Store.get(ctx, nativeKey(aws.ToString(in.ExecutionArn)), &receipt)
	if e == nil {
		return &sfn.DescribeExecutionOutput{ExecutionArn: in.ExecutionArn, Status: types.ExecutionStatus(receipt.Status), Input: aws.String(receipt.Input)}, nil
	}
	if !errors.Is(e, ErrMissing) {
		return nil, e
	}
	return c.SFN.DescribeExecution(ctx, in)
}

// operationInput is also the exact identity retained by native receipts. Legacy
// operations retain their original bytes; routing is never rediscovered here.
func operationInput(o *Operation) (string, error) {
	input := map[string]string{"operation": o.ID}
	worker, wok := o.Native["execution-worker"]
	failure, fok := o.Native["execution-failure"]
	if !wok && !fok {
		return string(mustJSON(input)), nil
	}
	machine, err := arn.Parse(o.Execution)
	if err != nil || machine.Service != "states" || machine.AccountID != o.Source.Account || machine.Region != o.Source.Region {
		return "", errors.New("execution routing has invalid workflow identity")
	}
	wf, err := executionFunction(worker, machine, true)
	if err != nil {
		return "", err
	}
	ff, err := executionFunction(failure, machine, true)
	if err != nil {
		return "", err
	}
	if wf == ff {
		return "", errors.New("execution routing functions must be distinct")
	}
	input["worker"], input["failure"] = worker, failure
	return string(mustJSON(input)), nil
}

var publishedVersion = regexp.MustCompile(`^[1-9][0-9]*$`)
var functionName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func executionFunction(raw string, machine arn.ARN, qualified bool) (string, error) {
	f, err := arn.Parse(raw)
	parts := strings.Split(f.Resource, ":")
	count := 2
	if qualified {
		count = 3
	}
	if err != nil || f.Service != "lambda" || f.Partition != machine.Partition || f.AccountID != machine.AccountID || f.Region != machine.Region || len(parts) != count || parts[0] != "function" || !functionName.MatchString(parts[1]) || (qualified && !publishedVersion.MatchString(parts[2])) {
		return "", errors.New("execution routing requires canonical numeric source function versions")
	}
	return strings.Join(parts[:2], ":"), nil
}
