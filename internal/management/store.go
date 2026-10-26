package management

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

var ErrMissing = errors.New("record not found")
var ErrExists = errors.New("record already exists")

type InstallationBuild struct {
	ID        string `json:"id"`
	Request   string `json:"request"`
	Release   string `json:"release"`
	Phase     string `json:"phase"`
	Requested int64  `json:"requested"`
}

type Record struct {
	ReviewStart       *ReviewStart       `json:"review_start,omitempty"`
	InstallationBuild *InstallationBuild `json:"installation_build,omitempty"`
	stored            string
	User              User               `json:"user"`
	Generation        string             `json:"generation"`
	Grant             string             `json:"grant"`
	CSRF              string             `json:"csrf"`
	Verifier          string             `json:"verifier"`
	Expires           int64              `json:"expires"`
	Connection        *ConnectionAttempt `json:"connection,omitempty"`
	License           *licenseState      `json:"license,omitempty"`
}

type Store interface {
	Get(context.Context, string, string) (Record, error)
	Create(context.Context, string, string, Record) error
	Take(context.Context, string, string) (Record, error)
	List(context.Context, string) ([]Record, error)
}

type DynamoAPI interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
}

type DynamoStore struct {
	API   DynamoAPI
	Table string
}

// Replace changes only the exact attempt observed by the caller. A stale form
// or concurrent start must never overwrite a newer connection attempt.
func (s DynamoStore) Replace(ctx context.Context, pk, sk string, before, after Record) error {
	old, err := json.Marshal(before)
	if err != nil {
		return failure.New("auth record encoding failed")
	}
	if before.stored != "" {
		old = []byte(before.stored)
	}
	raw, err := json.Marshal(after)
	if err != nil {
		return failure.New("auth record encoding failed")
	}
	item := key(pk, sk)
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	_, err = s.API.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.Table), Item: item,
		ConditionExpression:       aws.String("#data = :before"),
		ExpressionAttributeNames:  map[string]string{"#data": "data"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":before": &types.AttributeValueMemberS{Value: string(old)}},
	})
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return ErrExists
	}
	if err != nil {
		return failure.Wrap("connection attempt update failed", err)
	}
	return nil
}

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}, "sk": &types.AttributeValueMemberS{Value: sk}}
}

func decodeRecord(item map[string]types.AttributeValue) (Record, error) {
	if len(item) == 0 {
		return Record{}, ErrMissing
	}
	raw, ok := item["data"].(*types.AttributeValueMemberS)
	var r Record
	if !ok || json.Unmarshal([]byte(raw.Value), &r) != nil {
		return r, failure.New("invalid auth record")
	}
	r.stored = raw.Value
	return r, nil
}

func (s DynamoStore) Get(ctx context.Context, pk, sk string) (Record, error) {
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: key(pk, sk), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Record{}, failure.Wrap("auth record read failed", err)
	}
	return decodeRecord(out.Item)
}

func (s DynamoStore) Create(ctx context.Context, pk, sk string, r Record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return failure.New("auth record encoding failed")
	}
	item := key(pk, sk)
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	if r.Expires > 0 {
		item["expires"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(r.Expires, 10)}
	}
	_, err = s.API.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")})
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return ErrExists
	}
	if err != nil {
		return failure.Wrap("auth record write failed", err)
	}
	return nil
}

// Take consumes a record atomically, so concurrent callbacks cannot both use it.
func (s DynamoStore) Take(ctx context.Context, pk, sk string) (Record, error) {
	out, err := s.API.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(s.Table), Key: key(pk, sk), ReturnValues: types.ReturnValueAllOld})
	if err != nil {
		return Record{}, failure.Wrap("auth record removal failed", err)
	}
	return decodeRecord(out.Attributes)
}

func (s DynamoStore) List(ctx context.Context, pk string) ([]Record, error) {
	in := &dynamodb.QueryInput{TableName: aws.String(s.Table), ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("pk = :pk"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}}}
	var records []Record
	for {
		out, err := s.API.Query(ctx, in)
		if err != nil {
			return nil, failure.Wrap("access list read failed", err)
		}
		for _, item := range out.Items {
			r, err := decodeRecord(item)
			if err != nil {
				return nil, err
			}
			records = append(records, r)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return records, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}
