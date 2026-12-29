package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type observedNativeTask struct{ task et.Task }

func (f observedNativeTask) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	return &ecs.DescribeTasksOutput{Tasks: []et.Task{f.task}}, nil
}

var errLostLaunch = errors.New("lost launch response")

func (observedNativeTask) RunTask(context.Context, *ecs.RunTaskInput, ...func(*ecs.Options)) (*ecs.RunTaskOutput, error) {
	return nil, errLostLaunch
}

func TestDirectNativeTaskRetainsLostLaunchAndChecksIdentityBeforeProviderWork(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	barrier := store.Barrier()
	token := strings.Repeat("b", 64)
	definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/Auth:1"
	arn := "arn:aws:ecs:us-east-1:111122223333:task/cluster/task"
	request := &ecs.RunTaskInput{ClientToken: aws.String(token), Cluster: aws.String("cluster"), TaskDefinition: aws.String(definition), Overrides: &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Name: aws.String("host")}}}}
	launch := func() string {
		t.Helper()
		if _, err := barrier.RunTask(ctx, observedNativeTask{}, request); !errors.Is(err, errLostLaunch) {
			t.Fatal(err)
		}
		return aws.ToString(request.Overrides.ContainerOverrides[0].Environment[0].Value)
	}
	id := launch()
	// No launch acknowledgement: the task's authoritative metadata is sufficient,
	// while the durable request remains present for native drain reconciliation.
	native := observedNativeTask{et.Task{TaskArn: aws.String(arn), TaskDefinitionArn: aws.String(definition), StartedBy: aws.String(token[:36]), LastStatus: aws.String("RUNNING")}}
	observed := barrier
	calls := &boundedObservationAPI{API: barrier.API, t: t}
	observed.API = calls
	entryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := observed.AuthorizeTask(entryCtx, native, "", id, arn); err != nil {
		t.Fatal(err)
	}
	if calls.reads != 2 {
		t.Fatalf("expected one gate read and one writer read, got %d reads", calls.reads)
	}
	native.task.StartedBy = aws.String("unrelated")
	if err := barrier.AuthorizeTask(ctx, native, "", id, arn); err == nil {
		t.Fatal("unrelated native task could access provider work")
	}
	if launch() != id {
		t.Fatal("launch retry lost idempotence")
	}
	before, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	if err := store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	if err := barrier.AuthorizeTask(ctx, native, "", id, arn); !errors.Is(err, maintenance.ErrPaused) {
		t.Fatalf("provider task entered closed writer gate: %v", err)
	}
	writers, err := barrier.Writers(ctx)
	if err != nil || len(writers) != 1 || writers[0].Token != token || writers[0].Definition != definition {
		t.Fatalf("native request was lost: %+v %v", writers, err)
	}
}
