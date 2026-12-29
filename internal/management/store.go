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
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

// Contracts owned by the packages that write them, under the names management
// uses throughout.
type (
	User               = managementconfig.User
	Config             = managementconfig.Config
	Parameters         = managementconfig.Parameters
	InstallationStatus = githubonboarding.InstallationStatus
	Repository         = githubonboarding.Repository
)

var ErrMissing = managementconfig.ErrMissing
var ErrExists = errors.New("record already exists")

type Record struct {
	ReviewStart       *ReviewStart                        `json:"review_start,omitempty"`
	InstallationBuild *githubonboarding.InstallationBuild `json:"installation_build,omitempty"`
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
	ConnectionStore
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

// Replace changes only the exact record observed by the caller.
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
	if after.Expires > 0 {
		item["expires"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(after.Expires, 10)}
	}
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
		return failure.Wrap("auth record update failed", err)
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

func installationBuildKey(release string) string { return "installation-build:" + release }

// LoadBuild implements githubonboarding.BuildStore.
func (s DynamoStore) LoadBuild(ctx context.Context, release, phase string) (githubonboarding.SavedBuild, error) {
	r, err := s.Get(ctx, installationBuildKey(release), phase)
	return githubonboarding.SavedBuild{Build: r.InstallationBuild, Stored: r.stored}, err
}

// SaveBuild implements githubonboarding.BuildStore.
func (s DynamoStore) SaveBuild(ctx context.Context, before *githubonboarding.SavedBuild, next githubonboarding.InstallationBuild) error {
	pk, after := installationBuildKey(next.Release), Record{InstallationBuild: &next}
	var err error
	if before == nil {
		err = s.Create(ctx, pk, next.Phase, after)
	} else {
		err = s.Replace(ctx, pk, next.Phase, Record{InstallationBuild: before.Build, stored: before.Stored}, after)
	}
	if errors.Is(err, ErrExists) {
		return githubonboarding.ErrBuildExists
	}
	return err
}

// Take consumes a record atomically, so concurrent callbacks cannot both use it.
func (s DynamoStore) Take(ctx context.Context, pk, sk string) (Record, error) {
	out, err := s.API.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(s.Table), Key: key(pk, sk), ReturnValues: types.ReturnValueAllOld})
	if err != nil {
		return Record{}, failure.Wrap("auth record removal failed", err)
	}
	return decodeRecord(out.Attributes)
}

type LicenseDenial struct {
	HTTPStatus int    `json:"http_status"`
	Code       string `json:"code"`
	RecordedAt string `json:"recorded_at"`
}

type PendingTrialStart struct {
	OperationID string `json:"operation_id"`
	StartedAt   string `json:"started_at"`
}

// LicenseCache is stored in MAR_AUTH_TABLE under pk="licensing", sk="cache" as
// a raw JSON string in "data" with no DynamoDB TTL ("expires") attribute.
type LicenseCache struct {
	InstallationID    string             `json:"installation_id"`
	KeyAttempt        string             `json:"key_attempt"`
	Outcome           string             `json:"outcome"`
	License           *licensing.License `json:"license,omitempty"`
	Denial            *LicenseDenial     `json:"denial,omitempty"`
	PendingTrialStart *PendingTrialStart `json:"pending_trial_start,omitempty"`
	UpdatedAt         string             `json:"updated_at"`
	LastOutageAt      string             `json:"last_outage_at,omitempty"`
}

type LicenseCacheStore interface {
	GetLicenseCache(ctx context.Context) (LicenseCache, string, error)
	PutLicenseCache(ctx context.Context, beforeRaw string, after LicenseCache) error
}

func (s DynamoStore) GetLicenseCache(ctx context.Context) (LicenseCache, string, error) {
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.Table),
		Key:            key("licensing", "cache"),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return LicenseCache{}, "", failure.Wrap("license cache read failed", err)
	}
	if len(out.Item) == 0 {
		return LicenseCache{}, "", ErrMissing
	}
	raw, ok := out.Item["data"].(*types.AttributeValueMemberS)
	var c LicenseCache
	if !ok || json.Unmarshal([]byte(raw.Value), &c) != nil {
		return LicenseCache{}, "", failure.New("invalid license cache record")
	}
	return c, raw.Value, nil
}

func (s DynamoStore) PutLicenseCache(ctx context.Context, beforeRaw string, after LicenseCache) error {
	normalized, err := normalizeLicenseCache(after)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return failure.New("license cache encoding failed")
	}
	item := key("licensing", "cache")
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	input := &dynamodb.PutItemInput{
		TableName: aws.String(s.Table),
		Item:      item,
	}
	if beforeRaw == "" {
		input.ConditionExpression = aws.String("attribute_not_exists(pk)")
	} else {
		input.ConditionExpression = aws.String("#data = :before")
		input.ExpressionAttributeNames = map[string]string{"#data": "data"}
		input.ExpressionAttributeValues = map[string]types.AttributeValue{
			":before": &types.AttributeValueMemberS{Value: beforeRaw},
		}
	}
	_, err = s.API.PutItem(ctx, input)
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return ErrExists
	}
	if err != nil {
		return failure.Wrap("license cache write failed", err)
	}
	return nil
}

func normalizeLicenseCache(c LicenseCache) (LicenseCache, error) {
	switch c.Outcome {
	case "license":
		if c.License == nil || !c.License.Valid() {
			return LicenseCache{}, failure.New("license cache outcome requires a valid license")
		}
		c.Denial = nil
	case "denied":
		if c.Denial == nil || c.Denial.Code == "" || c.Denial.HTTPStatus == 0 {
			return LicenseCache{}, failure.New("denied license cache requires denial metadata")
		}
		c.License = nil
	default:
		return LicenseCache{}, failure.New("license cache outcome is invalid")
	}
	return c, nil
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
