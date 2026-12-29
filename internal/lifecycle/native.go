package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

// AWS joins the lifecycle store and the AWS clients used by the updater
// Lambdas, the application's admission gate and first installation.
type AWS struct {
	Config         aws.Config
	Store          Store
	Cache          Cache
	Catalog        Catalog
	CFN            *cloudformation.Client
	Dynamo         *dynamodb.Client
	SSM            *ssm.Client
	SFN            *sfn.Client
	ECS            *ecs.Client
	Lambda         *lambda.Client
	Backup         *backup.Client
	RDSData        *rdsdata.Client
	Vault          string
	BackupRole     string
	DeploymentRole string
	ReplayFunction string
}

func NewAWS(cfg aws.Config, getenv func(string) string) *AWS {
	d, objects := dynamodb.NewFromConfig(cfg), s3.NewFromConfig(cfg)
	cache := Cache{API: objects, Bucket: getenv("MAR_LIFECYCLE_CACHE"), Account: getenv("MAR_AWS_ACCOUNT"), KeyARN: getenv("MAR_LIFECYCLE_KEY")}
	return &AWS{Config: cfg, Store: Store{API: d, Table: getenv("MAR_LIFECYCLE_TABLE")}, Cache: cache, Catalog: Catalog{URL: getenv("MAR_CATALOG_URL")}, CFN: cloudformation.NewFromConfig(cfg), Dynamo: d, SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), Backup: backup.NewFromConfig(cfg), RDSData: rdsdata.NewFromConfig(cfg), Vault: getenv("MAR_LIFECYCLE_VAULT"), BackupRole: getenv("MAR_BACKUP_ROLE"), DeploymentRole: getenv("MAR_DEPLOYMENT_ROLE"), ReplayFunction: getenv("MAR_LIFECYCLE_REPLAY")}
}

// Drain reports whether every admitted workflow, task and Lambda writer has
// ended. A workflow or task registration whose launch is confirmed is closed
// when AWS's current answer shows nothing running under it (settleExecution,
// settleTask); only tasks left behind by a workflow that has ended are
// stopped. untracked reports that a Lambda writer is still running; unlike a
// workflow or task, its end sends no event.
func (a *AWS) Drain(ctx context.Context) (done, untracked bool, err error) {
	writers, e := a.Store.Barrier().Writers(ctx)
	if e != nil {
		return false, false, e
	}
	pending := false
	// One writer that cannot be settled must not hold back the others.
	var failures []error
	for _, w := range writers {
		if w.LaunchState == "prepared" {
			if e = a.Store.Barrier().RejectPrepared(ctx, w); e != nil {
				failures = append(failures, e)
			}
			continue
		}
		closed := false
		switch w.Kind {
		case "lambda":
			if time.Now().Unix() < w.NotBefore {
				pending, untracked = true, true
				continue
			}
			closed, e = a.finish(ctx, w)
		case "sfn":
			closed, e = a.settleExecution(ctx, w, nil, nil)
		case "ecs-request":
			closed, e = a.settleTask(ctx, w, nil)
		default:
			e = fmt.Errorf("unknown durable writer kind %q", w.Kind)
		}
		if e != nil {
			failures = append(failures, e)
		} else if !closed {
			pending = true
		}
	}
	return !pending && len(failures) == 0, untracked, joinFailures(failures...)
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

// hostedOutputs reads the application stack's published outputs. Each caller
// checks the fields it needs.
func (a *AWS) hostedOutputs(ctx context.Context) (hosted.Outputs, error) {
	var outputs hosted.Outputs
	e := a.parameter(ctx, hosted.OutputsParameter, &outputs)
	return outputs, e
}

func (a *AWS) findSQL(ctx context.Context, task hosted.SQLTask, token string) (string, error) {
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
		return "", errors.New("AWS did not confirm that exactly one database task started; check the running tasks in ECS")
	}
	for id := range ids {
		return id, nil
	}
	panic("unreachable")
}
