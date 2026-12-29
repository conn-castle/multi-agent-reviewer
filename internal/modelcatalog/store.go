package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type API interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}
type Store interface {
	Load(context.Context, string) (Catalog, error)
	Begin(context.Context, Job, string) (Catalog, bool, error)
	Defer(context.Context, Job, string) error
	Complete(context.Context, Job, *Choices, string, time.Time) error
}
type DynamoStore struct {
	API   API
	Table string
}

func key(pk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}, "sk": &types.AttributeValueMemberS{Value: "current"}}
}
func (s DynamoStore) read(ctx context.Context, pk string) (string, error) {
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: key(pk), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return "", failure.Wrap("model catalog read failed", err)
	}
	if len(out.Item) == 0 {
		return "", ErrMissing
	}
	data, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return "", failure.New("model catalog record is invalid")
	}
	return data.Value, nil
}
func (s DynamoStore) Connection(ctx context.Context, provider string) (string, error) {
	if !reviewsettings.Known(provider) {
		return "", failure.New("model catalog provider is invalid")
	}
	return s.read(ctx, "connection:"+provider)
}
func (s DynamoStore) load(ctx context.Context, provider string) (Catalog, string, error) {
	if !reviewsettings.Known(provider) {
		return Catalog{}, "", failure.New("model catalog provider is invalid")
	}
	raw, err := s.read(ctx, "model-catalog:"+provider)
	if err != nil {
		return Catalog{}, "", err
	}
	var c Catalog
	if len(raw) > 128<<10 || json.Unmarshal([]byte(raw), &c) != nil || c.Updated < 0 || (c.Updated > 0 && c.Choices.Validate() != nil) || (c.Pending != nil && (c.Pending.Validate() != nil || c.Pending.Provider != provider)) {
		return c, "", failure.New("model catalog record is invalid")
	}
	return c, raw, nil
}
func (s DynamoStore) Load(ctx context.Context, p string) (Catalog, error) {
	c, _, err := s.load(ctx, p)
	return c, err
}
func (s DynamoStore) write(ctx context.Context, provider, before, connection string, c Catalog) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return failure.New("model catalog encoding failed")
	}
	item := key("model-catalog:" + provider)
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	put := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if before != "" {
		put.ConditionExpression = aws.String("#data = :before")
		put.ExpressionAttributeNames = map[string]string{"#data": "data"}
		put.ExpressionAttributeValues = map[string]types.AttributeValue{":before": &types.AttributeValueMemberS{Value: before}}
	}
	check := &types.ConditionCheck{TableName: aws.String(s.Table), Key: key("connection:" + provider), ConditionExpression: aws.String("#data = :connection"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]types.AttributeValue{":connection": &types.AttributeValueMemberS{Value: connection}}}
	for attempt := 0; attempt < 3; attempt++ {
		_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{ConditionCheck: check}, {Put: put}}})
		var conflict *types.TransactionCanceledException
		transient := false
		if errors.As(err, &conflict) {
			for _, reason := range conflict.CancellationReasons {
				if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
					return ErrConflict
				}
				if aws.ToString(reason.Code) == "TransactionConflict" {
					transient = true
				}
			}
		}
		if !transient || attempt == 2 {
			break
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return failure.Wrap("model catalog update canceled", ctx.Err())
		case <-timer.C:
		}
	}
	if err != nil {
		return failure.Wrap("model catalog update failed", err)
	}
	return nil
}
func (s DynamoStore) Begin(ctx context.Context, j Job, connection string) (Catalog, bool, error) {
	if j.Validate() != nil || ConnectionHash(connection) != j.Connection {
		return Catalog{}, false, failure.New("model catalog connection binding is invalid")
	}
	c, raw, err := s.load(ctx, j.Provider)
	if err != nil && !errors.Is(err, ErrMissing) {
		return c, false, err
	}
	if c.Active(time.Unix(j.Started, 0)) && c.Pending.Image == j.Image && c.Pending.Connection == j.Connection {
		return c, false, nil
	}
	c.Pending = &j
	c.Attempted = j.Started
	c.AttemptImage, c.AttemptConnection = j.Image, j.Connection
	c.Error = ""
	if err := s.write(ctx, j.Provider, raw, connection, c); err != nil {
		return c, false, err
	}
	return c, true, nil
}

// Defer records that an update refused the claim's launch. The claim stays
// pending, because another request may have launched it before the update
// closed admission, and an update that fails early reopens admission without
// waiting for that workflow. Until the claim expires, a later refresh joins it
// under the same ID.
func (s DynamoStore) Defer(ctx context.Context, j Job, connection string) error {
	c, raw, err := s.load(ctx, j.Provider)
	if err != nil {
		return err
	}
	if c.Pending == nil || *c.Pending != j {
		return ErrConflict
	}
	c.Error = launchDeferred
	return s.write(ctx, j.Provider, raw, connection, c)
}
func (s DynamoStore) Complete(ctx context.Context, j Job, choices *Choices, reason string, now time.Time) error {
	if err := j.Validate(); err != nil {
		return err
	}
	if choices != nil {
		if err := choices.Validate(); err != nil {
			return err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		c, raw, err := s.load(ctx, j.Provider)
		if err != nil {
			return err
		}
		if c.Pending == nil || *c.Pending != j {
			return ErrConflict
		}
		connection, err := s.Connection(ctx, j.Provider)
		if err != nil {
			return err
		}
		superseded := ConnectionHash(connection) != j.Connection
		if superseded {
			// Retire only the exact old claim, bound to the newly observed connection.
			// A concurrent replacement claim or reconnect still fails the transaction.
			choices = nil
			reason = "connection_changed"
		}
		if choices != nil && now.Unix() >= j.Expires {
			choices = nil
			reason = "refresh_expired"
		}
		c.Pending = nil
		c.Error = reason
		if choices != nil {
			c.Choices = *choices
			c.Updated = now.Unix()
			c.Image = j.Image
			c.Connection = j.Connection
			c.Error = ""
		}
		if err := s.write(ctx, j.Provider, raw, connection, c); err != nil {
			if errors.Is(err, ErrConflict) && attempt == 0 {
				// Re-read once to retire an old claim if reconnect won this write.
				// A replacement claim fails the exact-job check above instead.
				continue
			}
			return err
		}
		if superseded {
			return ErrConflict
		}
		return nil
	}
	return ErrConflict
}
