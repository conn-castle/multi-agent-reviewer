package browserinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	st "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycleruntime"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/releaseidentity"
	"strconv"
	"strings"
)

type lifecycleOutput struct {
	RecoveryURL      string `json:"recoveryURL"`
	ControllerDigest string `json:"controllerDigest"`
	URL              string `json:"url"`
	Table            string `json:"table"`
	Cache            string `json:"cache"`
	Key              string `json:"key"`
	Replay           string `json:"replay"`
}

func readLifecycle(ctx context.Context, p management.Parameters) (lifecycleOutput, error) {
	var out lifecycleOutput
	value, e := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/lifecycle/outputs")})
	if e != nil {
		return out, e
	}
	if value == nil || value.Parameter == nil || json.Unmarshal([]byte(aws.ToString(value.Parameter.Value)), &out) != nil || out.URL == "" || out.Table == "" || out.Cache == "" || out.Key == "" {
		return out, errors.New("independent lifecycle deployment outputs are invalid")
	}
	return out, nil
}
func bindLifecycle(ctx context.Context, cfg aws.Config, p management.Parameters, b install.Bundle, ready bool) error {
	controls, e := readLifecycle(ctx, p)
	if e != nil {
		return e
	}
	oauth, e := management.LoadConfig(ctx, p)
	if e != nil {
		return e
	}
	cfn := cloudformation.NewFromConfig(cfg)
	app, e := install.InspectIdentity(ctx, cfn, stackID(ctx, cfn, "MultiAgentReviewer"))
	if e != nil {
		return e
	}
	assets, e := install.InspectIdentity(ctx, cfn, stackID(ctx, cfn, "MarAssets"))
	if e != nil {
		return e
	}
	if app.Release != b.ID() || assets.Release != b.ID() {
		return errors.New("lifecycle source does not match this setup release")
	}
	appID, installation := int64(0), int64(0)
	for _, v := range app.Parameters {
		switch aws.ToString(v.ParameterKey) {
		case "GitHubAppId":
			appID, _ = strconv.ParseInt(aws.ToString(v.ParameterValue), 10, 64)
		case "GitHubInstallationId":
			installation, _ = strconv.ParseInt(aws.ToString(v.ParameterValue), 10, 64)
		}
	}
	binding := lifecycle.Binding{OwnerLogin: oauth.Owner.Login, ControllerDigest: controls.ControllerDigest, RecoveryOrigin: strings.TrimRight(controls.RecoveryURL, "/"), Setup: !ready, ReplayFunction: controls.Replay, Account: strings.Split(app.ID, ":")[4], Region: cfg.Region, OwnerID: oauth.Owner.ID, AppID: appID, InstallationID: installation, AppStack: app.ID, AssetsStack: assets.ID, AppRevision: app.Revision, AssetsRevision: assets.Revision, Origin: strings.TrimRight(controls.URL, "/"), ManagementOrigin: strings.TrimRight(app.Outputs["ManagementUrl"], "/"), WebhookOrigin: strings.TrimRight(app.Outputs["WebhookUrl"], "/"), Installed: b.ID(), Version: b.Version, AppTable: app.Outputs["ManagementAuthTable"]}
	store := lifecycle.Store{API: dynamodb.NewFromConfig(cfg), Table: controls.Table}
	if ready {
		prior, e := store.Read(ctx)
		if e != nil {
			return e
		}
		if prior.Binding.AppStack != binding.AppStack || prior.Binding.OwnerID != binding.OwnerID || prior.Binding.AppID != binding.AppID || prior.Binding.InstallationID != binding.InstallationID || prior.Binding.ManagementOrigin == "" || prior.Binding.ManagementOrigin != binding.ManagementOrigin || prior.Binding.WebhookOrigin == "" || prior.Binding.WebhookOrigin != binding.WebhookOrigin || prior.Binding.AppTable == "" || prior.Binding.AppTable != binding.AppTable {
			return errors.New("lifecycle initial binding changed before setup completion")
		}
		if !prior.Binding.Setup {
			binding.Schema = prior.Binding.Schema
			binding.ControllerDigest = prior.Binding.ControllerDigest
			if binding.Schema == "" || binding != prior.Binding {
				return errors.New("retained completed lifecycle binding does not match this setup")
			}
			return nil
		}
		if prior.Operation != nil {
			return errors.New("lifecycle operation changed before setup completion")
		}
		cache := lifecycle.Cache{API: s3.NewFromConfig(cfg), Bucket: controls.Cache, KeyARN: controls.Key, Account: binding.Account}
		key := app.Outputs["LifecycleSchemaReceipt"]
		if key == "" {
			return errors.New("fresh installation has no confirmed schema receipt")
		}
		raw, e := cache.Read(ctx, key, 16<<20)
		if e != nil {
			return e
		}
		var receipt lifecycle.SQLReceipt
		if json.Unmarshal(raw, &receipt) != nil || receipt.Baseline.Schema == "" {
			return errors.New("fresh installation schema/fixture verification is incomplete")
		}
		binding.Schema = receipt.Baseline.Schema

		next := prior
		next.Binding = binding
		next.AdmissionOpen = true
		next.WritersOpen = true
		next.AdmissionEpoch = 1
		return store.Save(ctx, prior, next)
	}
	prior, e := store.Read(ctx)
	if e == nil && !prior.Binding.Setup {
		// A GitHub retry must only validate completed setup. Keep the verified
		// schema and controller pin, and never rewrite gates or operation history.
		binding.Setup = false
		binding.Schema = prior.Binding.Schema
		binding.ControllerDigest = prior.Binding.ControllerDigest
		if binding.Schema == "" || binding != prior.Binding {
			return errors.New("retained completed lifecycle binding does not match this setup")
		}
	} else {
		if e != nil && !errors.Is(e, lifecycle.ErrMissing) {
			return e
		}
		if e = store.Initialize(ctx, binding); e != nil {
			return e
		}
	}
	record := lifecycleruntime.OAuth{ConfigParameter: management.ConfigParameter, Config: management.Config{Owner: oauth.Owner}, Origin: binding.Origin, Generation: oauth.Generation}
	raw, _ := json.Marshal(record)
	_, e = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String("/multi-agent-reviewer/lifecycle/oauth"), Value: aws.String(string(raw)), Type: st.ParameterTypeSecureString, Overwrite: aws.Bool(false)})
	var exists *st.ParameterAlreadyExists
	if errors.As(e, &exists) {
		out, read := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/lifecycle/oauth"), WithDecryption: aws.Bool(true)})
		if read != nil {
			return read
		}
		if out == nil || out.Parameter == nil || aws.ToString(out.Parameter.Value) != string(raw) {
			return errors.New("retained lifecycle OAuth belongs to another binding")
		}
		return nil
	}
	return e
}
func stackID(ctx context.Context, cfn *cloudformation.Client, name string) string {
	out, e := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	if e != nil || out == nil || len(out.Stacks) != 1 {
		return ""
	}
	return aws.ToString(out.Stacks[0].StackId)
}

