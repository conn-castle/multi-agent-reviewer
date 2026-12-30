package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// StatusDelivery keeps the original SQS source until maintenance has decided
// whether to retain the delivery, even if the ID or group is invalid.
type StatusDelivery struct {
	message  events.SQSMessage
	queueARN string
	fromDLQ  bool
}

// DecodeStatus distinguishes a single record from a malformed or batched event.
// Only a configured SQS DLQ bypasses writer registration.
func DecodeStatus(raw []byte, queueARN, dlqARN string) (StatusDelivery, bool) {
	var batch events.SQSEvent
	if json.Unmarshal(raw, &batch) != nil || len(batch.Records) != 1 {
		return StatusDelivery{}, false
	}
	m := batch.Records[0]
	return StatusDelivery{
		message: m, queueARN: queueARN,
		fromDLQ: dlqARN != "" && m.EventSource == "aws:sqs" && m.EventSourceARN == dlqARN,
	}, true
}

// Normalize validates the delivery header and returns a copy under the main
// queue ARN. Only the worker interprets the private message body.
func (d StatusDelivery) Normalize() (events.SQSMessage, bool) {
	m := d.message
	if d.queueARN == "" || m.EventSource != "aws:sqs" || (!d.fromDLQ && m.EventSourceARN != d.queueARN) ||
		m.MessageId == "" || !ValidStatusGroup(m.Attributes["MessageGroupId"]) {
		return events.SQSMessage{}, false
	}
	m.EventSourceARN = d.queueARN
	return m, true
}

// DeferStatus reports whether the delivery qualifies for retention. SQS can
// be acknowledged only when the write succeeds and the envelope has no TTL.
func (s Store) DeferStatus(ctx context.Context, delivery StatusDelivery) (bool, error) {
	m, ok := delivery.Normalize()
	if !ok {
		return false, nil
	}
	canonical, err := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{m}})
	if err != nil {
		return true, err
	}
	sum := sha256.Sum256(canonical)
	key := Key("status/" + fmt.Sprintf("%020s", m.Attributes["SentTimestamp"]) + "/" + hex.EncodeToString(sum[:]))
	key["data"] = S(string(canonical))
	_, e := transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Put: &types.Put{TableName: aws.String(s.Table), Item: key, ConditionExpression: aws.String("attribute_not_exists(pk) OR #data=:same"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]types.AttributeValue{":same": S(string(canonical))}}}}})
	return true, e
}

var ErrStatusUnavailable = errors.New("queued status could not be retained; delivery remains unacknowledged")
