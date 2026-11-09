package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	cbtypes "github.com/aws/aws-sdk-go-v2/service/codebuild/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

const (
	preparationBudget        = 120 * time.Minute
	preparationLaunchWindow  = 4 * time.Minute
	preparationLaunchTimeout = 30 * time.Second
)

var errPreparationExhausted = errors.New("Couldn’t prepare review tools. Your current version is still running.")

// Retry only typed dependency failures. Integrity, provenance and ownership
// refusals are authored permanent errors and never become pending implicitly.
func transientPreparation(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrStale) {
		return false
	}
	var preparation *install.ImagePreparationError
	if errors.As(err, &preparation) {
		return preparation.Retryable(transientPreparation)
	}
	var authored *install.Error
	if errors.As(err, &authored) && authored.HTTPStatus != 0 {
		return authored.HTTPStatus == 408 || authored.HTTPStatus == 429 || authored.HTTPStatus >= 500 && authored.HTTPStatus <= 599
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		if api.ErrorFault() == smithy.FaultServer {
			return true
		}
		switch api.ErrorCode() {
		case "Throttling", "ThrottlingException", "ThrottledException", "TooManyRequestsException", "RequestLimitExceeded", "RequestThrottled", "RequestThrottledException", "SlowDown", "AccountLimitExceededException":
			return true
		}
		if api.ErrorFault() == smithy.FaultClient {
			return false
		}
	}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		status := response.HTTPStatusCode()
		// AWS also wraps send failures in ResponseError with status zero.
		// That is no HTTP response; retain the typed transport cause below.
		if status != 0 {
			return status == 408 || status == 429 || status >= 500 && status <= 599
		}
	}
	var n net.Error
	var op *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &op) || errors.As(err, &n) && (n.Timeout() || n.Temporary())
}

func preparationLaunchRejected(err error) bool {
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorFault() == smithy.FaultClient {
		return true
	}
	// Unmodeled AWS API errors may have FaultUnknown. An actual client-error
	// response still rejects this call; it does not prove earlier calls stopped.
	var response *smithyhttp.ResponseError
	return errors.As(err, &response) && response.HTTPStatusCode() >= 400 && response.HTTPStatusCode() < 500
}

func preparationPending(o *Operation, err error) bool {
	start, parse := time.Parse(time.RFC3339Nano, o.Native["prepare-start"])
	if parse != nil || time.Since(start) >= preparationBudget || !transientPreparation(err) {
		return false
	}
	o.Subphase = "Preparing review tools"
	return true
}

// These are diagnostics, never preparation authority. Private immutable ECR
// pins remain the only completion record, including across retry attempts.
type prepareDiagnostic struct {
	Operation string `json:"operation"`
	Execution string `json:"execution"`
	Key       string `json:"key"`
	Target    string `json:"target"`
	Message   string `json:"message"`
	Transient bool   `json:"transient"`
	Code      string `json:"code,omitempty"`
}

