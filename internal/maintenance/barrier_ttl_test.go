package maintenance_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type memoryLifecycleDB struct {
	items      map[string]map[string]types.AttributeValue
	open       bool
	txHook     func(attempt int, in *dynamodb.TransactWriteItemsInput) error
	txCount    int
	queryCalls []string
	lastUpdate *types.Update
	lastPut    *types.Put
	lastDelete *types.Delete
}

func newMemoryLifecycleDB(open bool) *memoryLifecycleDB {
	return &memoryLifecycleDB{
		items: map[string]map[string]types.AttributeValue{},
		open:  open,
	}
}

func attrEqual(a, b types.AttributeValue) bool {
	switch av := a.(type) {
	case *types.AttributeValueMemberS:
		bv, ok := b.(*types.AttributeValueMemberS)
		return ok && av.Value == bv.Value
	case *types.AttributeValueMemberN:
		bv, ok := b.(*types.AttributeValueMemberN)
		return ok && av.Value == bv.Value
	default:
		return false
	}
}

func (m *memoryLifecycleDB) itemKey(pk, sk string) string { return pk + "\x00" + sk }

func (m *memoryLifecycleDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	pk := in.Key["pk"].(*types.AttributeValueMemberS).Value
	sk := in.Key["sk"].(*types.AttributeValueMemberS).Value
	if pk == maintenance.Partition && sk == maintenance.Control {
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
			"pk":             maintenance.S(pk),
			"sk":             maintenance.S(sk),
			"admission_open": &types.AttributeValueMemberBOOL{Value: m.open},
			"writers_open":   &types.AttributeValueMemberBOOL{Value: m.open},
		}}, nil
	}
	item := m.items[m.itemKey(pk, sk)]
	if item == nil {
		return &dynamodb.GetItemOutput{}, nil
	}
	cp := make(map[string]types.AttributeValue, len(item))
	for k, v := range item {
		cp[k] = v
	}
	return &dynamodb.GetItemOutput{Item: cp}, nil
}

func (m *memoryLifecycleDB) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk := in.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
	prefix := in.ExpressionAttributeValues[":prefix"].(*types.AttributeValueMemberS).Value
	m.queryCalls = append(m.queryCalls, pk+"|"+prefix)
	var items []map[string]types.AttributeValue
	for _, it := range m.items {
		itPK := it["pk"].(*types.AttributeValueMemberS).Value
		itSK := it["sk"].(*types.AttributeValueMemberS).Value
		if itPK == pk && strings.HasPrefix(itSK, prefix) {
			items = append(items, it)
		}
	}
	return &dynamodb.QueryOutput{Items: items}, nil
}

