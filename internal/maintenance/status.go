package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"os"
)

// DeferStatus acknowledges SQS only after its exact private envelope has been
// retained in encrypted control storage without TTL. DLQ deliveries use the same
// durable route, so maintenance can outlast either queue's retention period.
func (s Store) DeferStatus(ctx context.Context, raw []byte) (bool, error) {
	queue, dlq := os.Getenv("MAR_STATUS_QUEUE_ARN"), os.Getenv("MAR_STATUS_DLQ_ARN")
	if queue == "" {
		return false, nil
	}
	var batch events.SQSEvent
	if json.Unmarshal(raw, &batch) != nil || len(batch.Records) != 1 {
		return false, nil
	}
	m := &batch.Records[0]
	if m.EventSource != "aws:sqs" || (m.EventSourceARN != queue && m.EventSourceARN != dlq) || m.MessageId == "" || m.Attributes["MessageGroupId"] != "review-status" {
		return false, nil
	}
	m.EventSourceARN = queue
	canonical, _ := json.Marshal(batch)
	sum := sha256.Sum256(canonical)
	key := Key("status/" + fmt.Sprintf("%020s", m.Attributes["SentTimestamp"]) + "/" + hex.EncodeToString(sum[:]))
	key["data"] = S(string(canonical))
	_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Put: &types.Put{TableName: aws.String(s.Table), Item: key, ConditionExpression: aws.String("attribute_not_exists(pk) OR #data=:same"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]types.AttributeValue{":same": S(string(canonical))}}}}})
	return true, e
}

// InvocationParent is used only on private internal writer handlers. It cannot
// select a bypass unless the retained controller authorized that exact execution.
func InvocationParent(raw []byte) string {
	var event struct {
		ExecutionARN string `json:"execution_arn"`
	}
	if json.Unmarshal(raw, &event) == nil && event.ExecutionARN != "" {
		return event.ExecutionARN
	}
	var batch events.SQSEvent
	if json.Unmarshal(raw, &batch) == nil && len(batch.Records) == 1 && batch.Records[0].EventSource == "aws:sqs" {
		var env struct {
			Event struct {
				ExecutionARN string `json:"execution_arn"`
			} `json:"event"`
		}
		if json.Unmarshal([]byte(batch.Records[0].Body), &env) == nil {
			return env.Event.ExecutionARN
		}
	}
	return ""
}

var ErrStatusUnavailable = errors.New("queued status could not be retained; delivery remains unacknowledged")

func statusDLQ(raw []byte) bool {
	arn := os.Getenv("MAR_STATUS_DLQ_ARN")
	if arn == "" {
		return false
	}
	var batch events.SQSEvent
	return json.Unmarshal(raw, &batch) == nil && len(batch.Records) == 1 && batch.Records[0].EventSource == "aws:sqs" && batch.Records[0].EventSourceARN == arn
}
