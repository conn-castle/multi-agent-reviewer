package lifecycle

import (
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"time"
)

func (s Store) Record(ctx context.Context, key string, value any, before any) error {
	item := maintenance.Key(key)
	item["data"] = maintenance.S(string(mustJSON(value)))
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if before != nil {
		p.ConditionExpression = aws.String("#data=:before")
		p.ExpressionAttributeNames = map[string]string{"#data": "data"}
		p.ExpressionAttributeValues = map[string]types.AttributeValue{":before": maintenance.S(string(mustJSON(before)))}
	}
	_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Put: p}}})
	if maintenance.Conflict(e) {
		return ErrStale
	}
	return e
}
func (s Store) DeleteRecord(ctx context.Context, key string) error {
	_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Delete: &types.Delete{TableName: aws.String(s.Table), Key: maintenance.Key(key)}}}})
	return e
}

var ErrTaskPending = errors.New("previous bounded lifecycle task has not confirmed termination")

func (s Store) taskFree(ctx context.Context, execution string) error {
	rows, e := s.query(ctx, "task/")
	if e != nil {
		return e
	}
	pending := false
	for _, row := range rows {
		raw, ok := row["data"].(*types.AttributeValueMemberS)
		if !ok {
			return errors.New("lifecycle task ownership record is invalid")
		}
		var task taskOwner
		if e = decode([]byte(raw.Value), &task); e != nil {
			return e
		}
		if task.Execution == "" || task.NotBefore <= 0 {
			return errors.New("lifecycle task ownership record is incomplete")
		}
		if task.Execution == execution && task.NotBefore > nowUnix() {
			pending = true
		}
	}
	if pending {
		return ErrTaskPending
	}
	return nil
}

func nowUnix() int64 { return time.Now().Unix() }
