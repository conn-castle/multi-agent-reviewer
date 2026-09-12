// Package reviewprogress persists automatic admission and successful provider coverage.
package reviewprogress

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const Key = "review-progress"

var ErrDuplicate = errors.New("automatic review already admitted for this head")
var ErrLimit = errors.New("automatic review follow-up limit reached; request a manual review or raise the repository limit")

type Coverage struct {
	Ordinal     int64  `json:"ordinal"`
	Head        string `json:"head"`
	Base        string `json:"base"`
	Fingerprint string `json:"fingerprint"`
}
type Admission struct {
	Rejection string              `json:"rejection,omitempty"`
	RunID     string              `json:"run_id"`
	Ordinal   int64               `json:"ordinal"`
	Automatic bool                `json:"automatic"`
	Followups int                 `json:"followups"`
	Head      string              `json:"head"`
	Base      string              `json:"base"`
	Coverage  map[string]Coverage `json:"coverage"`
}
type Request struct {
	RepositoryID      int64
	PullNumber        int
	RunID, Head, Base string
	Automatic         bool
	Limit             int
}
type Store interface {
	Admit(context.Context, Request) (Admission, error)
	Complete(context.Context, int64, int, Admission, map[string]Coverage) error
}
type API interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}
type DynamoStore struct {
	API   API
	Table string
}
type state struct {
	Revision  int64               `json:"revision"`
	Ordinal   int64               `json:"ordinal"`
	Initial   bool                `json:"initial"`
	Followups int                 `json:"followups"`
	Coverage  map[string]Coverage `json:"coverage"`
}

func Fingerprint(settings *reviewsettings.Snapshot, provider string) string {
	s := reviewsettings.Defaults()
	if settings != nil {
		s = settings.Settings
	}
	selection := s.Reviewers[provider].Selection
	// Preserve the historical omitted-field hash for the effective default.
	// Saving an older settings form must not turn unchanged medium intensity
	// into a configuration change that forces another full review.
	if provider == "claude" && selection.EffectiveReviewIntensity() == "medium" {
		selection.ReviewIntensity = ""
	}
	raw, _ := json.Marshal(selection)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func prefix(repo int64, pr int) string { return fmt.Sprintf("%d/%d/", repo, pr) }
func key(sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: Key}, "sk": &types.AttributeValueMemberS{Value: sk}}
}
func (s DynamoStore) get(ctx context.Context, sk string, dest any) (bool, error) {
	if s.API == nil || s.Table == "" {
		return false, errors.New("review progress storage is not configured")
	}
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: key(sk), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return false, fmt.Errorf("read review progress: %w", err)
	}
	if out == nil {
		return false, errors.New("invalid review progress storage response")
	}
	if len(out.Item) == 0 {
		return false, nil
	}
	data, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return false, errors.New("invalid review progress data")
	}
	if err := json.Unmarshal([]byte(data.Value), dest); err != nil {
		return false, fmt.Errorf("decode review progress: %w", err)
	}
	return true, nil
}
func (s DynamoStore) put(sk string, value any, revision int64) (types.TransactWriteItem, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return types.TransactWriteItem{}, err
	}
	item := key(sk)
	item["data"] = &types.AttributeValueMemberS{Value: string(raw)}
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if st, ok := value.(state); ok {
		item["revision"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(st.Revision, 10)}
		if revision > 0 {
			p.ConditionExpression = aws.String("#r = :r")
			p.ExpressionAttributeNames = map[string]string{"#r": "revision"}
			p.ExpressionAttributeValues = map[string]types.AttributeValue{":r": &types.AttributeValueMemberN{Value: strconv.FormatInt(revision, 10)}}
		}
	}
	return types.TransactWriteItem{Put: p}, nil
}
func conflict(err error) bool {
	var c *types.TransactionConflictException
	if errors.As(err, &c) {
		return true
	}
	var e *types.TransactionCanceledException
	if !errors.As(err, &e) {
		return false
	}
	for _, r := range e.CancellationReasons {
		if aws.ToString(r.Code) == "ConditionalCheckFailed" || aws.ToString(r.Code) == "TransactionConflict" {
			return true
		}
	}
	return false
}

