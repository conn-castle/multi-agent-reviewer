package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lt "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

var controllerModes = map[string]string{"ControlHTTP": "lifecycle-http", "PhaseWorker": "lifecycle-worker", "Failure": "lifecycle-failure", "Expiry": "lifecycle-expiry", "Replay": "lifecycle-replay", "ConfigurationCopy": "lifecycle-configuration"}

type controllerOutputs struct {
	Controllers map[string]string `json:"controllers"`
}

// UpgradeController changes code only within the retained protocol-1 resources.
// Old immutable versions, roles, URLs and storage survive. Recovery stays on the
// source verified version until the next qualified operation; no CFN or setup
// record is repinned. Each effect is registered before the native API call.
func (a *AWS) UpgradeController(ctx context.Context, o *Operation, repository string) (bool, error) {
	var controls controllerOutputs
	if e := a.parameter(ctx, "/multi-agent-reviewer/lifecycle/outputs", &controls); e != nil {
		return false, e
	}
	if len(controls.Controllers) != 6 || repository == "" {
		return false, errors.New("retained controller code bindings are incomplete")
	}
	names := make([]string, 0, len(controls.Controllers))
	for name := range controls.Controllers {
		names = append(names, name)
	}
	sort.Strings(names)
	expected := repository + "@" + o.Target.Compatibility.ControllerDigest
	for _, name := range names {
		function := controls.Controllers[name]
		mode, known := controllerModes[name]
		if !known {
			return false, errors.New("unsupported retained controller resource")
		}
		active, e := a.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String("active")})
		if e != nil {
			return false, e
		}
		if active == nil || active.FunctionVersion == nil {
			return false, errors.New("active controller version is missing")
		}
		current, e := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: active.FunctionVersion})
		if e != nil {
			return false, e
		}
		if current == nil || current.Code == nil || current.Configuration == nil {
			return false, errors.New("immutable controller code identity is missing")
		}
		if current.Configuration.Environment == nil || current.Configuration.Environment.Variables["MAR_HANDLER_MODE"] != mode {
			return false, errors.New("verified controller mode binding changed")
		}
		prefix := "controller/" + name + "/"
		if o.Native[prefix+"source"] == "" {
			if !strings.HasSuffix(aws.ToString(current.Code.ResolvedImageUri), "@"+o.Source.ControllerDigest) {
				return false, fmt.Errorf("controller %s differs from the last verified source pin", name)
			}
			o.Native[prefix+"source"] = aws.ToString(active.FunctionVersion)
			o.Native[prefix+"function"] = function
			if e = a.saveEffect(ctx, o); e != nil {
				return false, e
			}
			return false, nil
		}
		if aws.ToString(current.Code.ResolvedImageUri) == expected {
			if o.Source.ControllerDigest != o.Target.Compatibility.ControllerDigest && o.Native[prefix+"accepted"] != aws.ToString(active.FunctionVersion) {
				return false, errors.New("active controller moved without this operation's accepted probe")
			}
			o.Native[prefix+"installed"] = aws.ToString(active.FunctionVersion)
			continue
		}
		if aws.ToString(active.FunctionVersion) != o.Native[prefix+"source"] {
			return false, errors.New("controller alias changed outside this operation")
		}
		latest, e := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function)})
		if e != nil {
			return false, e
		}
		if latest == nil || latest.Configuration == nil || latest.Code == nil {
			return false, errors.New("controller update native state is empty")
		}
		cfg := latest.Configuration
		if fingerprint(cfg.Environment) != fingerprint(current.Configuration.Environment) || aws.ToString(cfg.Role) != aws.ToString(current.Configuration.Role) {
			return false, errors.New("controller environment or execution role drifted outside the verified version")
		}
		if cfg.LastUpdateStatus == lt.LastUpdateStatusInProgress {
			return false, nil
		}
		attempt := strconv.Itoa(o.Attempt)
		if cfg.LastUpdateStatus == lt.LastUpdateStatusFailed && o.Native[prefix+"code-attempt"] == attempt {
			return false, fmt.Errorf("controller %s code update failed; inspect Lambda update diagnostics before Resume update", name)
		}
		if aws.ToString(latest.Code.ResolvedImageUri) != expected || cfg.LastUpdateStatus == lt.LastUpdateStatusFailed {
			o.Native[prefix+"code-attempt"] = attempt
			if e = a.saveEffect(ctx, o); e != nil {
				return false, e
			}
			_, e = a.Lambda.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(function), ImageUri: aws.String(expected), RevisionId: cfg.RevisionId})
			return false, e
		}
		// Reconcile publishing by immutable code/config identity, including a lost
		// PublishVersion response. Never switch to arbitrary $LATEST.
		version := ""
		in := &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(function)}
		for {
			out, e := a.Lambda.ListVersionsByFunction(ctx, in)
			if e != nil {
				return false, e
			}
			if out == nil {
				return false, errors.New("controller version inventory is empty")
			}
			for _, v := range out.Versions {
				if aws.ToString(v.Version) != "$LATEST" && aws.ToString(v.CodeSha256) == aws.ToString(cfg.CodeSha256) && fingerprint(v.Environment) == fingerprint(cfg.Environment) {
					version = aws.ToString(v.Version)
				}
			}
			if aws.ToString(out.NextMarker) == "" {
				break
			}
			in.Marker = out.NextMarker
		}
		if version == "" {
			o.Native[prefix+"publish-sha"] = aws.ToString(cfg.CodeSha256)
			if e = a.saveEffect(ctx, o); e != nil {
				return false, e
			}
			out, e := a.Lambda.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(function), CodeSha256: cfg.CodeSha256, RevisionId: cfg.RevisionId, Description: aws.String("Qualified MAR update " + o.ID)})
			if e != nil {
				return false, e
			}
			if out == nil || aws.ToString(out.Version) == "" {
				return false, errors.New("controller publication returned no immutable version")
			}
			return false, nil
		}
		published, e := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: aws.String(version)})
		if e != nil {
			return false, e
		}
		if published == nil || published.Code == nil || aws.ToString(published.Code.ResolvedImageUri) != expected {
			return false, errors.New("published controller differs from accepted digest")
		}
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(function), Qualifier: aws.String(version), Payload: mustJSON(map[string]string{"operation": "controller-probe", "id": o.ID})})
		if e != nil {
			return false, e
		}
		var proof struct{ Protocol, Operation, Mode string }
		if out == nil || out.FunctionError != nil || json.Unmarshal(out.Payload, &proof) != nil || proof.Protocol != Protocol || proof.Operation != o.ID || proof.Mode != mode {
			return false, fmt.Errorf("new controller %s failed its held-operation probe; last verified recovery remains available", name)
		}
		recovery, e := a.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String("recovery")})
		if e != nil {
			return false, e
		}
		if recovery == nil {
			return false, errors.New("last verified recovery alias is missing")
		}
		if aws.ToString(recovery.FunctionVersion) != o.Native[prefix+"source"] {
			if _, e = a.Lambda.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(function), Name: aws.String("recovery"), FunctionVersion: aws.String(o.Native[prefix+"source"]), RevisionId: recovery.RevisionId}); e != nil {
				return false, e
			}
		}
		o.Native[prefix+"accepted"] = version
		if e = a.saveEffect(ctx, o); e != nil {
			return false, e
		}
		_, e = a.Lambda.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(function), Name: aws.String("active"), FunctionVersion: aws.String(version), RevisionId: active.RevisionId})
		return false, e
	}
	o.Native["installed-controller-digest"] = o.Target.Compatibility.ControllerDigest
	return true, nil
}
func (a *AWS) VerifyController(ctx context.Context, o *Operation) error {
	if o.Native["installed-controller-digest"] != o.Target.Compatibility.ControllerDigest {
		return errors.New("target controller digest has not been applied")
	}
	count := 0
	for key, function := range o.Native {
		if !strings.HasPrefix(key, "controller/") || !strings.HasSuffix(key, "/function") {
			continue
		}
		prefix := strings.TrimSuffix(key, "function")
		out, e := a.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function), Qualifier: aws.String("active")})
		if e != nil {
			return e
		}
		if out == nil || out.Code == nil || out.Configuration == nil || !strings.HasSuffix(aws.ToString(out.Code.ResolvedImageUri), "@"+o.Target.Compatibility.ControllerDigest) || aws.ToString(out.Configuration.Version) != o.Native[prefix+"installed"] {
			return errors.New("active controller changed before verification")
		}
		count++
	}
	if count != 6 {
		return errors.New("controller code verification coverage is incomplete")
	}
	return nil
}
