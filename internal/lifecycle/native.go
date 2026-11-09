package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	cbtypes "github.com/aws/aws-sdk-go-v2/service/codebuild/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdtypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type AWS struct {
	Config                         aws.Config
	Store                          Store
	Cache                          Cache
	Catalog                        Catalog
	CFN                            *cloudformation.Client
	Dynamo                         *dynamodb.Client
	S3                             *s3.Client
	SSM                            *ssm.Client
	SFN                            *sfn.Client
	ECS                            *ecs.Client
	Build                          *codebuild.Client
	Lambda                         *lambda.Client
	Backups                        Backups
	Project, ConfigurationFunction string
	DeploymentRole                 string
	ExecutionRouting               string
}

func NewAWS(cfg aws.Config, getenv func(string) string) *AWS {
	d := dynamodb.NewFromConfig(cfg)
	s := s3.NewFromConfig(cfg)
	cache := Cache{API: s, Bucket: getenv("MAR_LIFECYCLE_CACHE"), Account: getenv("MAR_AWS_ACCOUNT"), KeyARN: getenv("MAR_LIFECYCLE_KEY")}
	a := &AWS{Config: cfg, Store: Store{API: d, Table: getenv("MAR_LIFECYCLE_TABLE")}, Cache: cache, Catalog: Catalog{URL: getenv("MAR_CATALOG_URL"), Cache: cache}, CFN: cloudformation.NewFromConfig(cfg), Dynamo: d, S3: s, SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), Build: codebuild.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), ExecutionRouting: getenv("MAR_LIFECYCLE_EXECUTION_ROUTING"), DeploymentRole: getenv("MAR_DEPLOYMENT_ROLE"), Project: getenv("MAR_LIFECYCLE_BUILD"), ConfigurationFunction: getenv("MAR_CONFIGURATION_FUNCTION")}
	a.Backups = Backups{AWS: backup.NewFromConfig(cfg), RDS: rds.NewFromConfig(cfg), Dynamo: d, Vault: getenv("MAR_LIFECYCLE_VAULT"), Role: getenv("MAR_BACKUP_ROLE"), KeyARN: cache.KeyARN}
	return a
}
func (a *AWS) Controller(machine string) Controller {
	c := Controller{Store: a.Store, SFN: a.SFN, Machine: machine, CheckSource: a.CheckSource, CheckHeldSource: a.CheckHeldSource, FixTarget: a.ReviewFix, CheckFixNative: a.fixNativeReady}
	if a.ExecutionRouting != "" {
		c.ResolveExecution = func(ctx context.Context, b Binding) (string, string, error) {
			if a.ExecutionRouting != "v1" {
				return "", "", errors.New("unsupported lifecycle execution routing capability")
			}
			return a.sourceExecution(ctx, b, machine)
		}
	}
	return c
}
func (a *AWS) CheckSource(ctx context.Context, b Binding) error {
	app, e := install.InspectIdentity(ctx, a.CFN, b.AppStack)
	if e != nil {
		return e
	}
	assets, e := install.InspectIdentity(ctx, a.CFN, b.AssetsStack)
	if e != nil {
		return e
	}
	if app.Release != b.Installed || app.Revision != b.AppRevision || assets.Revision != b.AssetsRevision || strings.TrimRight(app.Outputs["ManagementUrl"], "/") != b.ManagementOrigin || strings.TrimRight(app.Outputs["WebhookUrl"], "/") != b.WebhookOrigin {
		return ErrStale
	}
	return nil
}
func (a *AWS) saveEffect(ctx context.Context, o *Operation) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	if st.Operation == nil || st.Operation.ID != o.ID || st.Operation.Execution != o.Execution || st.Operation.Cancel != o.Cancel || st.Operation.Phase != o.Phase || (o.PersistedRevision > 0 && st.Revision != o.PersistedRevision) {
		return ErrStale
	}
	next := st
	next.Operation = o
	if e = a.Store.Save(ctx, st, next); e != nil {
		return e
	}
	o.PersistedRevision = st.Revision + 1
	return nil
}
func (a *AWS) Drain(ctx context.Context, st State) (bool, error) {
	writers, e := a.Store.Barrier().Writers(ctx)
	if e != nil {
		return false, e
	}
	pending := false
	for _, w := range writers {
		if w.LaunchState == "prepared" {
			if e = a.Store.Barrier().RejectPrepared(ctx, w); e != nil {
				return false, e
			}
			continue
		}
		switch w.Kind {
		case "lambda":
			if time.Now().Unix() < w.NotBefore {
				pending = true
				continue
			}
		case "sfn":
			done, e := a.executionTerminated(ctx, w.Native)
			if e != nil {
				if w.LaunchState == "pending" || w.LaunchState == "uncertain" {
					return false, fmt.Errorf("Native workflow launch is unconfirmed (%s). Inspect registration %s and its retained exact launch_request in lifecycle-writer storage, then reconcile authoritative AWS launch/termination evidence. Missing execution history does not prove no launch.", w.Native, w.ID)
				}
				return false, e
			}
			if !done {
				pending = true
				continue
			}
		case "ecs":
			done, e := a.taskStopped(ctx, w.Native)
			if e != nil {
				return false, e
			}
			if !done {
				pending = true
				continue
			}
		case "ecs-request":
			id := w.TaskARN
			if id == "" {
				id, e = a.findSQL(ctx, SQLTask{Cluster: w.Native, Definition: w.Definition}, w.Token)
				if e != nil {
					if w.LaunchState == "pending" || w.LaunchState == "uncertain" {
						return false, fmt.Errorf("Native task launch is unconfirmed. Inspect registration %s and its retained exact launch_request in lifecycle-writer storage, then reconcile authoritative ECS launch/stop evidence. An empty task listing does not prove no launch.", w.ID)
					}
					return false, e
				}
			}
			done, e := a.taskStopped(ctx, id)
			if e != nil {
				return false, e
			}
			if !done {
				pending = true
				continue
			}
		default:
			return false, fmt.Errorf("unknown durable writer kind %q", w.Kind)
		}
		if e = a.Store.Barrier().Finish(ctx, w.ID); e != nil {
			return false, e
		}
	}
	return !pending, nil
}
func (a *AWS) taskStopped(ctx context.Context, arn string) (bool, error) {
	if _, ok, e := a.receipt(ctx, arn); e != nil || ok {
		return ok, e
	}

	cluster := os.Getenv("MAR_LIFECYCLE_CLUSTER")
	if cluster == "" {
		var hosted struct {
			Cluster string `json:"clusterName"`
		}
		if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &hosted); e != nil {
			return false, e
		}
		cluster = hosted.Cluster
	}
	_, done, e := a.stoppedTask(ctx, cluster, arn)
	return done, e
}
func (a *AWS) parameter(ctx context.Context, name string, v any) error {
	out, e := a.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name)})
	if e != nil {
		return e
	}
	if out == nil || out.Parameter == nil || json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), v) != nil {
		return errors.New("lifecycle operational output is malformed")
	}
	return nil
}