func (m *memoryLifecycleDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	m.txCount++
	if m.txHook != nil {
		if err := m.txHook(m.txCount, in); err != nil {
			return nil, err
		}
	}
	reasons := make([]types.CancellationReason, len(in.TransactItems))
	hasFailure := false
	for i, tx := range in.TransactItems {
		reasons[i] = types.CancellationReason{Code: aws.String("None")}
		switch {
		case tx.ConditionCheck != nil:
			pk := tx.ConditionCheck.Key["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.ConditionCheck.Key["sk"].(*types.AttributeValueMemberS).Value
			if pk == maintenance.Partition && sk == maintenance.Control {
				if strings.Contains(aws.ToString(tx.ConditionCheck.ConditionExpression), ":closed") {
					if m.open {
						reasons[i].Code = aws.String("ConditionalCheckFailed")
						hasFailure = true
					}
				} else if !m.open {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
				continue
			}
			it := m.items[m.itemKey(pk, sk)]
			if it == nil {
				reasons[i].Code = aws.String("ConditionalCheckFailed")
				hasFailure = true
				continue
			}
			for k, attr := range map[string]string{":owner": "launch_owner", ":state": "launch_state", ":pin": "pin", ":request": "launch_request"} {
				if want, ok := tx.ConditionCheck.ExpressionAttributeValues[k].(*types.AttributeValueMemberS); ok {
					got, _ := it[attr].(*types.AttributeValueMemberS)
					if got == nil || got.Value != want.Value {
						reasons[i].Code = aws.String("ConditionalCheckFailed")
						hasFailure = true
					}
				}
			}
		case tx.Put != nil:
			pk := tx.Put.Item["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Put.Item["sk"].(*types.AttributeValueMemberS).Value
			if strings.Contains(aws.ToString(tx.Put.ConditionExpression), "attribute_not_exists(pk)") {
				if _, exists := m.items[m.itemKey(pk, sk)]; exists {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			}
		case tx.Delete != nil:
			pk := tx.Delete.Key["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Delete.Key["sk"].(*types.AttributeValueMemberS).Value
			cond := aws.ToString(tx.Delete.ConditionExpression)
			if strings.Contains(cond, "attribute_exists(pk)") {
				it := m.items[m.itemKey(pk, sk)]
				if it == nil {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				} else {
					for _, check := range []struct{ attr, val string }{
						{"launch_request", ":request"},
						{"launch_state", ":launch_state"},
						{"launch_response", ":launch_response"},
						{"task_arn", ":task_arn"},
						{"launched_at", ":launched_at"},
					} {
						if strings.Contains(cond, "attribute_not_exists("+check.attr+")") {
							if _, exists := it[check.attr]; exists {
								reasons[i].Code = aws.String("ConditionalCheckFailed")
								hasFailure = true
							}
						} else if strings.Contains(cond, check.attr+"="+check.val) {
							want := tx.Delete.ExpressionAttributeValues[check.val]
							got, exists := it[check.attr]
							if !exists || !attrEqual(got, want) {
								reasons[i].Code = aws.String("ConditionalCheckFailed")
								hasFailure = true
							}
						}
					}
				}
			}
		case tx.Update != nil:
			pk := tx.Update.Key["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Update.Key["sk"].(*types.AttributeValueMemberS).Value
			it := m.items[m.itemKey(pk, sk)]
			if it == nil {
				reasons[i].Code = aws.String("ConditionalCheckFailed")
				hasFailure = true
				continue
			}
			cond := aws.ToString(tx.Update.ConditionExpression)
			if strings.Contains(cond, "launch_owner=:owner") {
				want := tx.Update.ExpressionAttributeValues[":owner"].(*types.AttributeValueMemberS).Value
				got, _ := it["launch_owner"].(*types.AttributeValueMemberS)
				if got == nil || got.Value != want {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			}
			if strings.Contains(cond, "launch_state=:finished") {
				got, _ := it["launch_state"].(*types.AttributeValueMemberS)
				if got == nil || got.Value != "finished" {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			} else if strings.Contains(cond, "launch_state=:pending AND") {
				got, _ := it["launch_state"].(*types.AttributeValueMemberS)
				if got == nil || got.Value != "pending" {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			} else if strings.Contains(cond, "launch_state=:prepared AND") {
				got, _ := it["launch_state"].(*types.AttributeValueMemberS)
				if got == nil || got.Value != "prepared" {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			} else if strings.Contains(cond, "launch_state=:prepared OR launch_state=:rejected") {
				got, _ := it["launch_state"].(*types.AttributeValueMemberS)
				if got == nil || (got.Value != "prepared" && got.Value != "rejected") {
					reasons[i].Code = aws.String("ConditionalCheckFailed")
					hasFailure = true
				}
			}
		}
	}
	if hasFailure {
		return nil, &types.TransactionCanceledException{CancellationReasons: reasons}
	}
	// Apply mutations atomically.
	for _, tx := range in.TransactItems {
		switch {
		case tx.Put != nil:
			m.lastPut = tx.Put
			pk := tx.Put.Item["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Put.Item["sk"].(*types.AttributeValueMemberS).Value
			cp := make(map[string]types.AttributeValue, len(tx.Put.Item))
			for k, v := range tx.Put.Item {
				cp[k] = v
			}
			m.items[m.itemKey(pk, sk)] = cp
		case tx.Delete != nil:
			m.lastDelete = tx.Delete
			pk := tx.Delete.Key["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Delete.Key["sk"].(*types.AttributeValueMemberS).Value
			delete(m.items, m.itemKey(pk, sk))
		case tx.Update != nil:
			m.lastUpdate = tx.Update
			pk := tx.Update.Key["pk"].(*types.AttributeValueMemberS).Value
			sk := tx.Update.Key["sk"].(*types.AttributeValueMemberS).Value
			it := m.items[m.itemKey(pk, sk)]
			expr := aws.ToString(tx.Update.UpdateExpression)
			if strings.Contains(expr, "REMOVE expires") {
				delete(it, "expires")
			}
			vals := tx.Update.ExpressionAttributeValues
			for _, mapping := range []struct{ valKey, attr string }{
				{":owner", "launch_owner"},
				{":pending", "launch_state"},
				{":state", "launch_state"},
				{":rejected", "launch_state"},
				{":finished", "launch_state"},
				{":request", "launch_request"},
				{":started", "started"},
				{":code", "rejection_code"},
				{":request_id", "launch_request_id"},
				{":response", "launch_response"},
				{":task", "task_arn"},
				{":expires", "expires"},
			} {
				if v, ok := vals[mapping.valKey]; ok && (strings.Contains(expr, mapping.attr+"="+mapping.valKey) || strings.Contains(expr, mapping.attr+" = "+mapping.valKey)) {
					it[mapping.attr] = v
				}
			}
			if strings.Contains(expr, "launched_at=if_not_exists(launched_at, :launched_at)") {
				if _, exists := it["launched_at"]; !exists {
					if v, ok := vals[":launched_at"]; ok {
						it["launched_at"] = v
					}
				}
			}
			if strings.Contains(expr, "expires=if_not_exists(expires, :fin_expires)") {
				if _, exists := it["expires"]; !exists {
					if v, ok := vals[":fin_expires"]; ok {
						it["expires"] = v
					}
				}
			}
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func TestPartitionAndFinishArchivesManagedLaunchRowsWithTTL(t *testing.T) {
	if got := maintenance.PartitionFor("finished/sfn-123"); got != "lifecycle-writer" {
		t.Fatalf("PartitionFor(finished/) = %q, want lifecycle-writer", got)
	}
	db := newMemoryLifecycleDB(true)
	store := maintenance.Store{API: db, Table: "lifecycle"}
	ctx := context.Background()

	// 1. Non-launch writer (LambdaWriter) is deleted on Finish.
	lw := maintenance.LambdaWriter("lambda-1", time.Now())
	if err := store.Register(ctx, lw, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, lw.ID); err != nil {
		t.Fatal(err)
	}
	if len(db.items) != 0 {
		t.Fatalf("non-launch writer was not deleted: %+v", db.items)
	}

	// 2. Managed launch row is atomically moved from writer/<id> -> finished/<id> with TTL.
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:review"
	in := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("run-1"), Input: aws.String(`{"ok":true}`)}
	wantExecARN := "arn:aws:states:us-east-1:111122223333:execution:review:run-1"
	starter := sfnStarterFunc(func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
		return &sfn.StartExecutionOutput{ExecutionArn: aws.String(wantExecARN)}, nil
	})
	out, err := store.StartExecution(ctx, starter, in)
	if err != nil || out == nil {
		t.Fatalf("StartExecution = %v, %v", out, err)
	}
	id := maintenance.ExecutionWriterID(aws.ToString(out.ExecutionArn))
	if err := store.Finish(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, exists := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]; exists {
		t.Fatal("writer/<id> was not deleted by Finish")
	}
	fin := db.items[db.itemKey("lifecycle-writer", "finished/"+id)]
	if fin == nil {
		t.Fatal("finished/<id> row was not archived")
	}
	if state := fin["launch_state"].(*types.AttributeValueMemberS).Value; state != "finished" {
		t.Fatalf("archived launch_state = %q, want finished", state)
	}
	expStr := fin["expires"].(*types.AttributeValueMemberN).Value
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp <= time.Now().Add(89*24*time.Hour).Unix() {
		t.Fatalf("archived expires = %q, want ~90d TTL", expStr)
	}

	// 3. Writers() scans only writer/ prefix and returns empty.
	writers, err := store.Writers(ctx)
	if err != nil || len(writers) != 0 {
		t.Fatalf("Writers = %+v, %v", writers, err)
	}
	if len(db.queryCalls) == 0 || db.queryCalls[len(db.queryCalls)-1] != "lifecycle-writer|writer/" {
		t.Fatalf("Writers queryCalls = %v", db.queryCalls)
	}

	// 4. Re-entry hits finished/<id> and returns cached response without relaunching.
	var called atomic.Int32
	reentryStarter := sfnStarterFunc(func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
		called.Add(1)
		return nil, errors.New("should not invoke")
	})
	again, err := store.StartExecution(ctx, reentryStarter, in)
	if err != nil || aws.ToString(again.ExecutionArn) != aws.ToString(out.ExecutionArn) || called.Load() != 0 {
		t.Fatalf("reentry = %v, %v, called=%d", again, err, called.Load())
	}

	// 5. Idempotent Finish on already-archived row leaves finished/<id> intact.
	if err := store.Finish(ctx, id); err != nil {
		t.Fatal(err)
	}
	if db.items[db.itemKey("lifecycle-writer", "finished/"+id)] == nil {
		t.Fatal("idempotent Finish deleted finished/<id>")
	}
}

func TestFinishHandlesConcurrentArchiveConflict(t *testing.T) {
	db := newMemoryLifecycleDB(true)
	store := maintenance.Store{API: db, Table: "lifecycle"}
	ctx := context.Background()
	w := maintenance.Writer{ID: "sfn-concurrent", Kind: "sfn", Native: "arn", Pin: "p", Request: `{"name":"x"}`, LaunchState: "launched"}
	if err := store.Register(ctx, w, true); err != nil {
		t.Fatal(err)
	}
	// Simulate another caller winning Finish between GetItem and TransactWriteItems.
	db.txHook = func(_ int, in *dynamodb.TransactWriteItemsInput) error {
		if len(in.TransactItems) == 2 && in.TransactItems[0].Delete != nil && in.TransactItems[1].Put != nil {
			delete(db.items, db.itemKey("lifecycle-writer", "writer/"+w.ID))
			db.items[db.itemKey("lifecycle-writer", "finished/"+w.ID)] = in.TransactItems[1].Put.Item
			return &types.TransactionCanceledException{
				CancellationReasons: []types.CancellationReason{
					{Code: aws.String("ConditionalCheckFailed")},
					{Code: aws.String("None")},
				},
			}
		}
		return nil
	}
	if err := store.Finish(ctx, w.ID); err != nil {
		t.Fatalf("concurrent Finish failed: %v", err)
	}
}

func TestRejectedRowCarriesTTLAndClearsOnRetry(t *testing.T) {
	db := newMemoryLifecycleDB(true)
	store := maintenance.Store{API: db, Table: "lifecycle"}
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if db.txCount <= 3 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"denied"}`)
			return
		}
		fmt.Fprint(w, `{"executionArn":"arn:aws:states:us-east-1:111122223333:execution:review:retry-ttl","startDate":1}`)
	}))
	defer server.Close()
	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(server.URL), RetryMaxAttempts: 1}
	client := sfn.NewFromConfig(cfg)
	in := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"), Name: aws.String("retry-ttl"), Input: aws.String(`{}`)}

	if _, err := store.StartExecution(ctx, client, in); err == nil {
		t.Fatal("expected rejection error")
	}
	id := maintenance.ExecutionWriterID("arn:aws:states:us-east-1:111122223333:execution:review:retry-ttl")
	row := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]
	if row["launch_state"].(*types.AttributeValueMemberS).Value != "rejected" {
		t.Fatalf("unexpected state: %+v", row)
	}
	if _, hasTTL := row["expires"]; !hasTTL {
		t.Fatal("rejected row missing expires TTL")
	}

	// Retry clears expires when claiming rejected -> pending, and launched row has no expires.
	if _, err := store.StartExecution(ctx, client, in); err != nil {
		t.Fatalf("repaired retry failed: %v", err)
	}
	row = db.items[db.itemKey("lifecycle-writer", "writer/"+id)]
	if row["launch_state"].(*types.AttributeValueMemberS).Value != "launched" {
		t.Fatalf("unexpected state after retry: %+v", row)
	}
	if _, hasTTL := row["expires"]; hasTTL {
		t.Fatal("active launched row retained expires TTL from prior rejection")
	}

	// RejectPrepared also attaches expires TTL.
	db2 := newMemoryLifecycleDB(false)
	db2.items[db2.itemKey("lifecycle-writer", "writer/prep-1")] = map[string]types.AttributeValue{
		"pk":           maintenance.S("lifecycle-writer"),
		"sk":           maintenance.S("writer/prep-1"),
		"launch_state": maintenance.S("prepared"),
		"launch_owner": maintenance.S("owner-1"),
		"pin":          maintenance.S("pin-1"),
	}
	err := (maintenance.Store{API: db2, Table: "lifecycle"}).RejectPrepared(ctx, maintenance.Writer{ID: "prep-1", LaunchOwner: "owner-1", Pin: "pin-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, hasTTL := db2.items[db2.itemKey("lifecycle-writer", "writer/prep-1")]["expires"]; !hasTTL {
		t.Fatal("RejectPrepared row missing expires TTL")
	}
}

func TestLambdaWriterLeaseAndDeadlineClamping(t *testing.T) {
	now := time.Now()
	lw := maintenance.LambdaWriter("w-1", now)
	if lease := time.Unix(lw.NotBefore, 0).Sub(now); lease <= 895*time.Second || lease >= 15*time.Minute {
		t.Fatalf("LambdaWriter lease = %v, want strictly < 15m and > 895s", lease)
	}

	// Prepare a local HTTP test server acting as DynamoDB to capture PutItem/TransactWriteItems from Wrap/WrapWriter/WrapWithWriterDeadline.
	var lastNotBefore atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if items, ok := body["TransactItems"].([]any); ok && len(items) == 2 {
			put := items[1].(map[string]any)["Put"].(map[string]any)["Item"].(map[string]any)
			nb, _ := strconv.ParseInt(put["not_before"].(map[string]any)["N"].(string), 10, 64)
			lastNotBefore.Store(nb)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(srv.URL)}

	t.Run("Wrap with short deadline sets deadline+2m", func(t *testing.T) {
		lastNotBefore.Store(0)
		deadline := time.Now().Add(2 * time.Minute)
		ctx, cancel := context.WithDeadline(lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "req-short"}), deadline)
		defer cancel()
		h := maintenance.Wrap(func(ctx context.Context, _ json.RawMessage) error {
			return maintenance.Store{API: dynamodb.NewFromConfig(cfg), Table: "t"}.AuthorizeWrite(ctx)
		}, cfg, "t")
		if _, err := h.Invoke(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if got := lastNotBefore.Load(); got != deadline.Add(2*time.Minute).Unix() {
			t.Fatalf("not_before = %d, want %d", got, deadline.Add(2*time.Minute).Unix())
		}
	})

	t.Run("WrapWriter with 60s deadline sets not_before to deadline+2m", func(t *testing.T) {
		lastNotBefore.Store(0)
		deadline := time.Now().Add(60 * time.Second)
		ctx, cancel := context.WithDeadline(lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "req-writer-deadline"}), deadline)
		defer cancel()
		h := maintenance.WrapWriter(func(context.Context, json.RawMessage) error { return nil }, cfg, "t")
		if _, err := h.Invoke(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if got := lastNotBefore.Load(); got != deadline.Add(2*time.Minute).Unix() {
			t.Fatalf("WrapWriter not_before = %d, want %d", got, deadline.Add(2*time.Minute).Unix())
		}
	})

	t.Run("Wrap with 895s PrepareLambda deadline clamps strictly below 15m and above deadline", func(t *testing.T) {
		lastNotBefore.Store(0)
		start := time.Now()
		deadline := start.Add(895 * time.Second)
		ctx, cancel := context.WithDeadline(lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "req-prepare"}), deadline)
		defer cancel()
		h := maintenance.Wrap(func(ctx context.Context, _ json.RawMessage) error {
			return maintenance.Store{API: dynamodb.NewFromConfig(cfg), Table: "t"}.AuthorizeWrite(ctx)
		}, cfg, "t")
		if _, err := h.Invoke(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		got := lastNotBefore.Load()
		if got <= deadline.Unix() || got >= start.Add(15*time.Minute).Unix() {
			t.Fatalf("clamped not_before = %d (delta=%ds), want > %d (895s) and < %d (15m)", got, got-start.Unix(), deadline.Unix(), start.Add(15*time.Minute).Unix())
		}
	})

	t.Run("WrapWriter without deadline falls back below 15m", func(t *testing.T) {
		lastNotBefore.Store(0)
		start := time.Now()
		ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "req-nodeadline"})
		h := maintenance.WrapWriter(func(context.Context, json.RawMessage) error { return nil }, cfg, "t")
		if _, err := h.Invoke(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		got := lastNotBefore.Load()
		if got >= start.Add(15*time.Minute).Unix() || got < start.Add(895*time.Second).Unix() {
			t.Fatalf("fallback not_before = %d (delta=%ds), want < 15m and >= 895s", got, got-start.Unix())
		}
	})

	t.Run("WrapWithWriterDeadline without deadline still fails", func(t *testing.T) {
		ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "req-missing-deadline"})
		h := maintenance.WrapWithWriterDeadline(func(context.Context, json.RawMessage) error { return nil }, cfg, "t")
		if _, err := h.Invoke(ctx, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "deadline is required") {
			t.Fatalf("expected missing deadline error, got %v", err)
		}
	})
}

func TestTransactionConflictRetryAndConditionalNoRetry(t *testing.T) {
	t.Run("retries TransactionConflictException and mixed CancellationReasons properly", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		db.txHook = func(attempt int, _ *dynamodb.TransactWriteItemsInput) error {
			if attempt == 1 {
				return &types.TransactionConflictException{Message: aws.String("conflict")}
			}
			if attempt == 2 {
				return &types.TransactionCanceledException{
					CancellationReasons: []types.CancellationReason{
						{Code: aws.String("TransactionConflict")},
						{Code: aws.String("None")},
					},
				}
			}
			return nil
		}
		if err := store.Register(context.Background(), maintenance.LambdaWriter("tx-ok", time.Now()), false); err != nil {
			t.Fatalf("Register failed after transient conflicts: %v", err)
		}
		if db.txCount != 3 {
			t.Fatalf("txCount = %d, want 3", db.txCount)
		}
	})

	t.Run("does not retry mixed ConditionalCheckFailed and TransactionConflict", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		db.txHook = func(_ int, _ *dynamodb.TransactWriteItemsInput) error {
			return &types.TransactionCanceledException{
				CancellationReasons: []types.CancellationReason{
					{Code: aws.String("ConditionalCheckFailed")},
					{Code: aws.String("TransactionConflict")},
				},
			}
		}
		err := store.Register(context.Background(), maintenance.LambdaWriter("tx-cond", time.Now()), false)
		if !errors.Is(err, maintenance.ErrConflict) || db.txCount != 1 {
			t.Fatalf("err=%v txCount=%d, want ErrConflict on 1 attempt", err, db.txCount)
		}
	})

	t.Run("aborts backoff immediately on context cancellation", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		ctx, cancel := context.WithCancel(context.Background())
		db.txHook = func(_ int, _ *dynamodb.TransactWriteItemsInput) error {
			cancel()
			return &types.TransactionConflictException{Message: aws.String("conflict")}
		}
		err := store.Register(ctx, maintenance.LambdaWriter("tx-cancel", time.Now()), false)
		if !errors.Is(err, context.Canceled) || db.txCount != 1 {
			t.Fatalf("err=%v txCount=%d, want context.Canceled after 1 attempt", err, db.txCount)
		}
	})
}

func TestRecursionCapsTerminateEnsureAndRunLaunch(t *testing.T) {
	t.Run("Ensure caps ErrConflict loop", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		db.txHook = func(_ int, _ *dynamodb.TransactWriteItemsInput) error {
			return &types.TransactionCanceledException{
				CancellationReasons: []types.CancellationReason{{Code: aws.String("None")}, {Code: aws.String("ConditionalCheckFailed")}},
			}
		}
		err := (maintenance.Store{API: db, Table: "lifecycle"}).Ensure(context.Background(), maintenance.Writer{ID: "w-cap", Kind: "sfn", Native: "arn", Pin: "p"}, true)
		if !errors.Is(err, maintenance.ErrConflict) || db.txCount != 4 {
			t.Fatalf("Ensure err=%v txCount=%d, want ErrConflict with 4 attempts", err, db.txCount)
		}
	})

	t.Run("runLaunch caps claim conflicts", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		machine := "arn:aws:states:us-east-1:111122223333:stateMachine:review"
		in := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("cap-test"), Input: aws.String(`{}`)}
		id := maintenance.ExecutionWriterID(strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":cap-test")
		starter := sfnStarterFunc(func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
			return &sfn.StartExecutionOutput{ExecutionArn: aws.String("arn:aws:states:us-east-1:111122223333:execution:review:cap-test")}, nil
		})
		store := maintenance.Store{API: db, Table: "lifecycle"}
		if _, err := store.StartExecution(context.Background(), starter, in); err != nil {
			t.Fatal(err)
		}
		// Reset to prepared and test cap with racing DB wrapper.
		rawReq := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]["launch_request"]
		pin := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]["pin"]
		db2 := &racedClaimDB{
			inner: newMemoryLifecycleDB(true),
			id:    id,
			req:   rawReq.(*types.AttributeValueMemberS).Value,
			pin:   pin.(*types.AttributeValueMemberS).Value,
		}
		_, err := (maintenance.Store{API: db2, Table: "lifecycle"}).StartExecution(context.Background(), starter, in)
		if !errors.Is(err, maintenance.ErrConflict) || db2.claims != 4 {
			t.Fatalf("runLaunch err=%v claims=%d, want ErrConflict after 4 attempts", err, db2.claims)
		}
	})
}

type racedClaimDB struct {
	inner  *memoryLifecycleDB
	id     string
	req    string
	pin    string
	claims int
	reads  int
}

func (r *racedClaimDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	sk := in.Key["sk"].(*types.AttributeValueMemberS).Value
	if sk == maintenance.Control {
		return r.inner.GetItem(ctx, in, opts...)
	}
	if sk == "finished/"+r.id {
		return &dynamodb.GetItemOutput{}, nil
	}
	r.reads++
	state := "prepared"
	if r.reads%3 == 0 {
		state = "pending" // winnerItem check after failed claim
	}
	return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
		"pk":             maintenance.S("lifecycle-writer"),
		"sk":             maintenance.S("writer/" + r.id),
		"native":         maintenance.S("arn:aws:states:us-east-1:111122223333:execution:review:cap-test"),
		"pin":            maintenance.S(r.pin),
		"launch_request": maintenance.S(r.req),
		"launch_state":   maintenance.S(state),
	}}, nil
}

func (r *racedClaimDB) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return r.inner.Query(ctx, in, opts...)
}

func (r *racedClaimDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if len(in.TransactItems) == 2 && in.TransactItems[1].Update != nil {
		r.claims++
		return nil, &types.TransactionCanceledException{
			CancellationReasons: []types.CancellationReason{{Code: aws.String("None")}, {Code: aws.String("ConditionalCheckFailed")}},
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func TestLostLaunchReplyPreSendExecutionAlreadyExistsPausedAndKept(t *testing.T) {
	t.Run("pre-transport SDK failure marks rejected instead of uncertain", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(500)
		}))
		defer srv.Close()
		cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(srv.URL), RetryMaxAttempts: 1}
		cfg.APIOptions = append(cfg.APIOptions, func(stack *middleware.Stack) error {
			return stack.Serialize.Add(middleware.SerializeMiddlewareFunc("FailSerialize", func(context.Context, middleware.SerializeInput, middleware.SerializeHandler) (middleware.SerializeOutput, middleware.Metadata, error) {
				return middleware.SerializeOutput{}, middleware.Metadata{}, errors.New("synthetic pre-send serialization failure")
			}), middleware.Before)
		})
		in := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"), Name: aws.String("presend-fail"), Input: aws.String(`{}`)}
		if _, err := store.StartExecution(context.Background(), sfn.NewFromConfig(cfg), in); err == nil {
			t.Fatal("expected pre-send error")
		}
		if calls.Load() != 0 {
			t.Fatalf("transport was called %d times", calls.Load())
		}
		id := maintenance.ExecutionWriterID("arn:aws:states:us-east-1:111122223333:execution:review:presend-fail")
		row := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]
		if row["launch_state"].(*types.AttributeValueMemberS).Value != "rejected" || row["rejection_code"].(*types.AttributeValueMemberS).Value != "PreSendError" {
			t.Fatalf("expected rejected/PreSendError, got %+v", row)
		}
	})

	t.Run("ExecutionAlreadyExists on SFN reentry reconciles state to launched while returning ExecutionAlreadyExists", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		in := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"), Name: aws.String("already-exists"), Input: aws.String(`{}`)}

		attempt := 0
		starter := sfnStarterFunc(func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
			attempt++
			if attempt == 1 {
				return nil, errors.New("lost reply")
			}
			return nil, &st.ExecutionAlreadyExists{Message: aws.String("already exists")}
		})

		if _, err := store.StartExecution(context.Background(), starter, in); err == nil {
			t.Fatal("expected unconfirmed error")
		}
		id := maintenance.ExecutionWriterID("arn:aws:states:us-east-1:111122223333:execution:review:already-exists")
		if state := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]["launch_state"].(*types.AttributeValueMemberS).Value; state != "uncertain" {
			t.Fatalf("state = %q, want uncertain", state)
		}

		// Re-entry gets ExecutionAlreadyExists -> returns ExecutionAlreadyExists AND reconciles launch_state=launched.
		_, err := store.StartExecution(context.Background(), starter, in)
		var already *st.ExecutionAlreadyExists
		if !errors.As(err, &already) {
			t.Fatalf("err = %v, want ExecutionAlreadyExists", err)
		}
		row := db.items[db.itemKey("lifecycle-writer", "writer/"+id)]
		if row["launch_state"].(*types.AttributeValueMemberS).Value != "launched" {
			t.Fatalf("reconciled state = %q, want launched", row["launch_state"].(*types.AttributeValueMemberS).Value)
		}
		if _, hasResp := row["launch_response"]; hasResp {
			t.Fatal("ExecutionAlreadyExists should not write null launch_response")
		}
		if _, hasLaunchedAt := row["launched_at"]; !hasLaunchedAt {
			t.Fatal("ExecutionAlreadyExists reconciliation did not set launched_at")
		}

		// Closed gate during re-entry returns ErrPaused.
		db.open = false
		if _, err := store.StartExecution(context.Background(), starter, in); !errors.Is(err, maintenance.ErrPaused) {
			t.Fatalf("closed-gate reentry err = %v, want ErrPaused", err)
		}
	})
}

type sfnStarterFunc func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)

func (f sfnStarterFunc) StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return f(ctx, in, opts...)
}

func TestFinishTOCTOUDoesNotClobberLaunchResponseOrLaunchedAt(t *testing.T) {
	t.Run("retries when runLaunch saves launch_response and launched_at between GetItem and TransactWriteItems", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		ctx := context.Background()

		w := maintenance.Writer{
			ID:          "sfn-toctou",
			Kind:        "sfn",
			Native:      "arn:aws:states:us-east-1:111122223333:execution:review:toctou",
			Pin:         "pin-1",
			Request:     `{"name":"toctou"}`,
			LaunchOwner: "owner-1",
			LaunchState: "pending",
		}
		if err := store.Register(ctx, w, true); err != nil {
			t.Fatal(err)
		}

		// Simulate runLaunch saving launch_state="launched", launch_response,
		// launched_at, and task_arn right after Finish's first GetItem read
		// "pending" and before Finish's first TransactWriteItems executes.
		wantResp := `{"executionArn":"arn:aws:states:us-east-1:111122223333:execution:review:toctou"}`
		wantLaunchedAt := "1795893600"
		wantTaskARN := "arn:aws:ecs:us-east-1:111122223333:task/cluster/abc"
		injected := false
		db.txHook = func(_ int, in *dynamodb.TransactWriteItemsInput) error {
			if !injected && len(in.TransactItems) == 2 && in.TransactItems[0].Delete != nil {
				injected = true
				row := db.items[db.itemKey("lifecycle-writer", "writer/"+w.ID)]
				row["launch_state"] = maintenance.S("launched")
				row["launch_response"] = maintenance.S(wantResp)
				row["launched_at"] = &types.AttributeValueMemberN{Value: wantLaunchedAt}
				row["task_arn"] = maintenance.S(wantTaskARN)
			}
			return nil
		}

		if err := store.Finish(ctx, w.ID); err != nil {
			t.Fatalf("Finish failed under TOCTOU race: %v", err)
		}
		if !injected {
			t.Fatal("expected TOCTOU hook to trigger")
		}
		if _, exists := db.items[db.itemKey("lifecycle-writer", "writer/"+w.ID)]; exists {
			t.Fatal("writer/<id> was not deleted after retry")
		}
		fin := db.items[db.itemKey("lifecycle-writer", "finished/"+w.ID)]
		if fin == nil {
			t.Fatal("finished/<id> was not created")
		}
		if got := fin["launch_state"].(*types.AttributeValueMemberS).Value; got != "finished" {
			t.Fatalf("launch_state = %q, want finished", got)
		}
		if got, ok := fin["launch_response"].(*types.AttributeValueMemberS); !ok || got.Value != wantResp {
			t.Fatalf("launch_response was clobbered: %+v", fin["launch_response"])
		}
		if got, ok := fin["launched_at"].(*types.AttributeValueMemberN); !ok || got.Value != wantLaunchedAt {
			t.Fatalf("launched_at was clobbered: %+v", fin["launched_at"])
		}
		if got, ok := fin["task_arn"].(*types.AttributeValueMemberS); !ok || got.Value != wantTaskARN {
			t.Fatalf("task_arn was clobbered: %+v", fin["task_arn"])
		}
	})

	t.Run("does not overwrite existing finished/<id> when Put condition fails", func(t *testing.T) {
		db := newMemoryLifecycleDB(true)
		store := maintenance.Store{API: db, Table: "lifecycle"}
		ctx := context.Background()

		w := maintenance.Writer{
			ID:          "sfn-existing-fin",
			Kind:        "sfn",
			Native:      "arn",
			Pin:         "p",
			Request:     `{"name":"x"}`,
			LaunchState: "launched",
		}
		if err := store.Register(ctx, w, true); err != nil {
			t.Fatal(err)
		}
		// Pre-populate finished/<id> with authoritative launch_response.
		db.items[db.itemKey("lifecycle-writer", "finished/"+w.ID)] = map[string]types.AttributeValue{
			"pk":              maintenance.S("lifecycle-writer"),
			"sk":              maintenance.S("finished/" + w.ID),
			"launch_request":  maintenance.S(w.Request),
			"launch_state":    maintenance.S("finished"),
			"launch_response": maintenance.S(`{"executionArn":"keep-me"}`),
		}
		err := store.Finish(ctx, w.ID)
		if !errors.Is(err, maintenance.ErrConflict) {
			t.Fatalf("expected ErrConflict when finished/<id> already exists alongside writer/<id>, got %v", err)
		}
		fin := db.items[db.itemKey("lifecycle-writer", "finished/"+w.ID)]
		if got := fin["launch_response"].(*types.AttributeValueMemberS).Value; got != `{"executionArn":"keep-me"}` {
			t.Fatalf("existing finished/<id> was overwritten: %q", got)
		}
	})

	t.Run("concurrent StartExecution save and Finish never loses launch_response or launched_at", func(t *testing.T) {
		for iter := 0; iter < 15; iter++ {
			db := newMemoryLifecycleDB(true)
			var mu sync.Mutex
			syncDB := &lockedLifecycleDB{inner: db, mu: &mu}
			store := maintenance.Store{API: syncDB, Table: "lifecycle"}
			ctx := context.Background()

			machine := "arn:aws:states:us-east-1:111122223333:stateMachine:review"
			name := fmt.Sprintf("race-%d", iter)
			in := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String(name), Input: aws.String(`{"ok":true}`)}
			wantARN := "arn:aws:states:us-east-1:111122223333:execution:review:" + name
			id := maintenance.ExecutionWriterID(wantARN)

			ready := make(chan struct{})
			proceed := make(chan struct{})
			starter := sfnStarterFunc(func(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
				close(ready)
				<-proceed
				return &sfn.StartExecutionOutput{ExecutionArn: aws.String(wantARN)}, nil
			})

			var wg sync.WaitGroup
			var launchErr, finishErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, launchErr = store.StartExecution(ctx, starter, in)
			}()
			go func() {
				defer wg.Done()
				<-ready
				close(proceed)
				finishErr = store.Finish(ctx, id)
			}()
			wg.Wait()

			if launchErr != nil {
				t.Fatalf("iter %d StartExecution err = %v", iter, launchErr)
			}
			if finishErr != nil {
				t.Fatalf("iter %d Finish err = %v", iter, finishErr)
			}
			fin := db.items[db.itemKey("lifecycle-writer", "finished/"+id)]
			if fin == nil {
				t.Fatalf("iter %d finished/<id> missing", iter)
			}
			if _, ok := fin["launch_response"].(*types.AttributeValueMemberS); !ok {
				t.Fatalf("iter %d launch_response missing in finished/<id>: %+v", iter, fin)
			}
			if _, ok := fin["launched_at"].(*types.AttributeValueMemberN); !ok {
				t.Fatalf("iter %d launched_at missing in finished/<id>: %+v", iter, fin)
			}
		}
	})
}

type lockedLifecycleDB struct {
	inner *memoryLifecycleDB
	mu    *sync.Mutex
}

func (l *lockedLifecycleDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner.GetItem(ctx, in, opts...)
}

func (l *lockedLifecycleDB) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner.Query(ctx, in, opts...)
}

func (l *lockedLifecycleDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner.TransactWriteItems(ctx, in, opts...)
}
