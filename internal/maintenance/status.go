package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	// StatusGroup is the legacy shared FIFO MessageGroupId for statusqueue deliveries.
	StatusGroup = "review-status"
	// StatusGroupPrefix prefixes per-run and per-execution FIFO MessageGroupIds.
	StatusGroupPrefix = "review-status/"
)

// ValidStatusGroup reports whether group is the legacy shared group or a valid
// scoped SQS FIFO MessageGroupId under StatusGroupPrefix.
func ValidStatusGroup(group string) bool {
	if group == StatusGroup {
		return true
	}
	if !strings.HasPrefix(group, StatusGroupPrefix) || len(group) <= len(StatusGroupPrefix) || len(group) > 128 {
		return false
	}
	for i := 0; i < len(group); i++ {
		c := group[i]
		// SQS FIFO MessageGroupId allows printable ASCII without whitespace (0x21..0x7E).
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// StatusRecord decodes a single-record status delivery from the main queue or
// its configured DLQ. reject names why a delivery is unusable; an accepted
// record carries the main queue ARN used by saved envelopes and receipts.
// fromDLQ reports the original source even when the record is rejected.
func StatusRecord(raw []byte, queue, dlq string) (m events.SQSMessage, fromDLQ bool, reject string) {
	var batch events.SQSEvent
	if json.Unmarshal(raw, &batch) != nil || len(batch.Records) != 1 {
		return m, false, "expected_one_sqs_record"
	}
	m = batch.Records[0]
	fromDLQ = dlq != "" && m.EventSource == "aws:sqs" && m.EventSourceARN == dlq
	if queue == "" || m.EventSource != "aws:sqs" || (!fromDLQ && m.EventSourceARN != queue) || m.MessageId == "" || !ValidStatusGroup(m.Attributes["MessageGroupId"]) {
		return m, fromDLQ, "source_or_group_invalid"
	}
	m.EventSourceARN = queue
	return m, fromDLQ, ""
}

// DeferStatus acknowledges SQS only after its exact private envelope has been
// retained in encrypted control storage without TTL. DLQ deliveries use the same
// durable route, so maintenance can outlast either queue's retention period.
func (s Store) DeferStatus(ctx context.Context, raw []byte) (bool, error) {
	m, _, reject := StatusRecord(raw, os.Getenv("MAR_STATUS_QUEUE_ARN"), os.Getenv("MAR_STATUS_DLQ_ARN"))
	if reject != "" {
		return false, nil
	}
	canonical, _ := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{m}})
	sum := sha256.Sum256(canonical)
	key := Key("status/" + fmt.Sprintf("%020s", m.Attributes["SentTimestamp"]) + "/" + hex.EncodeToString(sum[:]))
	key["data"] = S(string(canonical))
	_, e := transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Put: &types.Put{TableName: aws.String(s.Table), Item: key, ConditionExpression: aws.String("attribute_not_exists(pk) OR #data=:same"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]types.AttributeValue{":same": S(string(canonical))}}}}})
	return true, e
}

var ErrStatusUnavailable = errors.New("queued status could not be retained; delivery remains unacknowledged")

func statusDLQ(raw []byte) bool {
	_, fromDLQ, _ := StatusRecord(raw, os.Getenv("MAR_STATUS_QUEUE_ARN"), os.Getenv("MAR_STATUS_DLQ_ARN"))
	return fromDLQ
}
