package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type failingTaskQuery struct {
	maintenance.API
	err error
}

func (f failingTaskQuery) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if strings.Contains(fmt.Sprint(in.ExpressionAttributeValues[":prefix"]), "task/") {
		return nil, f.err
	}
	return f.API.Query(ctx, in, opts...)
}
func TestCancellationReconciliationDistinguishesPendingFromBackendAndRecordErrors(t *testing.T) {
	for _, scenario := range []string{"pending", "query", "record"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, _ := localStore(t)
			before, _ := store.Read(ctx)
			after := before
			after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Cancel: true, Phase: "backup_failed", Hold: true, Native: map[string]string{}}
			after.AdmissionOpen = false
			after.WritersOpen = false
			if e := store.Save(ctx, before, after); e != nil {
				t.Fatal(e)
			}
			backend := errors.New("synthetic backend unavailable")
			if scenario == "query" {
				store.API = failingTaskQuery{API: store.API, err: backend}
			} else {
				value := any(taskOwner{Execution: "owned", NotBefore: time.Now().Add(time.Minute).Unix()})
				if scenario == "record" {
					value = map[string]string{"not_before": "invalid"}
				}
				if e := store.Record(ctx, "task/owned", value, nil); e != nil {
					t.Fatal(e)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"FAILED"}`) }))
			defer server.Close()
			a := &AWS{Store: store, SFN: sfn.NewFromConfig(syntheticConfig(server.URL))}
			e := a.ReconcileControl(ctx, "machine")
			if scenario == "pending" && e != nil {
				t.Fatal(e)
			}
			if scenario != "pending" && e == nil {
				t.Fatal("real cancellation error was swallowed")
			}
			if scenario == "query" && !errors.Is(e, backend) {
				t.Fatalf("backend cause lost: %v", e)
			}
			saved, _ := store.Read(ctx)
			if saved.AdmissionOpen || saved.WritersOpen || !saved.Operation.Hold || saved.Operation.Attempt != 0 {
				t.Fatal("cancellation escaped ownership wait/failure")
			}
		})
	}
}

type expiryObserver struct {
	BackupAPI
	store           Store
	good, operation string
	deletes         int
	t               *testing.T
}

func (f *expiryObserver) ListTags(_ context.Context, in *backup.ListTagsInput, _ ...func(*backup.Options)) (*backup.ListTagsOutput, error) {
	if aws.ToString(in.ResourceArn) != f.good {
		return &backup.ListTagsOutput{Tags: map[string]string{"mar:operation": "foreign"}}, nil
	}
	return &backup.ListTagsOutput{Tags: map[string]string{"mar:managed-backup": "lifecycle-v1", "mar:operation": f.operation, "mar:source": "source"}}, nil
}
func (f *expiryObserver) DeleteRecoveryPoint(ctx context.Context, in *backup.DeleteRecoveryPointInput, _ ...func(*backup.Options)) (*backup.DeleteRecoveryPointOutput, error) {
	var m Backup
	if e := f.store.get(ctx, "backup/"+strings.Repeat("c", 64), &m); e != nil {
		f.t.Fatal(e)
	}
	if !m.Resources[0].DeleteAuthorized || aws.ToString(in.RecoveryPointArn) != f.good {
		f.t.Fatal("deletion preceded persisted authorization or escaped exact copy")
	}
	f.deletes++
	return &backup.DeleteRecoveryPointOutput{}, nil
}
func TestExpiryPoisonRowDoesNotStarveLaterAuthorizedCopy(t *testing.T) {
	ctx := context.Background()
	store, _ := localStore(t)
	operation := strings.Repeat("a", 64)
	if e := store.Record(ctx, "operation/"+operation, Operation{ID: operation, Phase: "complete"}, nil); e != nil {
		t.Fatal(e)
	}
	native := &expiryObserver{store: store, operation: operation, good: "arn:aws:backup:us-east-1:111122223333:recovery-point:good", t: t}
	created := time.Now().UTC().AddDate(0, 0, -100)
	for i, id := range []string{strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)} {
		copy := "arn:aws:backup:us-east-1:111122223333:recovery-point:poison"
		if i == 1 {
			copy = native.good
		}
		m := Backup{ID: id, Operation: operation, Account: "111122223333", Region: "us-east-1", Created: created, Expires: created.AddDate(0, 0, 60), Hold: true, CacheExpired: true, Resources: []BackupResource{{Kind: "s3", Source: "source", Copy: copy}}}
		if i == 2 {
			m.Operation = strings.Repeat("f", 64)
			if e := store.Record(ctx, "operation/"+m.Operation, Operation{ID: m.Operation, Phase: "checks_failed", Hold: true}, nil); e != nil {
				t.Fatal(e)
			}
		}
		if e := store.Record(ctx, "backup/"+id, m, nil); e != nil {
			t.Fatal(e)
		}
	}
	a := &AWS{Store: store, Backups: Backups{AWS: native, Vault: "vault"}}
	if e := a.Expire(ctx); e == nil || !strings.Contains(e.Error(), "ownership mismatch") {
		t.Fatalf("poison failure disappeared: %v", e)
	}
	if native.deletes != 1 {
		t.Fatalf("safe copy starved/deleted twice: %d", native.deletes)
	}
	var good, held Backup
	_ = store.get(ctx, "backup/"+strings.Repeat("c", 64), &good)
	_ = store.get(ctx, "backup/"+strings.Repeat("d", 64), &held)
	if !good.Resources[0].Deleted || !good.Resources[0].DeleteAuthorized || held.Resources[0].DeleteAuthorized || !held.Hold {
		t.Fatal("expiry receipts/hold incorrect")
	}
}