type SourceInventory struct {
	App            install.StackIdentity      `json:"app"`
	Assets         install.StackIdentity      `json:"assets"`
	Resources      []BackupResource           `json:"resources"`
	Parameters     []string                   `json:"parameters"`
	Secrets        []string                   `json:"secrets"`
	Bucket         string                     `json:"bucket"`
	Table          string                     `json:"table"`
	EFS            SQLTask                    `json:"efs"`
	SQL            SQLTask                    `json:"sql"`
	AppTemplate    string                     `json:"app_template"`
	AssetsTemplate string                     `json:"assets_template"`
	Configuration  map[string]json.RawMessage `json:"configuration"`
}
type SQLTask struct {
	Cluster, Definition     string
	Subnets, SecurityGroups []string
}

func (a *AWS) inventory(ctx context.Context, o *Operation) (SourceInventory, error) {
	var source SourceInventory
	key := sourceKey(o)
	if raw, e := a.Cache.Read(ctx, key, 2<<20); e == nil {
		if json.Unmarshal(raw, &source) != nil {
			return source, errors.New("source inventory is invalid")
		}
		return source, nil
	} else {
		var missing interface{ ErrorCode() string }
		if !errors.As(e, &missing) || missing.ErrorCode() != "NoSuchKey" {
			return source, e
		}
	}
	if o.ApplyStarted {
		return source, errors.New("original source inventory is missing after release changes; preserve backup holds")
	}
	var e error
	source.App, e = install.InspectIdentity(ctx, a.CFN, o.Source.AppStack)
	if e != nil {
		return source, e
	}
	source.Assets, e = install.InspectIdentity(ctx, a.CFN, o.Source.AssetsStack)
	if e != nil {
		return source, e
	}
	if source.App.Revision != o.Source.AppRevision || source.Assets.Revision != o.Source.AssetsRevision || source.App.Release != o.Source.Installed {
		return source, ErrStale
	}
	source.Configuration = map[string]json.RawMessage{}
	for _, name := range []string{"/multi-agent-reviewer/hosted/outputs", "/multi-agent-reviewer/hosted/deployment", "/multi-agent-reviewer/management/outputs"} {
		var value json.RawMessage
		if e = a.parameter(ctx, name, &value); e != nil {
			return source, e
		}
		source.Configuration[name] = value
	}
	for _, v := range []struct {
		id    string
		value *string
	}{{source.App.ID, &source.AppTemplate}, {source.Assets.ID, &source.AssetsTemplate}} {
		template, e := a.CFN.GetTemplate(ctx, &cloudformation.GetTemplateInput{StackName: aws.String(v.id)})
		if e != nil {
			return source, e
		}
		if template == nil || template.TemplateBody == nil {
			return source, errors.New("source recovery template is missing")
		}
		*v.value = *template.TemplateBody
	}
	source.Bucket = source.Assets.Outputs["Bucket"]
	source.Table = source.App.Outputs["ManagementAuthTable"]
	for _, identity := range []install.StackIdentity{source.App, source.Assets} {
		for logical, physical := range identity.Resources {
			parts := strings.SplitN(logical, "|", 2)
			if len(parts) != 2 {
				return source, errors.New("owned resource inventory is malformed")
			}
			kind, arn := parts[1], ""
			r := BackupResource{Name: physical}
			switch kind {
			case "AWS::RDS::DBCluster":
				r.Kind = "aurora"
				arn = fmt.Sprintf("arn:aws:rds:%s:%s:cluster:%s", o.Source.Region, o.Source.Account, physical)
			case "AWS::DynamoDB::Table":
				r.Kind = "dynamodb"
				arn = fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s", o.Source.Region, o.Source.Account, physical)
			case "AWS::EFS::FileSystem":
				r.Kind = "efs"
				arn = fmt.Sprintf("arn:aws:elasticfilesystem:%s:%s:file-system/%s", o.Source.Region, o.Source.Account, physical)
			case "AWS::S3::Bucket":
				r.Kind = "s3"
				arn = "arn:aws:s3:::" + physical
			case "AWS::SecretsManager::Secret":
				source.Secrets = append(source.Secrets, physical)
			}
			if arn != "" {
				r.Source = arn
				source.Resources = append(source.Resources, r)
			}
		}
	}
	// DescribeParameters discovers names/versions only; values are read solely
	// by the separately scoped configuration-copy task.
	input := &ssm.DescribeParametersInput{ParameterFilters: []ssmtypes.ParameterStringFilter{{Key: aws.String("Name"), Option: aws.String("BeginsWith"), Values: []string{"/multi-agent-reviewer/"}}}}
	for {
		out, err := a.SSM.DescribeParameters(ctx, input)
		if err != nil {
			return source, err
		}
		for _, p := range out.Parameters {
			name := aws.ToString(p.Name)
			skip := false
			for _, prefix := range []string{"/multi-agent-reviewer/setup/", "/multi-agent-reviewer/lifecycle/", "/multi-agent-reviewer/github-app/onboarding/", "/multi-agent-reviewer/auth-handoff/", "/multi-agent-reviewer/hosted/", "/multi-agent-reviewer/deployment", "/multi-agent-reviewer/management/outputs"} {
				skip = skip || strings.HasPrefix(name, prefix)
			}
			if !skip {
				source.Parameters = append(source.Parameters, name)
			}
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		input.NextToken = out.NextToken
	}
	var hosted struct {
		SQL SQLTask `json:"lifecycleSQL"`
		EFS SQLTask `json:"lifecycleEFS"`
	}
	if e = a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &hosted); e != nil {
		return source, e
	}
	source.SQL = hosted.SQL
	source.EFS = hosted.EFS
	sort.Strings(source.Parameters)
	sort.Strings(source.Secrets)
	sort.Slice(source.Resources, func(i, j int) bool { return source.Resources[i].Source < source.Resources[j].Source })
	if source.Bucket == "" || source.Table == "" || source.SQL.Definition == "" || source.EFS.Definition == "" {
		return source, errors.New("owned storage/SQL helper bindings are incomplete")
	}
	_, e = a.Cache.Write(ctx, key, source)
	return source, e
}
func (a *AWS) Backup(ctx context.Context, o *Operation) (bool, error) {
	source, e := a.inventory(ctx, o)
	if e != nil {
		return false, e
	}
	if o.Target.Worker.Key == "" {
		return false, errors.New("target worker was not cached before maintenance")
	}
	if o.Backup == nil {
		backupID := fingerprint(fmt.Sprintf("%s/backup/%d", o.ID, o.Attempt))
		m := NewBackup(*o, source.Resources, time.Now().UTC())
		m.ID = backupID
		o.Backup = &m
		pending, e := a.Store.Pending(ctx)
		if e != nil {
			return false, e
		}
		o.Backup.QueueWatermark = fingerprint(pending)
		o.Backup.SourceKey = sourceKey(o)
		return false, a.saveEffect(ctx, o)
	}
	// SQL and storage are frozen behind the closed writer barrier before a
	// native recovery copy is started. Lifecycle intents remain outside snapshots.
	if o.BaselineKey == "" {
		done, key, e := a.sql(ctx, o, source.SQL, "baseline")
		if e != nil || !done {
			return false, e
		}
		o.BaselineKey = key
		o.Backup.BaselineKey = key
		return false, nil
	}
	if o.Native["efs-baseline"] == "" {
		done, key, e := a.sql(ctx, o, source.EFS, "efs-baseline")
		if e != nil || !done {
			return false, e
		}
		o.Native["efs-baseline"] = key
		o.Backup.CredentialKey = key
		return false, nil
	}
	if o.Backup.InventoryKey == "" {
		page, _ := strconv.Atoi(o.Native["inventory-page"])
		done, key, e := a.build(ctx, o, "inventory-"+strconv.Itoa(page))
		if e != nil || !done {
			return false, e
		}
		raw, e := a.Cache.Read(ctx, key, 16<<20)
		if e != nil {
			return false, e
		}
		var proof InventoryPage
		if json.Unmarshal(raw, &proof) != nil {
			return false, errors.New("inventory receipt is malformed")
		}
		if !proof.Finished {
			o.Native["inventory-page"] = strconv.Itoa(proof.Page + 1)
			o.Native["inventory-key-marker"] = proof.NextKey
			o.Native["inventory-version-marker"] = proof.NextVersion
			return false, nil
		}
		o.Backup.InventoryKey = key
		return false, nil
	}
	if o.Backup.ConfigurationKey == "" {
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(a.ConfigurationFunction), Payload: mustJSON(Tick{Operation: o.ID, Execution: o.Execution})})
		if e != nil {
			return false, e
		}
		if out == nil || out.FunctionError != nil {
			return false, errors.New("encrypted configuration-copy task failed; inspect its customer logs")
		}
		var receipt struct {
			Key string `json:"key"`
		}
		if json.Unmarshal(out.Payload, &receipt) != nil || receipt.Key == "" {
			return false, errors.New("configuration-copy task returned no receipt")
		}
		o.Backup.ConfigurationKey = receipt.Key
		return false, nil
	}
	b := a.Backups
	b.BeforeEffect = func(ctx context.Context, m *Backup) error { o.Backup = m; return a.saveEffect(ctx, o) }
	for i, r := range o.Backup.Resources {
		if r.Superseded {
			continue
		}
		if r.Status == "COMPLETED" || r.Status == "available" || r.Status == "AVAILABLE" {
			continue
		}
		done, e := b.Step(ctx, o.Backup, i)
		if e != nil {
			return false, e
		}
		if !done {
			return false, nil
		}
		return false, nil
	}
	o.Backup.Complete = true
	if e = o.Backup.Usable(); e != nil {
		return false, e
	}
	_, e = a.Cache.Write(ctx, "operations/"+o.ID+"/backups/"+o.Backup.ID+".json", o.Backup)
	return e == nil, e
}

