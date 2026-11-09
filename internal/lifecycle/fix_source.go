package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// heldPlan uses controller-owned fingerprints, never cache metadata, as plan
// authority. An unapplied held target cannot replace the applied-plan anchor.
// The original inventory is read strictly: it cannot be recaptured from a
// partially changed installation.
func (a *AWS) heldPlan(ctx context.Context, o *Operation) (install.GuardedPlan, install.StackIdentity, install.StackIdentity, error) {
	var p install.GuardedPlan
	key, hash := o.Native["plan-inspected"], o.PlanHash
	if o.Native["held-fix"] == "true" || hash == "" {
		key, hash = o.Native["fix-base-key"], o.Native["fix-base-hash"]
	}
	if key == "" || hash == "" || (controllerStarted(*o) && !o.controllerFixEntry() && o.Native["fix-controller-base"] == "") {
		return p, install.StackIdentity{}, install.StackIdentity{}, errors.New("held fix requires an accepted native plan and supported controller authority")
	}
	raw, err := a.Cache.Read(ctx, key, 2<<20)
	if err != nil {
		return p, install.StackIdentity{}, install.StackIdentity{}, err
	}
	if json.Unmarshal(raw, &p) != nil || p.Hash != hash || !p.Ready || p.ChangesHash == "" {
		return p, install.StackIdentity{}, install.StackIdentity{}, errors.New("held fix accepted plan is missing or differs from controller authorization")
	}
	assets, app, err := install.ValidateReprepare(ctx, a.CFN, p)
	if err != nil {
		return p, assets, app, err
	}
	var source SourceInventory
	raw, err = a.Cache.Read(ctx, sourceKey(o), 2<<20)
	if err != nil {
		return p, assets, app, err
	}
	if json.Unmarshal(raw, &source) != nil || source.Assets.ID != o.Source.AssetsStack || source.App.ID != o.Source.AppStack || source.App.Release != o.Source.Installed || source.App.Revision != o.Source.AppRevision || source.Assets.Revision != o.Source.AssetsRevision || !install.PreservesIdentity(source.Assets, assets) || !install.PreservesIdentity(source.App, app) {
		return p, assets, app, errors.New("held fix differs from the original protected source inventory")
	}
	return p, assets, app, nil
}

// CheckHeldSource verifies the applied-plan anchor, original protected inventory
// and all six active controllers. It never repairs bindings or recovery state.
func (a *AWS) CheckHeldSource(ctx context.Context, o *Operation) error {
	if a.SSM == nil || a.Lambda == nil {
		return errors.New("held fix controller source reads are not configured")
	}
	p, _, _, err := a.heldPlan(ctx, o)
	if err != nil {
		return err
	}
	if o.controllerFixEntry() || o.Native["fix-controller-base"] != "" {
		_, err = a.controllerFixProof(ctx, o, sourceRepository(p), o.controllerFixEntry())
		return err
	}
	var controls controllerOutputs
	if err := a.parameter(ctx, "/multi-agent-reviewer/lifecycle/outputs", &controls); err != nil {
		return err
	}
	if len(controls.Controllers) != len(controllerModes) || !strings.HasPrefix(o.Source.ControllerDigest, "sha256:") || !hashPattern.MatchString(strings.TrimPrefix(o.Source.ControllerDigest, "sha256:")) {
		return errors.New("original controller bindings are incomplete")
	}
	seen := map[string]bool{}
	for name, mode := range controllerModes {
		function := controls.Controllers[name]
		if function == "" || seen[function] {
			return errors.New("original controller function identity is missing or duplicated")
		}
		seen[function] = true
		if _, err := a.sourceControllerVersion(ctx, function, mode, o.Source.ControllerDigest); err != nil {
			return err
		}
	}
	return nil
}

// sourceControllerVersion proves only the published digest, handler mode and
// unweighted alias. It does not claim historical role or environment authority.
func (a *AWS) sourceControllerVersion(ctx context.Context, function, mode, digest string) (string, error) {
	alias, err := a.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String("active")})
	if err != nil {
		return "", err
	}
	if alias == nil || !publishedVersion.MatchString(aws.ToString(alias.FunctionVersion)) {
		return "", errors.New("original active controller version is missing")
	}
	if alias.RoutingConfig != nil && len(alias.RoutingConfig.AdditionalVersionWeights) != 0 {
		return "", errors.New("original active controller alias has additional-version routing")
	}
	current, err := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: alias.FunctionVersion})
	if err != nil {
		return "", err
	}
	if current == nil || current.Code == nil || current.Configuration == nil || aws.ToString(current.Configuration.Version) != aws.ToString(alias.FunctionVersion) || current.Configuration.Environment == nil || current.Configuration.Environment.Variables["MAR_HANDLER_MODE"] != mode || !strings.HasSuffix(aws.ToString(current.Code.ResolvedImageUri), "@"+digest) {
		return "", errors.New("active controller differs from original verified digest or handler mode")
	}
	return function + ":" + aws.ToString(alias.FunctionVersion), nil
}