func reportLifecycle(ctx context.Context, cfg aws.Config, p management.Parameters, connection *management.LicenseConnection) error {
	controls, e := readLifecycle(ctx, p)
	if e != nil {
		return e
	}
	a := lifecycle.NewAWS(cfg, func(key string) string {
		switch key {
		case "MAR_LIFECYCLE_TABLE":
			return controls.Table
		case "MAR_LIFECYCLE_CACHE":
			return controls.Cache
		case "MAR_LIFECYCLE_KEY":
			return controls.Key
		case "MAR_AWS_ACCOUNT":
			return ""
		case "MAR_CATALOG_URL":
			return licensing.Origin + "/api/releases"
		}
		return ""
	})
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	a.Cache.Account = st.Binding.Account
	a.Catalog.Cache.Account = st.Binding.Account
	native, e := cloudformation.NewFromConfig(cfg).DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewerLifecycle")})
	if e != nil {
		return fmt.Errorf("read independent lifecycle controls for setup reporting: %w", e)
	}
	if native == nil || len(native.Stacks) != 1 {
		return errors.New("setup reporting lifecycle stack is missing or ambiguous")
	}
	retained := native.Stacks[0]
	managed := false
	for _, tag := range retained.Tags {
		if aws.ToString(tag.Key) == "mar:managed-by" && aws.ToString(tag.Value) == "mar" {
			managed = true
		}
	}
	outputs := map[string]string{}
	for _, output := range retained.Outputs {
		outputs[aws.ToString(output.OutputKey)] = aws.ToString(output.OutputValue)
	}
	release, identityErr := releaseidentity.Read(retained.Parameters)
	if identityErr != nil || !managed || !strings.HasPrefix(aws.ToString(retained.StackId), "arn:aws:cloudformation:"+cfg.Region+":"+st.Binding.Account+":stack/MultiAgentReviewerLifecycle/") || outputs["ReleaseID"] != release || outputs["LifecycleTable"] != controls.Table || outputs["LifecycleCache"] != controls.Cache || outputs["LifecycleKey"] != controls.Key {
		return errors.New("setup reporting lifecycle identity differs from the retained controls")
	}
	if retained.StackStatus != "CREATE_COMPLETE" && retained.StackStatus != "UPDATE_COMPLETE" && retained.StackStatus != "UPDATE_ROLLBACK_COMPLETE" {
		return errors.New("setup reporting lifecycle stack has not settled")
	}
	catalogs := 0
	for _, parameter := range retained.Parameters {
		if aws.ToString(parameter.ParameterKey) == "CatalogURL" {
			catalogs++
			if catalogs > 1 || aws.ToString(parameter.ParameterValue) == "" {
				return errors.New("setup reporting lifecycle CatalogURL is empty or ambiguous")
			}
			a.Catalog.URL = aws.ToString(parameter.ParameterValue)
		}
	}
	summary, e := a.Summary(ctx)
	if e != nil {
		return e
	}
	installed, e := (githubonboarding.Client{}).InstallationCheck(p, st.Binding.AppID, st.Binding.InstallationID)(ctx)
	if e != nil {
		return e
	}
	if !summary.AdmissionOpen || summary.Blocker != "" {
		return connection.ReportDetails(ctx, installed.Account)
	}
	return connection.ReportDetails(ctx, installed.Account, licensing.UpdateDetails{LifecycleURL: summary.URL, InstalledVersion: summary.Installed, AvailableVersion: summary.Available, VersionChecked: summary.Checked})
}
