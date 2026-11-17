package lifecycle

import (
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"strings"
	"testing"
)

type observedNativeTask struct{ task et.Task }

func (f observedNativeTask) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	return &ecs.DescribeTasksOutput{Tasks: []et.Task{f.task}}, nil
}
func TestDirectNativeTaskRetainsLostLaunchAndChecksIdentityBeforeProviderWork(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	barrier := store.Barrier()
	token := strings.Repeat("b", 64)
	definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/Auth:1"
	arn := "arn:aws:ecs:us-east-1:111122223333:task/cluster/task"
	request := &ecs.RunTaskInput{ClientToken: aws.String(token), Cluster: aws.String("cluster"), TaskDefinition: aws.String(definition), Overrides: &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Name: aws.String("host")}}}}
	writer, err := barrier.RegisterTask(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	// No launch acknowledgement: the task's authoritative metadata is sufficient,
	// while the durable request remains present for native drain reconciliation.
	native := observedNativeTask{et.Task{TaskArn: aws.String(arn), TaskDefinitionArn: aws.String(definition), StartedBy: aws.String(token[:36]), LastStatus: aws.String("RUNNING")}}
	if err := barrier.AuthorizeTask(ctx, native, "", writer.ID, arn); err != nil {
		t.Fatal(err)
	}
	native.task.StartedBy = aws.String("unrelated")
	if err := barrier.AuthorizeTask(ctx, native, "", writer.ID, arn); err == nil {
		t.Fatal("unrelated native task could access provider work")
	}
	again, err := barrier.RegisterTask(ctx, request)
	if err != nil || again.ID != writer.ID {
		t.Fatalf("launch retry lost idempotence: %v", err)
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
	if err := barrier.AuthorizeTask(ctx, native, "", writer.ID, arn); !errors.Is(err, maintenance.ErrPaused) {
		t.Fatalf("provider task entered closed writer gate: %v", err)
	}
	writers, err := barrier.Writers(ctx)
	if err != nil || len(writers) != 1 || writers[0].Token != token || writers[0].Definition != definition {
		t.Fatalf("native request was lost: %+v %v", writers, err)
	}
}
