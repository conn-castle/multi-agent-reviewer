package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"strings"
	"time"
)

type provisionTask struct {
	Request, Stack, Token, ARN, Receipt string
	Task                                SQLTask
	Terminated, Succeeded               bool
	Rejection                           string `json:",omitempty"`
	LaunchInput                         string `json:",omitempty"`
}

// SchemaProvision is a bounded CloudFormation adapter; the actual SQL executes
// in the trusted task on the existing Aurora ingress path, never in this Lambda.
func (a *AWS) SchemaProvision(ctx context.Context, event cfn.Event) (string, map[string]interface{}, error) {
	physical := "mar-schema-" + fingerprint(event.StackID)[:24]
	if event.RequestType == cfn.RequestDelete {
		return physical, nil, nil
	}
	st, e := a.Store.Read(ctx)
	if e != nil {
		return physical, nil, e
	}
	if st.Binding.AppStack != event.StackID {
		return physical, nil, errors.New("schema custom resource is outside the bound application stack")
	}
	if !st.Binding.Setup && (st.Operation == nil || st.Operation.Phase != "apply" || !st.Operation.ApplyStarted) {
		return physical, nil, errors.New("schema initialization requires fresh setup or the held apply operation")
	}
	prop := func(key string) string { v, _ := event.ResourceProperties[key].(string); return v }
	var task SQLTask
	if json.Unmarshal([]byte(prop("SQLTask")), &task) != nil || task.Definition == "" {
		return physical, nil, errors.New("schema task binding is invalid")
	}
	digest := prop("ManagementImage")
	if !st.Binding.Setup && !strings.HasSuffix(st.Operation.Target.Images["management"], "@"+digest) {
		source, e := a.inventory(ctx, st.Operation)
		if e != nil {
			return physical, nil, e
		}
		for _, parameter := range source.App.Parameters {
			if aws.ToString(parameter.ParameterKey) == "ManagementDigest" && aws.ToString(parameter.ParameterValue) == digest {
				// CFN may roll back application code after a failed apply. Never reverse
				// an additive schema or mutate history; maintenance remains closed until
				// the target resumes and passes verification.
				receipt := source.App.Outputs["LifecycleSchemaReceipt"]
				if receipt == "" {
					return physical, nil, errors.New("rollback has no retained source schema receipt")
				}
				return physical, map[string]interface{}{"SchemaReceipt": receipt}, nil
			}
		}
		return physical, nil, errors.New("schema custom resource pin is neither target nor the exact source rollback")
	}
	key := "provision/" + fingerprint(event.StackID+event.RequestID)
	var pending provisionTask
	e = a.Store.get(ctx, key, &pending)
	if errors.Is(e, ErrMissing) {
		pending = provisionTask{Request: event.RequestID, Stack: event.StackID, Token: fingerprint(event.StackID + event.RequestID), Task: task, Receipt: "initialization/" + fingerprint(event.StackID+event.RequestID) + ".json"}
		env := []et.KeyValuePair{{Name: aws.String("MAR_SQL_MODE"), Value: aws.String("initialize")}, {Name: aws.String("MAR_SQL_RECEIPT"), Value: aws.String(pending.Receipt)}, {Name: aws.String("MAR_LIFECYCLE_OPERATION"), Value: aws.String(pending.Token)}, {Name: aws.String("MAR_INIT_STACK_ARN"), Value: aws.String(event.StackID)}, {Name: aws.String("MAR_EXPECTED_MANAGEMENT_DIGEST"), Value: aws.String(digest)}}
		request := &ecs.RunTaskInput{Cluster: aws.String(task.Cluster), TaskDefinition: aws.String(task.Definition), ClientToken: aws.String(pending.Token), StartedBy: aws.String(pending.Token[:36]), Group: aws.String(event.StackID), LaunchType: et.LaunchTypeFargate, NetworkConfiguration: &et.NetworkConfiguration{AwsvpcConfiguration: &et.AwsVpcConfiguration{Subnets: task.Subnets, SecurityGroups: task.SecurityGroups, AssignPublicIp: et.AssignPublicIpEnabled}}, Overrides: &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Name: aws.String("host"), Environment: env}}}}
		pending.LaunchInput = string(mustJSON(request))
		if e = a.Store.Record(ctx, key, pending, nil); e != nil {
			return physical, nil, e
		}
		var metadata middleware.Metadata
		out, start := a.ECS.RunTask(ctx, request, func(options *ecs.Options) {
			options.APIOptions = append(options.APIOptions, maintenance.CaptureLaunchMetadata(&metadata))
		})
		if code, rejected := maintenance.TaskLaunchRejection(start, out, metadata); rejected {
			previous := pending
			pending.Rejection = code
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			save := a.Store.Record(cleanup, key, pending, previous)
			cancel()
			if save != nil {
				return physical, nil, save
			}
		}
		if start != nil {
			return physical, nil, start
		}
		if out == nil || len(out.Failures) > 0 || len(out.Tasks) != 1 {
			return physical, nil, errors.New("schema helper launch did not return one native task")
		}
		old := pending
		pending.ARN = aws.ToString(out.Tasks[0].TaskArn)
		if e = a.Store.Record(ctx, key, pending, old); e != nil {
			return physical, nil, e
		}
	} else if e != nil {
		return physical, nil, e
	}
	if pending.Rejection != "" {
		return physical, nil, errors.New("schema helper launch was rejected (" + pending.Rejection + "); inspect the retained launch input before retrying the guarded update")
	}
	if pending.Terminated {
		if !pending.Succeeded {
			return physical, nil, errors.New("previous schema helper terminated unsuccessfully; inspect its saved native task diagnostics")
		}
		if _, e = a.Cache.Read(ctx, pending.Receipt, 16<<20); e != nil {
			return physical, nil, e
		}
		return physical, map[string]interface{}{"SchemaReceipt": pending.Receipt}, nil
	}
	if pending.ARN == "" {
		id, e := a.findSQL(ctx, pending.Task, pending.Token)
		if e != nil {
			return physical, nil, e
		}
		old := pending
		pending.ARN = id
		if e = a.Store.Record(ctx, key, pending, old); e != nil {
			return physical, nil, e
		}
	}
	bound, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	for {
		native, done, e := a.observeStoppedTask(bound, task.Cluster, pending.ARN, false)
		if e != nil {
			return physical, nil, e
		}
		if done {
			before := pending
			pending.Terminated = true
			pending.Succeeded = native.Succeeded
			if e = a.Store.Record(ctx, key, pending, before); e != nil {
				if !errors.Is(e, ErrStale) {
					return physical, nil, e
				}
				var saved provisionTask
				if e = a.Store.get(ctx, key, &saved); e != nil {
					return physical, nil, e
				}
				if fingerprint(saved) != fingerprint(pending) {
					return physical, nil, errors.New("schema native receipt changed during terminal confirmation")
				}
			}
			if !pending.Succeeded {
				return physical, nil, fmt.Errorf("schema helper failed; inspect task %s", pending.ARN)
			}
			if _, e = a.Cache.Read(bound, pending.Receipt, 16<<20); e != nil {
				return physical, nil, e
			}
			return physical, map[string]interface{}{"SchemaReceipt": pending.Receipt}, nil
		}
		select {
		case <-bound.Done():
			return physical, nil, errors.New("schema helper is still unconfirmed; preserve its native task and maintenance state")
		case <-time.After(5 * time.Second):
		}
	}
}
func decode(raw []byte, v any) error { return json.Unmarshal(raw, v) }