func admissionResult(a Admission) (Admission, error) {
	switch a.Rejection {
	case "":
		return a, nil
	case "duplicate_head":
		return a, ErrDuplicate
	case "review_limit_reached":
		return a, ErrLimit
	default:
		return Admission{}, errors.New("invalid stored admission outcome")
	}
}
func (s DynamoStore) Admit(ctx context.Context, r Request) (Admission, error) {
	if r.RepositoryID < 1 || r.PullNumber < 1 || r.RunID == "" || r.Limit < 0 {
		return Admission{}, errors.New("invalid review admission")
	}
	pre := prefix(r.RepositoryID, r.PullNumber)
	for i := 0; i < 32; i++ {
		var a Admission
		found, err := s.get(ctx, pre+"run/"+r.RunID, &a)
		if err != nil {
			return a, err
		}
		if found {
			return admissionResult(a)
		}
		var st state
		_, err = s.get(ctx, pre+"state", &st)
		if err != nil {
			return a, err
		}
		rejection := ""
		if r.Automatic {
			var claim string
			found, err = s.get(ctx, pre+"head/"+r.Head, &claim)
			if err != nil {
				return a, err
			}
			if found {
				rejection = "duplicate_head"
			}
			if rejection == "" && st.Initial && st.Followups >= r.Limit {
				rejection = "review_limit_reached"
			}
		}
		old := st.Revision
		st.Revision++
		if rejection == "" {
			st.Ordinal++
		}
		if r.Automatic && rejection == "" {
			if st.Initial {
				st.Followups++
			}
			st.Initial = true
		}
		a = Admission{RunID: r.RunID, Ordinal: st.Ordinal, Automatic: r.Automatic, Followups: st.Followups, Head: r.Head, Base: r.Base, Coverage: st.Coverage}
		a.Rejection = rejection
		statePut, err := s.put(pre+"state", st, old)
		if err != nil {
			return a, err
		}
		runPut, err := s.put(pre+"run/"+r.RunID, a, 0)
		if err != nil {
			return a, err
		}
		items := []types.TransactWriteItem{statePut, runPut}
		if r.Automatic && rejection == "" {
			p, err := s.put(pre+"head/"+r.Head, r.RunID, 0)
			if err != nil {
				return a, err
			}
			items = append(items, p)
		}
		_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		if err == nil {
			return admissionResult(a)
		}
		if !conflict(err) {
			return Admission{}, fmt.Errorf("admit review: %w", err)
		}
	}
	return Admission{}, errors.New("review admission remained busy; retry preparation")
}
func (s DynamoStore) Complete(ctx context.Context, repo int64, pr int, a Admission, completed map[string]Coverage) error {
	pre := prefix(repo, pr)
	var admitted Admission
	found, err := s.get(ctx, pre+"run/"+a.RunID, &admitted)
	if err != nil {
		return err
	}
	if !found || admitted.Rejection != "" || admitted.Ordinal != a.Ordinal || admitted.Head != a.Head || admitted.Base != a.Base {
		return errors.New("review coverage has no matching admission")
	}
	for i := 0; i < 32; i++ {
		var st state
		found, err := s.get(ctx, pre+"state", &st)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("review progress state is missing")
		}
		if st.Coverage == nil {
			st.Coverage = map[string]Coverage{}
		}
		changed := false
		for provider, c := range completed {
			if !reviewsettings.Known(provider) || c.Ordinal != a.Ordinal || c.Head != a.Head || c.Base != a.Base || c.Fingerprint == "" {
				return errors.New("invalid completed review coverage")
			}
			if st.Coverage[provider].Ordinal < c.Ordinal {
				st.Coverage[provider] = c
				changed = true
			}
		}
		if !changed {
			return nil
		}
		old := st.Revision
		st.Revision++
		p, err := s.put(pre+"state", st, old)
		if err != nil {
			return err
		}
		_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{p}})
		if err == nil {
			return nil
		}
		if !conflict(err) {
			return fmt.Errorf("save review coverage: %w", err)
		}
	}
	return errors.New("review coverage remained busy; retry finalization")
}
