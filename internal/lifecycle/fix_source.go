package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	if key == "" || hash == "" || controllerStarted(*o) {
		return p, install.StackIdentity{}, install.StackIdentity{}, errors.New("held fix requires an accepted native plan and unchanged controllers")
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

// CheckHeldSource is a read-only proof for a partial release before controller
// work begins. It verifies the applied-plan anchor, original protected inventory
// and all six active controllers; it never repairs bindings or changes recovery state.
func (a *AWS) CheckHeldSource(ctx context.Context, o *Operation) error {
	if a.SSM == nil || a.Lambda == nil {
		return errors.New("held fix controller source reads are not configured")
	}
	if _, _, _, err := a.heldPlan(ctx, o); err != nil {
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
		alias, err := a.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String("active")})
		if err != nil {
			return err
		}
		if alias == nil || aws.ToString(alias.FunctionVersion) == "" || aws.ToString(alias.FunctionVersion) == "$LATEST" {
			return errors.New("original active controller version is missing")
		}
		if alias.RoutingConfig != nil && len(alias.RoutingConfig.AdditionalVersionWeights) != 0 {
			return errors.New("original active controller alias has additional-version routing")
		}
		current, err := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: alias.FunctionVersion})
		if err != nil {
			return err
		}
		if current == nil || current.Code == nil || current.Configuration == nil || aws.ToString(current.Configuration.Version) != aws.ToString(alias.FunctionVersion) || current.Configuration.Environment == nil || current.Configuration.Environment.Variables["MAR_HANDLER_MODE"] != mode || !strings.HasSuffix(aws.ToString(current.Code.ResolvedImageUri), "@"+o.Source.ControllerDigest) {
			return errors.New("active controller differs from original verified digest or handler mode")
		}
	}
	return nil
}
