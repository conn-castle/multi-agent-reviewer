package reviewsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var ErrConflict = errors.New("settings changed in another session; reload before saving")

const Key = "review-settings"

type Store interface {
	Load(context.Context) (Document, error)
	Save(context.Context, Document, int64) error
}
type DynamoAPI interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
}
type DynamoStore struct {
	API   DynamoAPI
	Table string
}

func itemKey() map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: Key}, "sk": &types.AttributeValueMemberS{Value: "value"}}
}
func (s DynamoStore) Load(ctx context.Context) (Document, error) {
	if s.API == nil || s.Table == "" {
		return Document{}, errors.New("review settings storage is not configured")
	}
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: itemKey(), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Document{}, fmt.Errorf("read review settings: %w", err)
	}
	if out == nil {
		return Document{}, errors.New("invalid settings storage response")
	}
	if len(out.Item) == 0 {
		return Empty(), nil
	}
	raw, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return Document{}, errors.New("invalid stored review settings")
	}
	var d Document
	dec := json.NewDecoder(bytes.NewBufferString(raw.Value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return Document{}, errors.New("invalid stored review settings")
	}
	if dec.Decode(new(any)) != io.EOF {
		return Document{}, errors.New("invalid trailing settings data")
	}
	rev, ok := out.Item["revision"].(*types.AttributeValueMemberN)
	if !ok || rev.Value != strconv.FormatInt(d.Revision, 10) || d.Revision < 1 {
		return Document{}, errors.New("invalid stored settings revision")
	}
	if err := d.Validate(); err != nil {
		return Document{}, err
	}
	if d.Repositories == nil {
		d.Repositories = map[string]Override{}
	}
	return d, nil
}
func (s DynamoStore) Save(ctx context.Context, d Document, expected int64) error {
	if s.API == nil || s.Table == "" {
		return errors.New("review settings storage is not configured")
	}
	if expected < 0 || d.Revision != expected || expected == int64(^uint64(0)>>1) {
		return ErrConflict
	}
	d.Revision++
	if err := d.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return errors.New("review settings encoding failed")
	}
	item := itemKey()
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	item["revision"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(d.Revision, 10)}
	in := &dynamodb.PutItemInput{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if expected > 0 {
		in.ConditionExpression = aws.String("#revision = :revision")
		in.ExpressionAttributeNames = map[string]string{"#revision": "revision"}
		in.ExpressionAttributeValues = map[string]types.AttributeValue{":revision": &types.AttributeValueMemberN{Value: strconv.FormatInt(expected, 10)}}
	}
	_, err = s.API.PutItem(ctx, in)
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("save review settings: %w", err)
	}
	return nil
}
