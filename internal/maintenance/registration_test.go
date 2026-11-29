package maintenance_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func TestRegistrationCancellationLogging(t *testing.T) {
	const writerID = "private-writer-id"
	const token = "private-writer-token"
	const taskARN = "arn:aws:ecs:us-east-1:111122223333:task/cluster/private-task"
	const item = "private-cancellation-item"
	const message = "private-cancellation-message"

	for _, operation := range []struct {
		name, kind                  string
		refusedWrite, successWrites int
		write                       func(context.Context, maintenance.Store) error
		isRefusal                   func(error) bool
	}{
		{"register", "lambda", 1, 1, func(ctx context.Context, store maintenance.Store) error {
			return store.Register(ctx, maintenance.Writer{ID: writerID, Kind: "lambda", Token: token, TaskARN: taskARN}, false)
		}, func(err error) bool { return errors.Is(err, maintenance.ErrConflict) }},
		{"claim_native_launch", "sfn", 2, 3, func(ctx context.Context, store maintenance.Store) error {
			_, err := store.StartExecution(ctx, registrationExecutionStarter{}, &sfn.StartExecutionInput{
				StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"),
				Name:            aws.String("refusal-test"),
			})
			return err
		}, func(err error) bool {
			return err != nil && strings.HasPrefix(err.Error(), "native launch is already registered or unconfirmed")
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, test := range []struct {
				name   string
				codes  []string
				level  string
				paused bool
			}{
				{"transaction_conflict", []string{"TransactionConflict", "None"}, "WARN", false},
				{"failed_condition", []string{"None", "ConditionalCheckFailed"}, "INFO", false},
				{"paused", []string{"ConditionalCheckFailed", "None"}, "", true},
				{"success", nil, "", false},
			} {
				t.Run(test.name, func(t *testing.T) {
					db := &registrationDB{open: !test.paused}
					if len(test.codes) != 0 {
						db.refusedWrite = operation.refusedWrite
						if test.name == "transaction_conflict" {
							db.conflictCount = 5
						}
						db.canceled = &types.TransactionCanceledException{}
						for _, code := range test.codes {
							db.canceled.CancellationReasons = append(db.canceled.CancellationReasons, types.CancellationReason{
								Code: aws.String(code), Message: aws.String(message),
								Item: map[string]types.AttributeValue{"sk": maintenance.S(item)},
							})
						}
					}

					var logs bytes.Buffer
					previous := slog.Default()
					slog.SetDefault(logctx.New(&logs, "registration-test"))
					t.Cleanup(func() { slog.SetDefault(previous) })
					ctx := logctx.With(t.Context(), logctx.LambdaRequestID, "registration-request")
					err := operation.write(ctx, maintenance.Store{API: db, Table: "fixture"})
					switch {
					case test.paused:
						if !errors.Is(err, maintenance.ErrPaused) {
							t.Fatalf("error = %v, want ErrPaused", err)
						}
					case len(test.codes) != 0:
						if !operation.isRefusal(err) {
							t.Fatalf("expected registration refusal, got %v", err)
						}
					default:
						if err != nil {
							t.Fatal(err)
						}
					}
					wantWrites := operation.successWrites
					if db.canceled != nil {
						wantWrites = operation.refusedWrite
						if db.conflictCount > 1 {
							wantWrites = operation.refusedWrite + db.conflictCount - 1
						}
					}
					if db.writes != wantWrites {
						t.Errorf("transaction count = %d, want %d", db.writes, wantWrites)
					}
					if test.paused || len(test.codes) == 0 {
						if logs.Len() != 0 {
							t.Fatalf("expected no log record, got %s", &logs)
						}
						return
					}
					for _, private := range []string{item, message, writerID, token, "arn:aws:"} {
						if strings.Contains(logs.String(), private) {
							t.Errorf("log exposed %q: %s", private, &logs)
						}
					}
					records := logctxtest.Lines(t, logs.Bytes())
					if len(records) != 1 {
						t.Fatalf("got %d log records, want 1: %s", len(records), &logs)
					}
					record := records[0]
					if record["msg"] != "maintenance_registration_cancelled" || record["level"] != test.level ||
						record["operation"] != operation.name || record["writer_kind"] != operation.kind ||
						record[logctx.LambdaRequestID] != "registration-request" {
						t.Errorf("unexpected log record: %v", record)
					}
					codes, _ := record["cancellation_reason_codes"].([]any)
					if !slices.EqualFunc(codes, test.codes, func(a any, b string) bool { return a == b }) {
						t.Errorf("cancellation reason codes = %v, want %v", codes, test.codes)
					}
				})
			}
		})
	}
}