func (a *AWS) sourceExecution(ctx context.Context, b Binding, machine string) (string, string, error) {
	if a.SSM == nil || a.Lambda == nil {
		return "", "", errors.New("source execution reads are not configured")
	}
	identity, err := arn.Parse(machine)
	if err != nil || identity.Service != "states" || identity.Region != b.Region || identity.AccountID != b.Account || !strings.HasPrefix(b.ControllerDigest, "sha256:") || !hashPattern.MatchString(strings.TrimPrefix(b.ControllerDigest, "sha256:")) {
		return "", "", errors.New("source execution identity is invalid")
	}
	var controls controllerOutputs
	if err := a.parameter(ctx, "/multi-agent-reviewer/lifecycle/outputs", &controls); err != nil {
		return "", "", err
	}
	worker, failure := controls.Controllers["PhaseWorker"], controls.Controllers["Failure"]
	if _, err := executionFunction(worker, identity, false); err != nil {
		return "", "", err
	}
	if _, err := executionFunction(failure, identity, false); err != nil {
		return "", "", err
	}
	if worker == failure {
		return "", "", errors.New("source execution functions are duplicated")
	}
	worker, err = a.sourceControllerVersion(ctx, worker, controllerModes["PhaseWorker"], b.ControllerDigest)
	if err != nil {
		return "", "", err
	}
	failure, err = a.sourceControllerVersion(ctx, failure, controllerModes["Failure"], b.ControllerDigest)
	return worker, failure, err
}

