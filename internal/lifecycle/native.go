package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	S3             *s3.Client
	Backup         *backup.Client
	RDSData        *rdsdata.Client
	Vault          string
	BackupRole     string
	DeploymentRole string
}

func NewAWS(cfg aws.Config, getenv func(string) string) *AWS {
	d, objects := dynamodb.NewFromConfig(cfg), s3.NewFromConfig(cfg)
	cache := Cache{API: objects, Bucket: getenv("MAR_LIFECYCLE_CACHE"), Account: getenv("MAR_AWS_ACCOUNT"), KeyARN: getenv("MAR_LIFECYCLE_KEY")}
	return &AWS{Config: cfg, Store: Store{API: d, Table: getenv("MAR_LIFECYCLE_TABLE")}, Cache: cache, Catalog: Catalog{URL: getenv("MAR_CATALOG_URL")}, CFN: cloudformation.NewFromConfig(cfg), Dynamo: d, SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), S3: objects, Backup: backup.NewFromConfig(cfg), RDSData: rdsdata.NewFromConfig(cfg), Vault: getenv("MAR_LIFECYCLE_VAULT"), BackupRole: getenv("MAR_BACKUP_ROLE"), DeploymentRole: getenv("MAR_DEPLOYMENT_ROLE")}
}

// Drain waits for every admitted review workflow, task and Lambda writer to
// end on its own. Nothing is force-stopped. untracked reports that a Lambda
// writer is still running; unlike a workflow or task, its end sends no event.
func (a *AWS) Drain(ctx context.Context) (done, untracked bool, err error) {
	writers, e := a.Store.Barrier().Writers(ctx)
	if e != nil {
		return false, false, e
	}
	pending := false
	for _, w := range writers {
		if w.LaunchState == "prepared" {
			if e = a.Store.Barrier().RejectPrepared(ctx, w); e != nil {
				return false, false, e
			}
			continue
		}
		switch w.Kind {
		case "lambda":
			if time.Now().Unix() < w.NotBefore {
				pending, untracked = true, true
				continue
			}
		case "sfn":
			done, e := a.executionTerminated(ctx, w.Native)
			if e != nil {
				if w.LaunchState == "pending" || w.LaunchState == "uncertain" {
					return false, false, fmt.Errorf("Native workflow launch is unconfirmed (%s). Inspect registration %s and its retained exact launch_request in lifecycle-writer storage, then reconcile authoritative AWS launch/termination evidence. Missing execution history does not prove no launch.", w.Native, w.ID)
				}
				return false, false, e
			}
			if !done {
				pending = true
				continue
			}
		case "ecs":
			done, e := a.taskStopped(ctx, w.Native)
			if e != nil {
				return false, false, e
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
						return false, false, fmt.Errorf("Native task launch is unconfirmed. Inspect registration %s and its retained exact launch_request in lifecycle-writer storage, then reconcile authoritative ECS launch/stop evidence. An empty task listing does not prove no launch.", w.ID)
					}
					return false, false, e
				}
			}
			done, e := a.taskStopped(ctx, id)
			if e != nil {
				return false, false, e
			}
			if !done {
				pending = true
				continue
			}
		default:
			return false, false, fmt.Errorf("unknown durable writer kind %q", w.Kind)
		}
		if e = a.Store.Barrier().Finish(ctx, w.ID); e != nil {
			return false, false, e
		}
	}
	return !pending, untracked, nil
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

type SQLTask struct {
	Cluster, Definition     string
	Subnets, SecurityGroups []string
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
