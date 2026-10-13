package reviewsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

var ErrConflict = failure.New("settings changed in another session; reload before saving")

// ErrInvalid marks a Save rejected because the document fails validation, a
// permanent problem the caller reports as invalid input, never as a storage
// outage. ErrTooLarge is the validation failure for a document over the
// storage limit (MaxDocumentBytes); a Save returning it also matches
// ErrInvalid, as does one returning ErrTooManyReviewers.
var (
	ErrInvalid  = failure.New("review settings are invalid")
	ErrTooLarge = failure.New("configuration exceeds storage limit; remove unused repository overrides")
)

const Key = "review-settings"

type Store interface {
	Load(context.Context) (Document, error)
	// Save migrates legacy overrides against the stored pre-edit defaults and
	// conditionally writes the validated document at the expected revision.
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
		return Document{}, failure.New("review settings storage is not configured")
	}
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: itemKey(), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Document{}, failure.Wrap("review settings could not be read", artifacts.ServiceFailure(ctx, "DynamoDB", "GetItem", s.Table, err))
	}
	if out == nil {
		return Document{}, failure.New("invalid settings storage response")
	}
	if len(out.Item) == 0 {
		return Empty(), nil
	}
	raw, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return Document{}, failure.New("invalid stored review settings")
	}
	var d Document
	dec := json.NewDecoder(bytes.NewBufferString(raw.Value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return Document{}, failure.New("invalid stored review settings")
	}
	if dec.Decode(new(any)) != io.EOF {
		return Document{}, failure.New("invalid trailing settings data")
	}
	rev, ok := out.Item["revision"].(*types.AttributeValueMemberN)
	if !ok || rev.Value != strconv.FormatInt(d.Revision, 10) || d.Revision < 1 {
		return Document{}, failure.New("invalid stored settings revision")
	}
	// A document saved before the roster limit still loads (see
	// validateStored); Save and review execution enforce the limit.
	if err := d.validateStored(); err != nil {
		return Document{}, err
	}
	if d.Repositories == nil {
		d.Repositories = map[string]Override{}
	}
	return d, nil
}
func (s DynamoStore) Save(ctx context.Context, d Document, expected int64) error {
	if s.API == nil || s.Table == "" {
		return failure.New("review settings storage is not configured")
	}
	if expected < 0 || d.Revision != expected || expected == int64(^uint64(0)>>1) {
		return ErrConflict
	}
	if d.needsFreeze() {
		// Revision zero creates an initial document; Load has no stored
		// overrides then. Only persisted revisions have pre-edit defaults.
		priorDefaults := d.Defaults
		if expected > 0 {
			previous, err := s.Load(ctx)
			if err != nil {
				return err
			}
			if previous.Revision != expected {
				return ErrConflict
			}
			priorDefaults = previous.Defaults
		}
		if err := d.FreezeOverrides(priorDefaults); err != nil {
			return failure.Wrap(err.Error(), errors.Join(ErrInvalid, err))
		}
	}
	d.Revision++
	if err := d.Validate(); err != nil {
		// Validation messages are MAR-authored; keep the specific one.
		message := failure.Message(err)
		if message == "" {
			message = ErrInvalid.Error()
		}
		return failure.Wrap(message, errors.Join(ErrInvalid, err))
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return failure.New("review settings encoding failed")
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
		return failure.Wrap("review settings could not be saved", artifacts.ServiceFailure(ctx, "DynamoDB", "PutItem", s.Table, err))
	}
	return nil
}