// planTemplates binds CloudFormation to service-selected immutable versions of
// independently verified bundle bytes, including on same-target resume.
func (a *AWS) planTemplates(ctx context.Context, o *Operation, b install.Bundle, phase string) (string, string, error) {
	locations := []string{}
	for _, template := range []struct {
		name string
		raw  []byte
	}{{"assets", b.AssetsTemplate}, {"application", b.ApplicationTemplate}} {
		key := fmt.Sprintf("operations/%s/templates/%s-%d-%s.json", o.ID, phase, o.Attempt, template.name)
		ref, version, e := a.Cache.putBytesVersion(ctx, key, template.raw)
		if e != nil {
			return "", "", e
		}
		if version == "" || version == "null" {
			return "", "", errors.New("lifecycle template cache requires a non-null S3 version ID")
		}
		location := url.URL{Scheme: "https", Host: fmt.Sprintf("%s.s3.%s.amazonaws.com", a.Cache.Bucket, o.Source.Region), Path: "/" + ref.Key, RawQuery: url.Values{"versionId": {version}}.Encode()}
		locations = append(locations, location.String())
	}
	return locations[0], locations[1], nil
}

func (a *AWS) Plan(ctx context.Context, o *Operation) (bool, error) {
	if o.ApplyStarted && !o.heldFix() {
		return false, ErrStale
	}
	target, e := a.Catalog.Revalidate(ctx, o.Target, o.Source)
	if e != nil {
		return false, e
	}
	if o.Native["plan-prepared"] == "" {
		assetsURL, appURL, e := a.planTemplates(ctx, o, target.Bundle, "plan")
		if e != nil {
			return false, e
		}
		var p install.GuardedPlan
		if o.ApplyStarted && o.heldFix() {
			old, assets, app, err := a.heldPlan(ctx, o)
			if err != nil {
				return false, err
			}
			p, e = install.PrepareGuarded(ctx, a.CFN, target.Bundle, fingerprint(fmt.Sprintf("%s/plan/%d", o.ID, o.Attempt)), assets, app, assetsURL, appURL, old.Role)
		} else {
			source, err := a.inventory(ctx, o)
			if err != nil {
				return false, err
			}
			p, e = install.PrepareGuarded(ctx, a.CFN, target.Bundle, fingerprint(fmt.Sprintf("%s/plan/%d", o.ID, o.Attempt)), source.Assets, source.App, assetsURL, appURL, a.DeploymentRole)
		}
		if e != nil {
			return false, e
		}
		key, e := a.Cache.Write(ctx, fmt.Sprintf("operations/%s/plan-%d-prepared.json", o.ID, o.Attempt), p)
		if e != nil {
			return false, e
		}
		o.Native["plan-prepared"] = key
		o.Native["plan-prepared-hash"] = p.Hash
		return false, nil
	}
	var p install.GuardedPlan
	raw, e := a.Cache.Read(ctx, o.Native["plan-prepared"], 2<<20)
	if e != nil {
		return false, e
	}
	if json.Unmarshal(raw, &p) != nil {
		return false, errors.New("retained plan is invalid")
	}
	// Cache metadata proves transport integrity; only controller state authorizes
	// the exact prepared plan produced in the earlier worker tick.
	if o.Native["plan-prepared-hash"] == "" || p.Hash != o.Native["plan-prepared-hash"] {
		return false, errors.New("retained prepared plan lacks or differs from controller authorization; owner must use retry-plan")
	}
	ready, e := install.InspectGuarded(ctx, a.CFN, &p)
	if e != nil || !ready {
		return false, e
	}
	key, e := a.Cache.Write(ctx, fmt.Sprintf("operations/%s/plan-%d-inspected.json", o.ID, o.Attempt), p)
	if e != nil {
		return false, e
	}
	o.Native["plan-inspected"] = key
	o.PlanHash = p.Hash
	return true, nil
}
func (a *AWS) Apply(ctx context.Context, o *Operation) (bool, error) {
	if o.Native["held-fix"] == "true" && !o.heldFix() {
		return false, ErrStale
	}
	// Prepared images remove provider download dependencies, while release
	// withdrawal must still be checked before committing apply ownership.
	if !o.ApplyStarted || o.heldFix() {
		if _, e := a.Catalog.Revalidate(ctx, o.Target, o.Source); e != nil {
			return false, e
		}
	}
	index, _ := strconv.Atoi(o.Native["image-index"])
	if index < len(install.Targets) {
		done, _, e := a.build(ctx, o, "image-"+install.Targets[index])
		if e != nil || !done {
			return false, e
		}
		o.Native["image-index"] = strconv.Itoa(index + 1)
		return false, nil
	}
	var p install.GuardedPlan
	raw, e := a.Cache.Read(ctx, o.Native["plan-inspected"], 2<<20)
	if e != nil {
		return false, e
	}
	if json.Unmarshal(raw, &p) != nil || p.Hash != o.PlanHash {
		return false, errors.New("saved inspected plan differs from accepted fingerprint")
	}
	if o.Native["resume-replan"] == "true" {
		key := fmt.Sprintf("operations/%s/resume-plan-%d-prepared.json", o.ID, o.Attempt)
		if o.Native["resume-plan-attempt"] != strconv.Itoa(o.Attempt) {
			target, e := a.Catalog.Hydrate(ctx, o.Target)
			if e != nil {
				return false, e
			}
			assetsURL, appURL, e := a.planTemplates(ctx, o, target.Bundle, "resume")
			if e != nil {
				return false, e
			}
			revised, e := install.ReprepareGuarded(ctx, a.CFN, target.Bundle, p, fingerprint(fmt.Sprintf("%s/resume/%d", o.ID, o.Attempt)), assetsURL, appURL)
			var busy *install.Error
			if errors.As(e, &busy) && busy.Reason == "stack_busy" {
				return false, nil
			}
			if e != nil {
				return false, e
			}
			if _, e = a.Cache.Write(ctx, key, revised); e != nil {
				return false, e
			}
			o.Native["resume-plan-attempt"] = strconv.Itoa(o.Attempt)
			o.Native["resume-plan-hash"] = revised.Hash
			return false, nil
		}
		raw, e := a.Cache.Read(ctx, key, 2<<20)
		if e != nil {
			return false, e
		}
		var resumed install.GuardedPlan
		if json.Unmarshal(raw, &resumed) != nil {
			return false, errors.New("resume plan is invalid")
		}
		if o.Native["resume-plan-hash"] == "" || resumed.Hash != o.Native["resume-plan-hash"] {
			return false, errors.New("retained resume plan lacks or differs from controller authorization; owner must use resume")
		}
		ready, e := install.InspectGuarded(ctx, a.CFN, &resumed)
		if e != nil || !ready {
			return false, e
		}
		inspected := fmt.Sprintf("operations/%s/resume-plan-%d-inspected.json", o.ID, o.Attempt)
		if _, e = a.Cache.Write(ctx, inspected, resumed); e != nil {
			return false, e
		}
		o.Native["plan-inspected"] = inspected
		o.PlanHash = resumed.Hash
		delete(o.Native, "assets-complete")
		delete(o.Native, "resume-replan")
		return false, nil
	}
	if o.Native["assets-complete"] != "true" {
		done, e := install.ExecuteGuarded(ctx, a.CFN, p, false)
		if e != nil || !done {
			return false, e
		}
		o.Native["assets-complete"] = "true"
		return false, nil
	}
	done, e := install.ExecuteGuarded(ctx, a.CFN, p, true)
	if e != nil || !done {
		return false, e
	}
	return a.UpgradeController(ctx, o, sourceRepository(p))
}
func (a *AWS) Verify(ctx context.Context, o *Operation) (bool, error) {
	source, e := a.inventory(ctx, o)
	if e != nil {
		return false, e
	}
	app, e := install.InspectIdentity(ctx, a.CFN, o.Source.AppStack)
	if e != nil {
		return false, e
	}
	assets, e := install.InspectIdentity(ctx, a.CFN, o.Source.AssetsStack)
	if e != nil {
		return false, e
	}
	if app.Release != o.Target.Compatibility.BundleID || !install.PreservesIdentity(source.App, app) || !install.PreservesIdentity(source.Assets, assets) {
		return false, errors.New("installed release, storage, App or endpoint bindings changed unexpectedly")
	}
	var current struct {
		SQL SQLTask `json:"lifecycleSQL"`
		EFS SQLTask `json:"lifecycleEFS"`
	}
	if e = a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &current); e != nil {
		return false, e
	}
	if o.Native["verified-sql"] == "" {
		done, key, e := a.sql(ctx, o, current.SQL, "verify")
		if e != nil || !done {
			return false, e
		}
		o.Native["verified-sql"] = key
		return false, nil
	}
	if o.Native["verified-efs"] == "" {
		done, key, e := a.sql(ctx, o, current.EFS, "efs-verify")
		if e != nil || !done {
			return false, e
		}
		o.Native["verified-efs"] = key
		return false, nil
	}
	if o.Native["verified-storage"] == "" {
		done, key, e := a.build(ctx, o, "verify-storage-"+o.Native["verify-storage-batch"])
		if e != nil || !done {
			return false, e
		}
		raw, e := a.Cache.Read(ctx, key, 16<<20)
		if e != nil {
			return false, e
		}
		var result struct {
			Finished bool `json:"finished"`
		}
		if json.Unmarshal(raw, &result) != nil {
			return false, errors.New("storage verification progress receipt is invalid")
		}
		if !result.Finished {
			batch, _ := strconv.Atoi(o.Native["verify-storage-batch"])
			o.Native["verify-storage-batch"] = strconv.Itoa(batch + 1)
			return false, nil
		}
		o.Native["verified-storage"] = key
		return false, nil
	}
	if o.Native["verified-configuration"] != "true" {
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(a.ConfigurationFunction), Payload: mustJSON(Tick{Operation: o.ID, Execution: o.Execution})})
		if e != nil {
			return false, e
		}
		if out == nil || out.FunctionError != nil {
			return false, errors.New("configuration preservation verification failed")
		}
		o.Native["verified-configuration"] = "true"
		return false, nil
	}
	if o.Native["verified-fixture"] == "" {
		done, key, e := a.fixture(ctx, o)
		if e != nil || !done {
			return false, e
		}
		o.Native["verified-fixture"] = key
		return false, nil
	}
	// Endpoint health is credentials-free: ordinary HTTP authentication entry,
	// static branding and the operation-scoped SQL fixture, never a model call.
	for index, origin := range []string{o.Source.ManagementOrigin, o.Source.WebhookOrigin, o.Source.Origin, o.Source.RecoveryOrigin} {
		if origin == "" {
			continue
		}
		path := "/assets/logo.svg"
		if index == 1 {
			path = "/health"
		}
		request, e := http.NewRequestWithContext(ctx, "GET", origin+path, nil)
		if e != nil {
			return false, e
		}
		response, e := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(request)
		if e != nil {
			return false, e
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			return false, errors.New("installed endpoint health check did not pass")
		}
	}
	if e = a.VerifyController(ctx, o); e != nil {
		return false, e
	}
	key, e := a.Cache.Write(ctx, fmt.Sprintf("operations/%s/verification-%d.json", o.ID, o.Attempt), map[string]any{"operation": o.ID, "release": app.Release, "sql": o.Native["verified-sql"], "storage": o.Native["verified-storage"], "configuration": true, "credential_free_fixture": o.Native["verified-fixture"], "app_revision": app.Revision, "assets_revision": assets.Revision})
	if e != nil {
		return false, e
	}
	o.VerificationKey = key
	o.Native["installed-app-revision"] = app.Revision
	o.Native["installed-assets-revision"] = assets.Revision
	return true, nil
}
func (a *AWS) Reconcile(ctx context.Context, o *Operation) (bool, error) {
	if o.canPrepare() && (o.Phase == "prepare" || o.Phase == "prepare_failed") {
		return a.reconcilePreparation(ctx, o)
	}
	if arn := o.Native["fixture-execution"]; arn != "" {
		done, e := a.executionTerminated(ctx, arn)
		if e != nil || !done {
			return false, e
		}
	}
	rows, e := a.Store.query(ctx, "provision/")
	if e != nil {
		return false, e
	}
	for _, row := range rows {
		raw, ok := row["data"].(*dt.AttributeValueMemberS)
		var task provisionTask
		if !ok || json.Unmarshal([]byte(raw.Value), &task) != nil {
			return false, errors.New("schema provision ownership record is invalid")
		}
		if task.Stack != o.Source.AppStack || task.Terminated || task.Rejection != "" {
			continue
		}
		if task.ARN == "" {
			id, e := a.findSQL(ctx, task.Task, task.Token)
			if e != nil {
				return false, e
			}
			before := task
			task.ARN = id
			if e = a.Store.Record(ctx, "provision/"+fingerprint(task.Stack+task.Request), task, before); e != nil {
				return false, e
			}
		}
		native, done, e := a.stoppedTask(ctx, task.Task.Cluster, task.ARN)
		if e != nil || !done {
			return false, e
		}
		before := task
		task.Terminated = true
		task.Succeeded = native.Succeeded
		if e = a.Store.Record(ctx, "provision/"+fingerprint(task.Stack+task.Request), task, before); e != nil {
			if errors.Is(e, ErrStale) {
				return false, nil
			}
			return false, e
		}
	}

	for key, value := range o.Native {
		if strings.HasPrefix(key, "build-request/") && o.Native["build-id/"+strings.TrimPrefix(key, "build-request/")] == "" {
			owned := strings.TrimPrefix(key, "build-request/")
			// Revoked unregistered preparation helpers remain inert after handoff.
			// This is not termination proof for any registered or ordinary job.
			if strings.HasPrefix(owned, "prepare-") && o.Native["build-fenced/"+owned] == "UNREGISTERED_FENCED" {
				continue
			}
			id, e := a.findBuild(ctx, o.ID, owned)
			if e != nil {
				return false, e
			}
			o.Native["build-id/"+strings.TrimPrefix(key, "build-request/")] = id
		}
		if strings.HasPrefix(key, "sql-request/") && o.Native["sql-arn/"+strings.TrimPrefix(key, "sql-request/")] == "" {
			raw := o.Native["sql-input/"+strings.TrimPrefix(key, "sql-request/")]
			if raw != "" {
				rejected, e := a.taskLaunchRejected(ctx, raw)
				if e != nil {
					return false, e
				}
				if rejected {
					continue
				}
			}
			task, e := retainedSQLTask(raw, value)
			if e != nil {
				return false, e
			}
			id, e := a.findSQL(ctx, task, value)
			if e != nil {
				return false, e
			}
			o.Native["sql-arn/"+strings.TrimPrefix(key, "sql-request/")] = id
		}
	}

	for key, value := range o.Native {
		if strings.HasPrefix(key, "build-id/") && value != "" && o.Native["build-ended/"+strings.TrimPrefix(key, "build-id/")] != "true" {
			out, e := a.Build.BatchGetBuilds(ctx, &codebuild.BatchGetBuildsInput{Ids: []string{value}})
			if e != nil {
				return false, e
			}
			if out == nil || len(out.Builds) != 1 {
				return false, errors.New("native build termination is unconfirmed")
			}
			if !out.Builds[0].BuildComplete {
				owned := strings.TrimPrefix(key, "build-id/")
				if strings.HasPrefix(owned, "prepare-") {
					if e = a.stopPrepareBuild(ctx, o, owned, out.Builds[0]); e != nil {
						return false, e
					}
				}
				return false, nil
			}
			o.Native["build-ended/"+strings.TrimPrefix(key, "build-id/")] = "true"
			o.Native["build-status/"+strings.TrimPrefix(key, "build-id/")] = string(out.Builds[0].BuildStatus)
		}
		if strings.HasPrefix(key, "sql-arn/") && o.Native["sql-ended/"+strings.TrimPrefix(key, "sql-arn/")] != "true" {
			done, e := a.taskStopped(ctx, value)
			if e != nil || !done {
				return false, e
			}
			o.Native["sql-ended/"+strings.TrimPrefix(key, "sql-arn/")] = "true"
		}
	}
	if o.Backup != nil {
		for index, r := range o.Backup.Resources {
			if r.Superseded {
				continue
			}
			if r.Kind == "efs" || r.Kind == "s3" {
				if r.Job == "" {
					if r.Requested {
						// Reissue only the already registered idempotent backup request to
						// recover its native identity, then wait for authoritative termination.
						if _, e := a.Backups.Step(ctx, o.Backup, index); e != nil {
							return false, e
						}
						return false, nil
					}
					continue
				}
				job, e := a.Backups.inspectBackupJob(ctx, r, o.Source.Account, o.Source.Region)
				if job == nil {
					return false, e
				}
				o.Backup.Resources[index].Copy = aws.ToString(job.RecoveryPointArn)
				o.Backup.Resources[index].Status = string(job.State)
				if errors.Is(e, errRecoveryPointPending) {
					o.Backup.Resources[index].Status = "COPYING"
					return false, nil
				}
				if string(job.State) == "COMPLETED" && e != nil {
					o.Backup.Resources[index].Status = "INCOMPLETE"
				}
				if e != nil && !errors.Is(e, errUnusableBackup) {
					return false, e
				}
				// A completed parent is insufficient termination proof while any
				// child is active or its terminal outcome is unaccounted for.
				if terminated, _ := backupChildrenTerminated(job); !terminated {
					return false, nil
				}
				switch string(job.State) {
				case "CREATED", "PENDING", "RUNNING", "ABORTING":
					return false, nil
				case "COMPLETED", "FAILED", "ABORTED", "EXPIRED", "PARTIAL":
				default:
					return false, fmt.Errorf("backup job %s termination is unconfirmed: state %q", r.Job, job.State)
				}
			}
			if r.Kind == "aurora" && r.Job != "" {
				out, e := a.Backups.RDS.DescribeDBClusterSnapshots(ctx, &rds.DescribeDBClusterSnapshotsInput{DBClusterSnapshotIdentifier: aws.String(r.Job)})
				var missing *rdtypes.DBClusterSnapshotNotFoundFault
				if errors.As(e, &missing) {
					continue
				}
				if e != nil {
					return false, e
				}
				if out == nil || len(out.DBClusterSnapshots) != 1 || aws.ToString(out.DBClusterSnapshots[0].DBClusterIdentifier) != r.Name {
					return false, errors.New("snapshot reconciliation source differs")
				}
				snap := out.DBClusterSnapshots[0]
				o.Backup.Resources[index].Copy = aws.ToString(snap.DBClusterSnapshotArn)
				o.Backup.Resources[index].Status = aws.ToString(snap.Status)
				if aws.ToString(snap.Status) == "available" && !aws.ToBool(snap.StorageEncrypted) {
					o.Backup.Resources[index].Status = "INCOMPLETE"
				}
				if aws.ToString(snap.Status) != "available" && aws.ToString(snap.Status) != "failed" {
					return false, nil
				}
			}
			if r.Kind == "dynamodb" && r.Job != "" {
				done, e := a.Backups.Step(ctx, o.Backup, index)
				if e != nil || !done {
					return false, e
				}
			}

		}
	}
	return true, nil
}
func (a *AWS) build(ctx context.Context, o *Operation, mode string) (bool, string, error) {
	key := fmt.Sprintf("%s/%d", mode, o.Attempt)
	preparing := strings.HasPrefix(mode, "prepare-")
	if preparing {
		key += fmt.Sprintf("/%d", nativePrepareTry(o, mode))
	}
	receipt := "operations/" + o.ID + "/build/" + key + ".json"
	if o.Native["build-ended/"+key] == "true" && o.Native["build-status/"+key] == "SUCCEEDED" {
		if _, e := a.Cache.Read(ctx, receipt, 16<<20); e != nil {
			return false, "", e
		}
		return true, receipt, nil
	}
	id := o.Native["build-id/"+key]
	if id == "" {
		if preparing && o.Native["build-fenced/"+key] != "" {
			return a.retryUnregisteredPrepare(o, mode)
		}
		if o.Native["build-request/"+key] != "" {
			var err error
			id, err = a.findBuild(ctx, o.ID, key)
			if err != nil {
				if preparing && errors.Is(err, errBuildUnconfirmed) {
					started, parse := time.Parse(time.RFC3339Nano, o.Native["build-started/"+key])
					tries, _ := strconv.Atoi(o.Native["build-launch-tries/"+key])
					if parse != nil || time.Since(started) > preparationLaunchWindow || tries >= 3 {
						if err = a.fenceUnregisteredPrepare(ctx, o, key); err != nil {
							return false, "", err
						}
						return a.retryUnregisteredPrepare(o, mode)
					}
					return a.startOwnedBuild(ctx, o, mode, key, preparing)
				}
				return false, "", err
			}
			o.Native["build-id/"+key] = id
			if preparing {
				if e := a.saveEffect(ctx, o); e != nil {
					return false, "", e
				}
			}
		} else {
			o.Native["build-request/"+key] = key
			o.Native["build-started/"+key] = time.Now().UTC().Format(time.RFC3339Nano)
			if strings.HasPrefix(mode, "image-") {
				o.ApplyStarted = true
				delete(o.Native, "held-fix")
			}
			if e := a.saveEffect(ctx, o); e != nil {
				return false, "", e
			}
			return a.startOwnedBuild(ctx, o, mode, key, preparing)
		}
	}
	out, e := a.Build.BatchGetBuilds(ctx, &codebuild.BatchGetBuildsInput{Ids: []string{id}})
	if e != nil {
		return false, "", e
	}
	if out == nil || len(out.Builds) != 1 || aws.ToString(out.Builds[0].Id) != id {
		return false, "", errors.New("native build receipt is missing")
	}
	if !out.Builds[0].BuildComplete {
		if preparing {
			raw, read := a.Cache.Read(ctx, "operations/"+o.ID+"/build/"+key+"/retry-1.json", 4096)
			if read == nil {
				var d prepareDiagnostic
				if json.Unmarshal(raw, &d) != nil || d.Operation != o.ID || d.Execution != o.Execution || d.Key != key || d.Target != mode {
					return false, "", errors.New("preparation progress binding differs")
				}
				o.Subphase = "Download interrupted. Retrying automatically."
				resumed, resumeErr := a.Cache.Read(ctx, "operations/"+o.ID+"/build/"+key+"/resumed.json", 4096)
				if resumeErr == nil {
					var d prepareDiagnostic
					if json.Unmarshal(resumed, &d) != nil || d.Operation != o.ID || d.Execution != o.Execution || d.Key != key || d.Target != mode {
						return false, "", errors.New("preparation progress binding differs")
					}
					o.Subphase = "Preparing review tools"
				} else if !missingObject(resumeErr) {
					return false, "", resumeErr
				}
			} else if !missingObject(read) {
				return false, "", read
			}
		}
		return false, "", nil
	}
	o.Native["build-ended/"+key] = "true"
	o.Native["build-status/"+key] = string(out.Builds[0].BuildStatus)
	if out.Builds[0].BuildStatus != cbtypes.StatusTypeSucceeded {
		if preparing {
			transient, err := a.prepareBuildOutcome(ctx, o, key, out.Builds[0].BuildStatus)
			if err != nil {
				return false, "", err
			}
			if transient && nativePrepareTry(o, mode) < 3 {
				o.Native["prepare-try/"+mode] = strconv.Itoa(nativePrepareTry(o, mode) + 1)
				o.Subphase = "Preparing review tools"
				return false, "", nil
			}
			o.Subphase = ""
			return false, "", errPreparationExhausted
		}
		return false, "", errors.New("bounded lifecycle build failed; inspect its native build logs")
	}
	if _, e = a.Cache.Read(ctx, receipt, 16<<20); e != nil {
		if preparing && transientPreparation(e) {
			return false, "", e
		}
		return false, "", errors.New("successful build has no verified lifecycle receipt")
	}
	return true, receipt, nil
}
func (a *AWS) sql(ctx context.Context, o *Operation, task SQLTask, mode string) (bool, string, error) {
	key := fmt.Sprintf("%s/%d", mode, o.Attempt)
	receipt := "operations/" + o.ID + "/sql/" + key + ".json"
	token := fingerprint(o.ID + key)
	if saved := o.Native["sql-request/"+key]; saved != "" {
		retained, e := retainedSQLTask(o.Native["sql-input/"+key], saved)
		if e != nil {
			return false, "", e
		}
		task = retained // Discovery and stop observation share the exact launch binding.
	}
	arn := o.Native["sql-arn/"+key]
	if arn == "" {
		if saved := o.Native["sql-request/"+key]; saved != "" {
			if raw := o.Native["sql-input/"+key]; raw != "" {
				rejected, e := a.taskLaunchRejected(ctx, raw)
				if e != nil {
					return false, "", e
				}
				if rejected {
					return false, "", errors.New("SQL helper launch was rejected; its retained request proves no task was launched")
				}
			}
			id, e := a.findSQL(ctx, task, saved)
			if e != nil {
				return false, "", e
			}
			o.Native["sql-arn/"+key] = id
			return false, "", a.saveEffect(ctx, o)
		}
		env := []ecstypes.KeyValuePair{{Name: aws.String("MAR_LIFECYCLE_OPERATION"), Value: aws.String(o.ID)}, {Name: aws.String("MAR_SQL_MODE"), Value: aws.String(mode)}, {Name: aws.String("MAR_SQL_RECEIPT"), Value: aws.String(receipt)}}
		request := &ecs.RunTaskInput{Cluster: aws.String(task.Cluster), TaskDefinition: aws.String(task.Definition), ClientToken: aws.String(token), StartedBy: aws.String(token[:36]), Group: aws.String(o.Execution), LaunchType: ecstypes.LaunchTypeFargate, NetworkConfiguration: &ecstypes.NetworkConfiguration{AwsvpcConfiguration: &ecstypes.AwsVpcConfiguration{Subnets: task.Subnets, SecurityGroups: task.SecurityGroups, AssignPublicIp: ecstypes.AssignPublicIpEnabled}}, Overrides: &ecstypes.TaskOverride{ContainerOverrides: []ecstypes.ContainerOverride{{Name: aws.String("host"), Environment: env}}}}
		o.Native["sql-request/"+key] = token
		raw := string(mustJSON(request))
		o.Native["sql-input/"+key] = raw
		if e := a.saveEffect(ctx, o); e != nil {
			return false, "", e
		}
		var metadata middleware.Metadata
		out, e := a.ECS.RunTask(ctx, request, func(options *ecs.Options) {
			options.APIOptions = append(options.APIOptions, maintenance.CaptureLaunchMetadata(&metadata))
		})
		if code, rejected := maintenance.TaskLaunchRejection(e, out, metadata); rejected {
			if save := a.retainTaskRejection(ctx, raw, code); save != nil {
				return false, "", save
			}
		}
		if e != nil {
			return false, "", e
		}
		if out == nil || len(out.Failures) > 0 || len(out.Tasks) != 1 {
			return false, "", errors.New("SQL helper task start failed")
		}
		o.Native["sql-arn/"+key] = aws.ToString(out.Tasks[0].TaskArn)
		return false, "", a.saveEffect(ctx, o)
	}
	native, done, e := a.stoppedTask(ctx, task.Cluster, arn)
	if e != nil || !done {
		return false, "", e
	}
	o.Native["sql-ended/"+key] = "true"
	if !native.Succeeded {
		return false, "", errors.New("trusted SQL helper failed; inspect its native task logs")
	}
	if _, e = a.Cache.Read(ctx, receipt, 16<<20); e != nil {
		return false, "", errors.New("SQL helper completed without a verified preservation receipt")
	}
	return true, receipt, nil
}
func (a *AWS) Configuration(ctx context.Context, in Tick) (map[string]string, error) {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return nil, e
	}
	if st.Operation == nil || st.Operation.Backup == nil || st.Operation.ID != in.Operation || st.Operation.Execution != in.Execution || st.WritersOpen || !st.Operation.Hold || (st.Operation.Phase != "backup" && st.Operation.Phase != "verify") {
		return nil, errors.New("configuration copy has no held quiesced operation ownership")
	}
	source, e := a.inventory(ctx, st.Operation)
	if e != nil {
		return nil, e
	}
	key, e := CopyConfiguration(ctx, a.SSM, secretsmanager.NewFromConfig(a.Config), a.Cache, in.Operation, source.Parameters, source.Secrets, backupPrefix(st.Operation)+"configuration.json")
	return map[string]string{"key": key}, e
}