// The single predecessor row describes an already accepted, fully applied target.
// Older rows remain diagnostics and never authorize active aliases.
func (a *AWS) controllerFixProof(ctx context.Context, o *Operation, repository string, complete bool) (failedTarget, error) {
	var base failedTarget
	if o.Native["execution-worker"] == "" || o.Native["execution-failure"] == "" {
		return base, errors.New("controller fix requires saved source execution pins")
	}
	if _, err := operationInput(o); err != nil {
		return base, err
	}
	if complete {
		base.Target, base.Progress = o.Target, o.Native
	} else {
		key := o.Native["fix-controller-base"]
		if !strings.HasPrefix(key, "failed-target/"+o.ID+"/") {
			return base, errors.New("controller predecessor reference is invalid")
		}
		if err := a.Store.get(ctx, key, &base); err != nil {
			return base, err
		}
		if base.Phase != "checks_failed" || base.Attempt >= o.Attempt {
			return base, errors.New("controller predecessor was not a completed failed-check target")
		}
	}
	if base.Progress["installed-controller-digest"] != base.Target.Compatibility.ControllerDigest || repository == "" {
		return base, errors.New("controller predecessor digest proof is missing")
	}
	var controls controllerOutputs
	if err := a.parameter(ctx, "/multi-agent-reviewer/lifecycle/outputs", &controls); err != nil {
		return base, err
	}
	if len(controls.Controllers) != len(controllerModes) {
		return base, errors.New("controller coverage is incomplete")
	}
	machine, err := arn.Parse(o.Execution)
	if err != nil {
		return base, err
	}
	seen := map[string]bool{}
	for name, mode := range controllerModes {
		prefix, function := "controller/"+name+"/", controls.Controllers[name]
		if _, err := executionFunction(function, machine, false); err != nil {
			return base, err
		}
		if seen[function] || function != o.Native[prefix+"function"] {
			return base, errors.New("controller function identity changed or duplicated")
		}
		seen[function] = true
		source, installed := o.Native[prefix+"source"], base.Progress[prefix+"installed"]
		if !publishedVersion.MatchString(source) || !publishedVersion.MatchString(installed) {
			return base, errors.New("controller source or installed numeric proof is missing")
		}
		if base.Progress[prefix+"accepted"] != "" && base.Progress[prefix+"accepted"] != installed {
			return base, errors.New("controller installed version differs from its accepted probe")
		}
		if base.Target.Compatibility.ControllerDigest != o.Source.ControllerDigest {
			if base.Progress[prefix+"accepted"] != installed {
				return base, errors.New("controller predecessor has no accepted probe")
			}
		} else if base.Progress[prefix+"accepted"] == "" && installed != source {
			return base, errors.New("unchanged predecessor is not the original source version")
		}
		if name == "PhaseWorker" && o.Native["execution-worker"] != function+":"+source || name == "Failure" && o.Native["execution-failure"] != function+":"+source {
			return base, errors.New("source execution pins differ from original controllers")
		}
		original, err := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: aws.String(source)})
		if err != nil {
			return base, err
		}
		valid := func(out *lambda.GetFunctionOutput, version, digest string) bool {
			return out != nil && out.Code != nil && out.Configuration != nil && aws.ToString(out.Configuration.Version) == version && out.Configuration.Environment != nil && out.Configuration.Environment.Variables["MAR_HANDLER_MODE"] == mode && aws.ToString(out.Configuration.Role) != "" && aws.ToString(out.Code.ResolvedImageUri) == repository+"@"+digest
		}
		if !valid(original, source, o.Source.ControllerDigest) {
			return base, errors.New("original immutable controller configuration is unavailable")
		}
		if err := a.controllerRecovery(ctx, o, name, function, prefix, true); err != nil {
			return base, err
		}
		active, err := a.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String("active")})
		if err != nil {
			return base, err
		}
		if active == nil || !exactControllerAlias(active, aws.ToString(active.FunctionVersion)) {
			return base, errors.New("active controller alias is invalid or weighted")
		}
		version, digest := aws.ToString(active.FunctionVersion), base.Target.Compatibility.ControllerDigest
		if version != installed {
			if complete || version != o.Native[prefix+"accepted"] {
				return base, errors.New("active controller is neither exact predecessor nor accepted current target")
			}
			digest = o.Target.Compatibility.ControllerDigest
		}
		current, err := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: aws.String(version)})
		if err != nil {
			return base, err
		}
		if !valid(current, version, digest) || fingerprint(current.Configuration.Environment) != fingerprint(original.Configuration.Environment) || aws.ToString(current.Configuration.Role) != aws.ToString(original.Configuration.Role) {
			return base, errors.New("active controller image, environment or role differs from retained authority")
		}
		latest, err := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function)})
		if err != nil {
			return base, err
		}
		if latest == nil || latest.Configuration == nil || latest.Code == nil || fingerprint(latest.Configuration.Environment) != fingerprint(original.Configuration.Environment) || aws.ToString(latest.Configuration.Role) != aws.ToString(original.Configuration.Role) {
			return base, errors.New("latest controller configuration drifted")
		}
		if !complete {
			if err := o.checkControllerFixLatest(base, prefix, repository, latest); err != nil {
				return base, err
			}
		}
		if complete && (string(latest.Configuration.LastUpdateStatus) != "Successful" || aws.ToString(latest.Code.ResolvedImageUri) != repository+"@"+digest) {
			return base, errors.New("controller native code update is not settled at the installed target")
		}
	}
	return base, nil
}

func exactControllerAlias(out *lambda.GetAliasOutput, version string) bool {
	return out != nil && publishedVersion.MatchString(version) && aws.ToString(out.FunctionVersion) == version && (out.RoutingConfig == nil || len(out.RoutingConfig.AdditionalVersionWeights) == 0)
}

// Check the latest native read again at the mutation boundary; a prior proof
// cannot authorize different code observed by the update's revision read.
func (o Operation) checkControllerFixLatest(base failedTarget, prefix, repository string, latest *lambda.GetFunctionOutput) error {
	image, status := aws.ToString(latest.Code.ResolvedImageUri), string(latest.Configuration.LastUpdateStatus)
	attempt, parse := strconv.Atoi(o.Native[prefix+"code-attempt"])
	owned := parse == nil && strconv.Itoa(attempt) == o.Native[prefix+"code-attempt"] && attempt > base.Attempt && attempt <= o.Attempt
	settledBase := image == repository+"@"+base.Target.Compatibility.ControllerDigest && status == "Successful"
	ownedUpdate := (image == repository+"@"+base.Target.Compatibility.ControllerDigest || image == repository+"@"+o.Target.Compatibility.ControllerDigest) && owned && (status == "Successful" || status == "InProgress" || status == "Failed")
	if !settledBase && !ownedUpdate {
		return errors.New("latest controller code or pending update has no retained predecessor or current-target ownership")
	}
	return nil
}
