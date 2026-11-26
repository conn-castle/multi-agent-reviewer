// Package retention renews the Object Lock on retained review history.
package retention

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

const (
	checkpointKey = "review-retention"
	// Longer than the Lambda's 15-minute timeout, including a margin for clock skew.
	leaseDuration = 16 * time.Minute
)

type Checkpoint struct {
	CycleStarted   time.Time `json:"cycleStarted,omitzero"`
	Prefix         int       `json:"prefix,omitempty"`
	KeyMarker      string    `json:"keyMarker,omitempty"`
	VersionMarker  string    `json:"versionMarker,omitempty"`
	LastCompleted  time.Time `json:"lastCompleted,omitzero"`
	ProtectedUntil time.Time `json:"protectedUntil,omitzero"`
	Failures       int       `json:"failures,omitempty"`
}

type DynamoAPI interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

type Store struct {
	API   DynamoAPI
	Table string
}

func (s Store) Read(ctx context.Context) (Checkpoint, error) {
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.Table), Key: checkpointItem(), ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return Checkpoint{}, fmt.Errorf("read review retention checkpoint: %w", err)
	}
	if out == nil {
		return Checkpoint{}, errors.New("empty review retention checkpoint response")
	}
	if len(out.Item) == 0 {
		return Checkpoint{}, nil
	}
	return decodeCheckpoint(out.Item)
}

func decodeCheckpoint(item map[string]types.AttributeValue) (Checkpoint, error) {
	var cp Checkpoint
	raw, ok := item["data"].(*types.AttributeValueMemberS)
	if !ok || json.Unmarshal([]byte(raw.Value), &cp) != nil ||
		cp.Failures < 0 || cp.Prefix < 0 || cp.Prefix >= len(historyPrefixes) ||
		(cp.CycleStarted.IsZero() && (cp.Prefix != 0 || cp.KeyMarker != "" || cp.VersionMarker != "")) ||
		(cp.KeyMarker != "" && !validMarker(cp.KeyMarker, cp.Prefix)) ||
		(cp.KeyMarker == "" && cp.VersionMarker != "") {
		return Checkpoint{}, errors.New("invalid review retention checkpoint")
	}
	return cp, nil
}

// Acquire claims the checkpoint and returns its cursor in the same write.
func (s Store) Acquire(ctx context.Context, now time.Time) (Checkpoint, string, error) {
	token := rand.Text()
	out, err := s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: checkpointItem(),
		ConditionExpression:      aws.String("attribute_not_exists(leaseUntil) OR leaseUntil <= :now OR leaseToken = :token"),
		UpdateExpression:         aws.String("SET leaseToken = :token, leaseUntil = :until, #data = if_not_exists(#data, :empty)"),
		ExpressionAttributeNames: map[string]string{"#data": "data"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":token": maintenance.S(token), ":empty": maintenance.S("{}"),
			":now": maintenance.N(now.UnixMilli()), ":until": maintenance.N(now.Add(leaseDuration).UnixMilli()),
		},
		ReturnValues: types.ReturnValueAllNew,
	})
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return Checkpoint{}, "", nil
	}
	if err != nil {
		return Checkpoint{}, "", fmt.Errorf("acquire review retention lease: %w", err)
	}
	if out == nil {
		return Checkpoint{}, token, errors.New("empty review retention lease response")
	}
	cp, err := decodeCheckpoint(out.Attributes)
	return cp, token, err
}

func (s Store) Save(ctx context.Context, cp Checkpoint, token string) error {
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	_, err = s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: checkpointItem(),
		ConditionExpression:      aws.String("leaseToken = :token"),
		UpdateExpression:         aws.String("SET #data = :data"),
		ExpressionAttributeNames: map[string]string{"#data": "data"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":token": maintenance.S(token), ":data": maintenance.S(string(raw)),
		},
	})
	if err != nil {
		return fmt.Errorf("save review retention checkpoint: %w", err)
	}
	return nil
}

func (s Store) Release(ctx context.Context, token string) error {
	_, err := s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: checkpointItem(),
		ConditionExpression:       aws.String("leaseToken = :token"),
		UpdateExpression:          aws.String("REMOVE leaseToken, leaseUntil"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":token": maintenance.S(token)},
	})
	var conflict *types.ConditionalCheckFailedException
	if err != nil && !errors.As(err, &conflict) {
		return fmt.Errorf("release review retention lease: %w", err)
	}
	return nil
}

func checkpointItem() map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": maintenance.S(checkpointKey), "sk": maintenance.S(checkpointKey)}
}

// Warning reports repeated failures or a missed renewal window. Before the
// first completed cycle, the window is based on installation activation.
func (c Checkpoint) Warning(now, activated time.Time) string {
	check := " Check the ReviewRetention Lambda logs, its daily EventBridge rule, and access to the artifacts bucket and lifecycle table."
	if c.Failures >= 3 {
		return "Review history retention renewal has failed repeatedly." + check
	}
	until := c.ProtectedUntil
	if until.IsZero() {
		until = activated.Add(RetentionTerm)
	}
	if !now.Before(until.Add(-15 * 24 * time.Hour)) {
		return "Review history retention renewal is overdue." + check
	}
	return ""
}