func (a *AWS) findBuild(ctx context.Context, operation, key string) (string, error) {
	id := ""
	in := &codebuild.ListBuildsForProjectInput{ProjectName: aws.String(a.Project)}
	for {
		out, e := a.Build.ListBuildsForProject(ctx, in)
		if e != nil {
			return "", e
		}
		if out == nil {
			return "", errors.New("native build inventory is empty")
		}
		for start := 0; start < len(out.Ids); start += 100 {
			batch, e := a.Build.BatchGetBuilds(ctx, &codebuild.BatchGetBuildsInput{Ids: out.Ids[start:min(start+100, len(out.Ids))]})
			if e != nil {
				return "", e
			}
			for _, build := range batch.Builds {
				if build.Environment == nil {
					continue
				}
				vars := map[string]string{}
				for _, v := range build.Environment.EnvironmentVariables {
					vars[aws.ToString(v.Name)] = aws.ToString(v.Value)
				}
				if vars["MAR_OPERATION_ID"] == operation && vars["MAR_BUILD_KEY"] == key {
					if id != "" {
						return "", errors.New("more than one native build owns one lifecycle task")
					}
					id = aws.ToString(build.Id)
				}
			}
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		in.NextToken = out.NextToken
	}
	if id == "" {
		return "", errBuildUnconfirmed
	}
	return id, nil
}
func (a *AWS) findSQL(ctx context.Context, task SQLTask, token string) (string, error) {
	if len(token) < 36 {
		return "", errors.New("SQL client-token ownership is invalid")
	}
	var retained NativeReceipt
	cluster := clusterARN(a.Config.Region, a.Cache.Account, task.Cluster)
	if e := a.Store.get(ctx, taskTokenKey(cluster, task.Definition, token), &retained); e == nil {
		return retained.ARN, nil
	} else if !errors.Is(e, ErrMissing) {
		return "", e
	}
	ids := map[string]bool{}
	for _, status := range []ecstypes.DesiredStatus{ecstypes.DesiredStatusRunning, ecstypes.DesiredStatusStopped} {
		in := &ecs.ListTasksInput{Cluster: aws.String(task.Cluster), DesiredStatus: status}
		for {
			out, e := a.ECS.ListTasks(ctx, in)
			if e != nil {
				return "", e
			}
			if out == nil {
				return "", errors.New("SQL task inventory returned no response")
			}
			for start := 0; start < len(out.TaskArns); start += 100 {
				batch, e := a.ECS.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(task.Cluster), Tasks: out.TaskArns[start:min(start+100, len(out.TaskArns))]})
				if e != nil {
					return "", e
				}
				if batch == nil || len(batch.Failures) > 0 {
					return "", errors.New("SQL task identity reconciliation is incomplete")
				}
				for _, native := range batch.Tasks {
					if aws.ToString(native.StartedBy) == token[:36] && aws.ToString(native.TaskDefinitionArn) == task.Definition {
						ids[aws.ToString(native.TaskArn)] = true
					}
				}
			}
			if aws.ToString(out.NextToken) == "" {
				break
			}
			in.NextToken = out.NextToken
		}
	}
	if len(ids) != 1 {
		return "", errors.New("SQL task start is unconfirmed or duplicated; reconcile the retained client token")
	}
	for id := range ids {
		return id, nil
	}
	panic("unreachable")
}

