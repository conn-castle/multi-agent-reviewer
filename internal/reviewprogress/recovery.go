package reviewprogress

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

// Recovery records only execution lineage. Outcomes remain in immutable stage evidence.
// There is deliberately no time-based takeover: a timeout is not termination proof.
type Recovery struct {
	LatestCheckID     int64                    `json:"latest_check_id,omitempty"`
	CheckID           int64                    `json:"check_id"`
	RunID             string                   `json:"run_id"`
	Generation        int64                    `json:"generation"`
	OriginalExecution string                   `json:"original_execution"`
	Execution         string                   `json:"execution"`
	Input             manifests.ObjectIdentity `json:"input"`
}
type RecoveryStore interface {
	Recovery(context.Context, string) (Recovery, error)
	RegisterRecovery(context.Context, Recovery) error
	ClaimRecovery(context.Context, Recovery, string) (bool, error)
	RecoveryDelivery(context.Context, string, string) (bool, error)
	RememberRecoveryDelivery(context.Context, Recovery, string) error
}

func recoveryKey(run string) string { return "recovery/" + run }
func (s DynamoStore) Recovery(ctx context.Context, run string) (Recovery, error) {
	if !artifacts.ValidID(run) {
		return Recovery{}, failure.New("invalid recovery run")
	}
	var r Recovery
	_, err := s.get(ctx, recoveryKey(run), &r)
	if err == nil && r.RunID != "" && (r.RunID != run || r.Generation < 0 || r.Execution == "" || r.OriginalExecution == "" || !artifacts.ValidSHA256(r.Input.SHA256)) {
		err = failure.New("invalid recovery lineage")
	}
	return r, err
}
func (s DynamoStore) RegisterRecovery(ctx context.Context, r Recovery) error {
	if r.Generation != 0 || !artifacts.ValidID(r.RunID) || r.Execution == "" || r.Execution != r.OriginalExecution {
		return failure.New("invalid original recovery registration")
	}
	p, err := s.recoveryPut(r, -1)
	if err != nil {
		return err
	}
	_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{p}})
	if conflict(err) {
		existing, e := s.Recovery(ctx, r.RunID)
		if e != nil {
			return e
		}
		if existing.OriginalExecution != r.OriginalExecution {
			return failure.New("recovery root execution differs")
		}
		return nil
	}
	if err != nil {
		return classFailure("recovery registration failed", ErrStorage, err)
	}
	return nil
}
func (s DynamoStore) recoveryPut(r Recovery, previous int64) (types.TransactWriteItem, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return types.TransactWriteItem{}, err
	}
	item := key(recoveryKey(r.RunID))
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	item["revision"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(r.Generation, 10)}
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if previous >= 0 {
		p.ConditionExpression = aws.String("#r = :r")
		p.ExpressionAttributeNames = map[string]string{"#r": "revision"}
		p.ExpressionAttributeValues = map[string]types.AttributeValue{":r": &types.AttributeValueMemberN{Value: strconv.FormatInt(previous, 10)}}
	}
	return types.TransactWriteItem{Put: p}, nil
}
func deliveryKey(run, delivery string) string {
	return fmt.Sprintf("recovery/%s/delivery/%s", run, delivery)
}
func (s DynamoStore) RecoveryDelivery(ctx context.Context, run, delivery string) (bool, error) {
	var r Recovery
	return s.get(ctx, deliveryKey(run, delivery), &r)
}

// ClaimRecovery atomically moves the generation and consumes the delivery ID.
func (s DynamoStore) ClaimRecovery(ctx context.Context, r Recovery, delivery string) (bool, error) {
	if r.Generation < 1 || !artifacts.ValidID(r.RunID) || !artifacts.ValidSHA256(delivery) {
		return false, failure.New("invalid recovery claim")
	}
	p, err := s.recoveryPut(r, r.Generation-1)
	if err != nil {
		return false, err
	}
	d, err := s.put(deliveryKey(r.RunID, delivery), r, 0)
	if err != nil {
		return false, err
	}
	_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{p, d}})
	if conflict(err) {
		return false, nil
	}
	if err != nil {
		return false, classFailure("recovery claim failed", ErrStorage, err)
	}
	return true, nil
}

// RememberRecoveryDelivery consumes a click that joined an active execution;
// its later redelivery must never become a fresh paid recovery.
func (s DynamoStore) RememberRecoveryDelivery(ctx context.Context, r Recovery, delivery string) error {
	if !artifacts.ValidSHA256(delivery) {
		return failure.New("invalid recovery delivery")
	}
	p, err := s.put(deliveryKey(r.RunID, delivery), r, 0)
	if err != nil {
		return err
	}
	_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{p}})
	if conflict(err) {
		return nil
	}
	if err != nil {
		return classFailure("recovery delivery receipt failed", ErrStorage, err)
	}
	return nil
}

// RecordRecoveryCheck binds the latest generation to the Check recovered or
// created by the serialized reporter. A later generation cannot be overwritten.
func (s DynamoStore) RecordRecoveryCheck(ctx context.Context, run string, generation, id int64) error {
	r, err := s.Recovery(ctx, run)
	if err != nil {
		return err
	}
	if generation < 1 || r.RunID == "" || r.Generation != generation || id <= 0 {
		return failure.New("Check does not belong to the latest recovery")
	}
	if r.LatestCheckID != 0 {
		if r.LatestCheckID != id {
			return failure.New("recovery already records a different Check")
		}
		return nil
	}
	before, err := json.Marshal(r)
	if err != nil {
		return err
	}
	r.LatestCheckID = id
	p, err := s.recoveryPut(r, generation)
	if err != nil {
		return err
	}
	p.Put.ConditionExpression = aws.String("#r = :r AND #data = :data")
	p.Put.ExpressionAttributeNames["#data"] = "data"
	p.Put.ExpressionAttributeValues[":data"] = &types.AttributeValueMemberS{Value: string(before)}
	_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{p}})
	if err != nil {
		return classFailure("recovery Check registration failed", ErrStorage, err)
	}
	return nil
}