func (a *AWS) Prepare(ctx context.Context, o *Operation) (bool, error) {
	if o.Phase != "prepare" || o.Cancel || !o.canPrepare() {
		return false, ErrStale
	}
	index := 0
	if raw := o.Native["prepare-index"]; raw != "" {
		var err error
		index, err = strconv.Atoi(raw)
		if err != nil || index < 0 || index > len(install.Targets) {
			return false, errors.New("saved preparation index is invalid; inspect retained preparation diagnostics before retrying")
		}
	}
	if o.Native["prepare-start"] == "" {
		o.Native["prepare-start"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	start, err := time.Parse(time.RFC3339Nano, o.Native["prepare-start"])
	if err != nil {
		return false, err
	}
	o.Subphase = "Preparing review tools"
	// A completed verification is still honored if the previous tick crossed the
	// budget. Catalog revalidation below and the worker source check must still
	// pass before the atomic maintenance handoff.
	verify := fmt.Sprintf("prepare-verify/%d/%d", o.Attempt, nativePrepareTry(o, "prepare-verify"))
	verified := o.Native["build-ended/"+verify] == "true" && o.Native["build-status/"+verify] == "SUCCEEDED"
	if time.Since(start) >= preparationBudget && !verified {
		// Observe an already submitted final verification before declaring the
		// budget exhausted. This path cannot submit a new build.
		if o.Native["prepare-index"] != strconv.Itoa(len(install.Targets)) || o.Native["build-id/"+verify] == "" {
			return false, errPreparationExhausted
		}
		done, _, check := a.build(ctx, o, "prepare-verify")
		if check != nil {
			return false, check
		}
		if !done {
			return false, errPreparationExhausted
		}
	}
	if o.Target.Worker.Key == "" {
		ref, err := a.Catalog.CacheWorker(ctx, o.Target)
		if err != nil {
			return false, err
		}
		if ref.SHA256 != o.Target.Compatibility.WorkerSHA {
			return false, errors.New("cached target worker checksum mismatch")
		}
		o.Target.Worker = ref
		return false, a.saveEffect(ctx, o)
	}
	// Cache acquisition cannot launch preparation. Prove the held source freshly
	// before each first-build try, after any cache-only tick. Owned pending polls
	// need no controller reads; the worker repeats the proof at handoff.
	first := fmt.Sprintf("prepare-trusted/%d/%d", o.Attempt, nativePrepareTry(o, "prepare-trusted"))
	if o.ApplyStarted && index == 0 && o.Native["build-request/"+first] == "" {
		if err := a.CheckHeldSource(ctx, o); err != nil {
			return false, err
		}
	}
	for index < len(install.Targets) {
		p := install.Targets[index]
		done, _, err := a.build(ctx, o, "prepare-"+p)
		if err != nil {
			return false, err
		}
		if !done {
			return false, nil
		}
		index++
		o.Native["prepare-index"] = strconv.Itoa(index)
	}
	// Each owned task has verified its private pin. Recheck all nine in a single
	// final private-only task immediately before source/withdrawal revalidation.
	done, _, err := a.build(ctx, o, "prepare-verify")
	if err != nil || !done {
		return false, err
	}
	if _, err = a.Catalog.Revalidate(ctx, o.Target, o.Source); err != nil {
		return false, err
	}
	return true, nil
}
func (a *AWS) prepareFence(ctx context.Context, original *Operation, key, build string) error {
	st, err := a.Store.Read(ctx)
	if err != nil {
		return err
	}
	o := st.Operation
	if o == nil || o.ID != original.ID || o.Execution != original.Execution || o.Attempt != original.Attempt || o.Cancel || o.Phase != "prepare" || !o.canPrepare() || (o.Hold && (st.AdmissionOpen || st.WritersOpen)) || o.Target.Compatibility.BundleID != original.Target.Compatibility.BundleID || o.Target.Worker.SHA256 != original.Target.Worker.SHA256 || o.Native["build-fenced/"+key] != "" || o.Native["build-request/"+key] != key || o.Native["build-id/"+key] != build || build == "" {
		return ErrStale
	}
	return nil
}
func (a *AWS) runPrepare(ctx context.Context, o *Operation, mode, key string, getenv func(string) string) (result error) {
	build := getenv("CODEBUILD_BUILD_ID")
	if key != fmt.Sprintf("%s/%d/%d", mode, o.Attempt, nativePrepareTry(o, mode)) {
		return ErrStale
	}
	if getenv("MAR_EXECUTION") != o.Execution || getenv("MAR_ATTEMPT") != strconv.Itoa(o.Attempt) || o.Target.Worker.Key == "" || getenv("MAR_WORKER_KEY") != o.Target.Worker.Key || getenv("MAR_WORKER_SHA256") != o.Target.Compatibility.WorkerSHA {
		return ErrStale
	}
	fence := func() error { return a.prepareFence(ctx, o, key, build) }
	// A lost StartBuild response can leave the helper running before the next
	// controller poll discovers/persists its ID. Wait for that exact registration,
	// never accept another build or an unowned request.
	until := time.NewTimer(90 * time.Second)
	defer until.Stop()
	for {
		current, e := a.Store.Read(ctx)
		if e != nil {
			return e
		}
		live := current.Operation
		if live == nil || live.ID != o.ID || live.Execution != o.Execution || live.Attempt != o.Attempt || live.Cancel || live.Phase != "prepare" || !live.canPrepare() || (live.Hold && (current.AdmissionOpen || current.WritersOpen)) || build == "" || live.Target.Compatibility.BundleID != o.Target.Compatibility.BundleID || live.Target.Worker.SHA256 != o.Target.Worker.SHA256 || live.Native["build-fenced/"+key] != "" || live.Native["build-request/"+key] != key {
			return ErrStale
		}
		registered := live.Native["build-id/"+key]
		if registered != "" {
			if registered != build {
				return ErrStale
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-until.C:
			return errors.New("preparation build registration remained unconfirmed")
		case <-time.After(2 * time.Second):
		}
	}
	if err := fence(); err != nil {
		return err
	}
	failureCode := ""
	diagnostic := func(message string, transient bool, suffix string) error {
		if err := fence(); err != nil {
			return err
		}
		_, err := a.Cache.Write(ctx, "operations/"+o.ID+"/build/"+key+"/"+suffix+".json", prepareDiagnostic{Operation: o.ID, Execution: o.Execution, Key: key, Target: mode, Message: message, Transient: transient, Code: failureCode})
		return err
	}
	// Preserve typed failures from hydration/identity too: an explicit checksum
	// or provenance refusal must not be mistaken for an undiagnosed worker crash.
	defer func() {
		if result == nil || errors.Is(result, ErrStale) || ctx.Err() != nil {
			return
		}
		failureCode = install.NativeFailureCode(result)
		transient := install.NativeTransient(result) || transientPreparation(result)
		if write := diagnostic(errPreparationExhausted.Error(), transient, "failure"); write != nil {
			result = errors.Join(result, write)
		}
	}()
	target, err := a.Catalog.Hydrate(ctx, o.Target)
	if err != nil {
		return err
	}
	if target.Bundle.NativeRecipe != install.EmbeddedNativeRecipe().ID() {
		return errors.New("target worker native recipe mismatch")
	}
	var assets install.StackIdentity
	if o.ApplyStarted && o.heldFix() {
		_, assets, _, err = a.heldPlan(ctx, o)
	} else {
		assets, err = install.InspectIdentity(ctx, a.CFN, o.Source.AssetsStack)
		if err == nil && assets.Revision != o.Source.AssetsRevision {
			err = ErrStale
		}
	}
	if err != nil {
		return err
	}
	repository := assets.Outputs["RepositoryUri"]
	if !strings.HasPrefix(repository, fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/", o.Source.Account, o.Source.Region)) {
		return errors.New("preparation repository differs from the accepted account and region")
	}
	if err = diagnostic("Preparing review tools", false, "started"); err != nil {
		return err
	}
	// Each retry message has its own immutable key. Never replace cached bytes.
	retry := 0
	progress := func(message string) error {
		if message == "Preparing review tools" {
			return diagnostic(message, false, "resumed")
		}
		retry++
		return diagnostic(message, true, fmt.Sprintf("retry-%d", retry))
	}
	phase, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	if mode == "prepare-verify" {
		for _, p := range install.Targets {
			if err = fence(); err != nil {
				break
			}
			if err = install.VerifyPinnedImage(phase, a.Config, target.Bundle, p, repository); err != nil {
				break
			}
		}
	} else {
		p := strings.TrimPrefix(mode, "prepare-")
		err = install.PreparePinnedImage(phase, a.Config, target.Bundle, p, repository, fence, progress)
	}
	if err != nil {
		return err
	}
	if err = fence(); err != nil {
		return err
	}
	_, err = a.Cache.Write(ctx, "operations/"+o.ID+"/build/"+key+".json", map[string]string{"operation": o.ID, "image": mode, "release": target.Compatibility.BundleID})
	return err
}

// Only stop a build whose registered request and native project/environment
// prove ownership. Cancellation still waits for BatchGetBuilds BuildComplete.
func (a *AWS) stopPrepareBuild(ctx context.Context, o *Operation, key string, b cbtypes.Build) error {
	if !strings.HasPrefix(key, "prepare-") || o.Native["build-request/"+key] != key || aws.ToString(b.ProjectName) != a.Project || aws.ToString(b.Id) != o.Native["build-id/"+key] || b.Environment == nil {
		return errors.New("preparation build stop ownership is invalid")
	}
	vars := map[string]string{}
	for _, v := range b.Environment.EnvironmentVariables {
		vars[aws.ToString(v.Name)] = aws.ToString(v.Value)
	}
	if vars["MAR_OPERATION_ID"] != o.ID || vars["MAR_BUILD_KEY"] != key || vars["MAR_WORKER_SHA256"] != o.Target.Compatibility.WorkerSHA {
		return errors.New("preparation build environment ownership differs")
	}
	_, err := a.Build.StopBuild(ctx, &codebuild.StopBuildInput{Id: b.Id})
	return err
}

func (a *AWS) prepareBuildOutcome(ctx context.Context, o *Operation, key string, status cbtypes.StatusType) (bool, error) {
	transient := status == cbtypes.StatusTypeTimedOut || status == cbtypes.StatusTypeFault || status == cbtypes.StatusTypeFailed
	raw, err := a.Cache.Read(ctx, "operations/"+o.ID+"/build/"+key+"/failure.json", 4096)
	if err == nil {
		var d prepareDiagnostic
		if json.Unmarshal(raw, &d) != nil || d.Operation != o.ID || d.Execution != o.Execution || d.Key != key || d.Target != strings.Split(key, "/")[0] {
			return false, errors.New("preparation diagnostic ownership differs")
		}
		transient = d.Transient
	} else if !missingObject(err) {
		return false, err
	}
	return transient, nil
}

// Preparation has not closed service gates. Ordinary admitted reviews and their
// provision tasks are outside cancellation/retry ownership and keep running.
func (a *AWS) reconcilePreparation(ctx context.Context, o *Operation) (bool, error) {
	for field := range o.Native {
		if !strings.HasPrefix(field, "build-request/prepare-") {
			continue
		}
		key := strings.TrimPrefix(field, "build-request/")
		id := o.Native["build-id/"+key]
		if id == "" {
			if o.Native["build-fenced/"+key] != "" {
				continue
			}
			var err error
			id, err = a.findBuild(ctx, o.ID, key)
			if err != nil {
				if errors.Is(err, errBuildUnconfirmed) {
					if err = a.fenceUnregisteredPrepare(ctx, o, key); err != nil {
						return false, err
					}
					continue
				}
				return false, err
			}
			o.Native["build-id/"+key] = id
		}
		if o.Native["build-ended/"+key] == "true" {
			continue
		}
		out, err := a.Build.BatchGetBuilds(ctx, &codebuild.BatchGetBuildsInput{Ids: []string{id}})
		if err != nil {
			return false, err
		}
		if out == nil || len(out.Builds) != 1 || aws.ToString(out.Builds[0].Id) != id {
			return false, errors.New("preparation build termination is unconfirmed")
		}
		b := out.Builds[0]
		if !b.BuildComplete {
			if err = a.stopPrepareBuild(ctx, o, key, b); err != nil {
				return false, err
			}
			return false, nil
		}
		o.Native["build-ended/"+key] = "true"
		o.Native["build-status/"+key] = string(b.BuildStatus)
	}
	return true, nil
}

// This is proof of revoked helper authority, NOT proof that an unknown native
// job terminated or was never admitted. A late unregistered helper is inert:
// runPrepare and its publication fence read this exact live request before any
// catalog/base/provider access. Registered jobs always take the stop/proof path.
func (a *AWS) fenceUnregisteredPrepare(ctx context.Context, o *Operation, key string) error {
	if !strings.HasPrefix(key, "prepare-") || o.Native["build-request/"+key] != key || o.Native["build-id/"+key] != "" {
		return ErrStale
	}
	o.Native["build-fenced/"+key] = "UNREGISTERED_FENCED"
	return a.saveEffect(ctx, o)
}

func (a *AWS) retryUnregisteredPrepare(o *Operation, mode string) (bool, string, error) {
	if nativePrepareTry(o, mode) >= 3 {
		o.Subphase = ""
		return false, "", errPreparationExhausted
	}
	o.Native["prepare-try/"+mode] = strconv.Itoa(nativePrepareTry(o, mode) + 1)
	o.Subphase = "Preparing review tools"
	return false, "", nil
}