func TestRegistrationCancellationLoggingBeyondConflicts(t *testing.T) {
	capture := func(t *testing.T) *bytes.Buffer {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(logctx.New(&logs, "registration-test"))
		t.Cleanup(func() { slog.SetDefault(previous) })
		return &logs
	}
	cancelled := func(codes ...string) *types.TransactionCanceledException {
		c := &types.TransactionCanceledException{}
		for _, code := range codes {
			c.CancellationReasons = append(c.CancellationReasons, types.CancellationReason{Code: aws.String(code)})
		}
		return c
	}
	writer := maintenance.Writer{ID: "writer", Kind: "lambda"}

	t.Run("another cancellation is recorded with screened codes", func(t *testing.T) {
		logs := capture(t)
		db := &registrationDB{open: true, refusedWrite: 1, canceled: cancelled("ThrottlingError", "not a code")}
		err := maintenance.Store{API: db, Table: "fixture"}.Register(t.Context(), writer, false)
		if err == nil || errors.Is(err, maintenance.ErrConflict) || errors.Is(err, maintenance.ErrPaused) {
			t.Fatalf("error = %v, want the cancelled write's own failure", err)
		}
		records := logctxtest.Lines(t, logs.Bytes())
		if len(records) != 1 {
			t.Fatalf("got %d log records, want 1: %s", len(records), logs)
		}
		codes, _ := records[0]["cancellation_reason_codes"].([]any)
		if !slices.Equal(codes, []any{"ThrottlingError", ""}) || records[0]["level"] != "WARN" {
			t.Errorf("level = %v, cancellation reason codes = %v; want a Warn with the code and an empty placeholder", records[0]["level"], codes)
		}
	})

	t.Run("a transient conflict recovers within retry budget without logging", func(t *testing.T) {
		logs := capture(t)
		db := &registrationDB{open: true, refusedWrite: 1, conflictCount: 2, canceled: cancelled("TransactionConflict", "None")}
		_, err := maintenance.Store{API: db, Table: "fixture"}.StartExecution(t.Context(), registrationExecutionStarter{}, &sfn.StartExecutionInput{
			StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"),
			Name:            aws.String("refusal-test"),
		})
		if err != nil || logs.Len() != 0 || db.writes != 5 {
			t.Fatalf("error = %v, writes = %d, logs = %s; want transient recovery with 0 warnings", err, db.writes, logs.String())
		}
	})

	t.Run("an exhausted conflict that launch registration recovers from is recorded", func(t *testing.T) {
		logs := capture(t)
		db := &registrationDB{open: true, refusedWrite: 1, conflictCount: 5, canceled: cancelled("TransactionConflict", "None")}
		_, err := maintenance.Store{API: db, Table: "fixture"}.StartExecution(t.Context(), registrationExecutionStarter{}, &sfn.StartExecutionInput{
			StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"),
			Name:            aws.String("refusal-test"),
		})
		records := logctxtest.Lines(t, logs.Bytes())
		if err != nil || len(records) != 1 || records[0]["operation"] != "register" {
			t.Fatalf("error = %v, records = %v; want success and one record of the cancelled registration", err, records)
		}
	})

	t.Run("another cancellation of the launch claim is recorded", func(t *testing.T) {
		logs := capture(t)
		db := &registrationDB{open: true, refusedWrite: 2, canceled: cancelled("None", "ThrottlingError")}
		_, err := maintenance.Store{API: db, Table: "fixture"}.StartExecution(t.Context(), registrationExecutionStarter{}, &sfn.StartExecutionInput{
			StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"),
			Name:            aws.String("refusal-test"),
		})
		records := logctxtest.Lines(t, logs.Bytes())
		if err == nil || len(records) != 1 || records[0]["operation"] != "claim_native_launch" {
			t.Fatalf("error = %v, records = %v; want a failure and one record of the cancelled claim", err, records)
		}
	})

	t.Run("a cancellation is recorded when the pause cannot be read", func(t *testing.T) {
		logs := capture(t)
		db := &registrationDB{open: true, refusedWrite: 1, conflictCount: 5, canceled: cancelled("TransactionConflict", "None"), gateErr: errors.New("gate read failed")}
		err := maintenance.Store{API: db, Table: "fixture"}.Register(t.Context(), writer, false)
		if records := logctxtest.Lines(t, logs.Bytes()); !errors.Is(err, db.gateErr) || len(records) != 1 {
			t.Fatalf("error = %v, records = %v; want the gate read failure and one record", err, records)
		}
	})
}

type registrationDB struct {
	maintenance.API
	open                 bool
	writes, refusedWrite int
	conflictCount        int
	canceled             *types.TransactionCanceledException
	writer               map[string]types.AttributeValue
	gateErr              error
}

func (d *registrationDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if in.Key["sk"].(*types.AttributeValueMemberS).Value == maintenance.Control {
		if d.gateErr != nil {
			return nil, d.gateErr
		}
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
			"admission_open": &types.AttributeValueMemberBOOL{Value: d.open},
			"writers_open":   &types.AttributeValueMemberBOOL{Value: d.open},
		}}, nil
	}
	return &dynamodb.GetItemOutput{Item: d.writer}, nil
}

func (d *registrationDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	d.writes++
	if d.refusedWrite > 0 {
		count := d.conflictCount
		if count <= 0 {
			count = 1
		}
		if d.writes >= d.refusedWrite && d.writes < d.refusedWrite+count {
			return nil, d.canceled
		}
	}
	for _, write := range in.TransactItems {
		if write.Put != nil {
			d.writer = write.Put.Item
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

type registrationExecutionStarter struct{}

func (registrationExecutionStarter) StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return &sfn.StartExecutionOutput{
		ExecutionArn: aws.String("arn:aws:states:us-east-1:111122223333:execution:review:refusal-test"),
	}, nil
}