func sourceRepository(p install.GuardedPlan) string { return p.Assets.Outputs["RepositoryUri"] }

func sourceKey(o *Operation) string {
	if key := o.Native["source-inventory"]; key != "" {
		return key
	}
	return "operations/" + o.ID + "/source.json"
}

func retainedSQLTask(raw, token string) (SQLTask, error) {
	var request ecs.RunTaskInput
	if raw == "" || json.Unmarshal([]byte(raw), &request) != nil || aws.ToString(request.Cluster) == "" || aws.ToString(request.TaskDefinition) == "" || aws.ToString(request.ClientToken) != token {
		return SQLTask{}, errors.New("helper reconciliation requires its exact retained launch binding")
	}
	return SQLTask{Cluster: aws.ToString(request.Cluster), Definition: aws.ToString(request.TaskDefinition)}, nil
}

func nativePrepareTry(o *Operation, mode string) int {
	n, _ := strconv.Atoi(o.Native["prepare-try/"+mode])
	if n < 1 {
		return 1
	}
	return n
}

var errBuildUnconfirmed = errors.New("native build start is unconfirmed; reconcile the retained request before retrying")

func (a *AWS) startOwnedBuild(ctx context.Context, o *Operation, mode, key string, preparing bool) (bool, string, error) {
	vars := map[string]string{"MAR_OPERATION_ID": o.ID, "MAR_BUILD_MODE": mode, "MAR_BUILD_KEY": key, "MAR_WORKER_KEY": o.Target.Worker.Key, "MAR_WORKER_SHA256": o.Target.Worker.SHA256, "MAR_EXECUTION": o.Execution, "MAR_ATTEMPT": strconv.Itoa(o.Attempt)}
	names := make([]string, 0, len(vars))
	for n := range vars {
		names = append(names, n)
	}
	sort.Strings(names)
	env := []cbtypes.EnvironmentVariable{}
	for _, n := range names {
		env = append(env, cbtypes.EnvironmentVariable{Name: aws.String(n), Value: aws.String(vars[n]), Type: cbtypes.EnvironmentVariableTypePlaintext})
	}
	request := &codebuild.StartBuildInput{ProjectName: aws.String(a.Project), IdempotencyToken: aws.String(fingerprint(o.ID + key)), EnvironmentVariablesOverride: env}
	if preparing {
		request.TimeoutInMinutesOverride = aws.Int32(10)
	}
	tries, _ := strconv.Atoi(o.Native["build-launch-tries/"+key])
	o.Native["build-launch-tries/"+key] = strconv.Itoa(tries + 1)
	if err := a.saveEffect(ctx, o); err != nil {
		return false, "", err
	}
	// The controller, rather than hidden SDK retries, owns bounded launch retries.
	// A call cannot extend the four-minute resubmission bound past token expiry.
	launch := ctx
	if preparing {
		started, parse := time.Parse(time.RFC3339Nano, o.Native["build-started/"+key])
		// A slow before-effect save must not move submission outside the retained
		// token window. The absolute deadline also bounds SDK signing/transport.
		if parse != nil || time.Since(started) > preparationLaunchWindow {
			if err := a.fenceUnregisteredPrepare(ctx, o, key); err != nil {
				return false, "", err
			}
			return a.retryUnregisteredPrepare(o, mode)
		}
		deadline := time.Now().Add(preparationLaunchTimeout)
		if limit := started.Add(preparationLaunchWindow + preparationLaunchTimeout); deadline.After(limit) {
			deadline = limit
		}
		var cancel context.CancelFunc
		launch, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	out, err := a.Build.StartBuild(launch, request, func(options *codebuild.Options) {
		if preparing {
			options.RetryMaxAttempts = 1
		}
	})
	if err != nil {
		if preparing && preparationLaunchRejected(err) {
			// This response rejects this call. Earlier ambiguous submissions might
			// still exist, so revoke unregistered authority rather than claiming stop.
			if fence := a.fenceUnregisteredPrepare(ctx, o, key); fence != nil {
				return false, "", fence
			}
			if transientPreparation(err) {
				logPreparationRetry(ctx, o, key, err)
				return a.retryUnregisteredPrepare(o, mode)
			}
			return false, "", err
		}
		if preparing {
			logPreparationRetry(ctx, o, key, err)
			o.Subphase = "Preparing review tools"
			return false, "", nil
		}
		return false, "", err
	}
	if out == nil || out.Build == nil || aws.ToString(out.Build.Id) == "" {
		if preparing {
			return false, "", nil // ambiguous response; reconcile the retained token
		}
		return false, "", errors.New("build start returned no native identity")
	}
	o.Native["build-id/"+key] = aws.ToString(out.Build.Id)
	return false, "", a.saveEffect(ctx, o)
}
