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

type registeredBackupTask struct {
	PhaseTasks
	aws *AWS
}

func (task registeredBackupTask) Backup(ctx context.Context, operation *Operation) (bool, error) {
	operation.Native["fixture-native-work"] = "registered-before-start"
	if err := task.aws.saveEffect(ctx, operation); err != nil {
		return false, err
	}
	return false, nil
}

func TestTickContinuesAfterPersistingNativeEffectIdentity(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "fixture-execution", Phase: "backup", Hold: true, Native: map[string]string{}}
	if err = store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	worker := Worker{Controller: Controller{Store: store}, Tasks: registeredBackupTask{aws: &AWS{Store: store}}}
	result, err := worker.Tick(ctx, Tick{Operation: after.Operation.ID, Execution: after.Operation.Execution})
	if err != nil {
		t.Fatalf("persisting this task's native identity invalidated its own tick: %v", err)
	}
	if result.Done || result.Failed {
		t.Fatalf("registered pending work reported terminal result: %+v", result)
	}
	saved, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if saved.AdmissionOpen || saved.WritersOpen || saved.Operation.Phase != "backup" || saved.Operation.Native["fixture-native-work"] != "registered-before-start" {
		t.Fatalf("pending native work lost durable ownership/maintenance: %+v", saved)
	}
}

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
func TestReleaseRefusesUnregisteredSchemaTransitionBeforeStart(t *testing.T) {
	candidate := fixtureCandidate()
	candidate.Compatibility.TargetSchema = "unimplemented-schema"
	if err := candidate.Ready(strings.Repeat("c", 64), "schema1"); err == nil || !strings.Contains(err.Error(), "no qualified schema migration") {
		t.Fatalf("unsupported transition offered: %v", err)
	}
}
