package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// Intent contains request identity, never provider credentials or frozen review
// settings. Replay resolves the CURRENT PR, authorization and settings.
type Intent struct {
	RepositoryID   int64  `json:"repository_id"`
	Repository     string `json:"repository"`
	Pull           int    `json:"pull"`
	SenderID       int64  `json:"sender_id"`
	InstallationID int64  `json:"installation_id"`
	Delivery       string `json:"delivery"`
	Kind           string `json:"kind"`
	Revision       int64  `json:"revision"`
}

func (i Intent) key() string { return fmt.Sprintf("intent/%d/%d", i.RepositoryID, i.Pull) }

var ErrDeliveryConflict = errors.New("delivery already belongs to another request")

const deliveryReceiptTTL = 30 * 24 * time.Hour

// Accepted verifies the durable delivery receipt even after its pending intent
// has been replayed/deleted. A receipt cannot be rebound to another request.
func (s Store) Accepted(ctx context.Context, i Intent) (bool, error) {
	var delivery Intent
	if e := s.get(ctx, "delivery/"+fingerprint(i.Delivery), &delivery); errors.Is(e, ErrMissing) {
		return false, nil
	} else if e != nil {
		return false, e
	}
	if delivery.RepositoryID != i.RepositoryID || delivery.Pull != i.Pull || delivery.Repository != i.Repository || delivery.Kind != i.Kind || delivery.SenderID != i.SenderID || delivery.InstallationID != i.InstallationID {
		return false, ErrDeliveryConflict
	}
	return true, nil
}

func (s Store) Accept(ctx context.Context, i Intent) error {
	return s.accept(ctx, i, nil, true)
}

// AcceptOnce is Accept with a receipt that never expires, for deliveries whose
// source stays actionable indefinitely (a skipped Check can be clicked years
// later). Its delivery can start at most one request for the table's lifetime.
func (s Store) AcceptOnce(ctx context.Context, i Intent) error {
	return s.accept(ctx, i, nil, false)
}

// AcceptPaused couples a new browser delivery to the observed closed epoch.
// A request prepared after reopen must see this receipt before starting, or
// the closure check must reject this acceptance; both cannot win.
func (s Store) AcceptPaused(ctx context.Context, i Intent, epoch int64) error {
	return s.accept(ctx, i, &epoch, true)
}

func (s Store) accept(ctx context.Context, i Intent, pausedEpoch *int64, expires bool) error {
	if i.RepositoryID <= 0 || i.Pull <= 0 || i.Repository == "" || i.Delivery == "" || len(i.Delivery) > 128 || i.InstallationID <= 0 {
		return errors.New("the waiting review request has an invalid ID")
	}
	deliveryKey := "delivery/" + fingerprint(i.Delivery)
	request := i
	for attempt := 0; attempt < 32; attempt++ {
		i = request
		if accepted, e := s.Accepted(ctx, i); e != nil {
			return e
		} else if accepted {
			return nil
		}
		var previous Intent
		e := s.get(ctx, i.key(), &previous)
		if e != nil && !errors.Is(e, ErrMissing) {
			return e
		}
		original := i
		if previous.Kind == "manual" && i.Kind == "automatic" {
			i.Kind, i.SenderID = previous.Kind, previous.SenderID
		}
		i.Revision = previous.Revision + 1
		item := maintenance.Key(i.key())
		item["data"] = maintenance.S(string(mustJSON(i)))
		item["revision"] = maintenance.N(i.Revision)
		item["delivery"] = maintenance.S(i.Delivery)
		p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("revision = :r AND #delivery = :delivery"), ExpressionAttributeNames: map[string]string{"#delivery": "delivery"}, ExpressionAttributeValues: map[string]types.AttributeValue{":r": maintenance.N(previous.Revision), ":delivery": maintenance.S(previous.Delivery)}}
		if previous.Revision == 0 {
			p.ConditionExpression = aws.String("attribute_not_exists(pk)")
			p.ExpressionAttributeNames = nil
			p.ExpressionAttributeValues = nil
		}
		d := maintenance.Key(deliveryKey)
		d["data"] = maintenance.S(string(mustJSON(original)))
		if expires {
			d["expires"] = maintenance.N(time.Now().Add(deliveryReceiptTTL).Unix())
		}
		items := []types.TransactWriteItem{{Put: p}, {Put: &types.Put{TableName: aws.String(s.Table), Item: d, ConditionExpression: aws.String("attribute_not_exists(pk)")}}}
		if pausedEpoch != nil {
			items = append(items, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: aws.String(s.Table), Key: maintenance.Key(maintenance.Control), ConditionExpression: aws.String("admission_open=:closed AND admission_epoch=:epoch"), ExpressionAttributeValues: map[string]types.AttributeValue{":closed": &types.AttributeValueMemberBOOL{Value: false}, ":epoch": maintenance.N(*pausedEpoch)}}})
		}
		_, e = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		if e == nil {
			return nil
		}
		if !maintenance.Conflict(e) {
			return fmt.Errorf("the waiting review request could not be saved: %w", e)
		}
		if pausedEpoch != nil {
			st, read := s.Read(ctx)
			if read != nil {
				return read
			}
			if st.AdmissionOpen || st.AdmissionEpoch != *pausedEpoch {
				return ErrStale
			}
		}
	}
	return errors.New("the waiting review request was busy, so MAR could not confirm that it was saved; retry shortly")
}

// PendingCount is display-only. Count server-side without decoding intent
// payloads, so one malformed retained request does not disable the dashboard.
// The caller's deadline bounds pagination; replay still validates every row.
func (s Store) PendingCount(ctx context.Context) (int, error) {
	in := &dynamodb.QueryInput{TableName: aws.String(s.Table), Select: types.SelectCount, ConsistentRead: aws.Bool(true),
		KeyConditionExpression:    aws.String("pk = :pk AND begins_with(sk, :prefix)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": maintenance.S(maintenance.PartitionFor("intent/")), ":prefix": maintenance.S("intent/")}}
	count := 0
	for {
		out, err := s.API.Query(ctx, in)
		if err != nil {
			return 0, fmt.Errorf("count waiting requests: %w", err)
		}
		if out == nil {
			return 0, errors.New("waiting request count response is empty")
		}
		count += int(out.Count)
		if len(out.LastEvaluatedKey) == 0 {
			return count, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

func (s Store) Pending(ctx context.Context) ([]Intent, error) {
	rows, e := s.query(ctx, "intent/")
	if e != nil {
		return nil, e
	}
	result := make([]Intent, 0, len(rows))
	var invalid []error
	for _, row := range rows {
		d, ok := row["data"].(*types.AttributeValueMemberS)
		var i Intent
		if !ok || json.Unmarshal([]byte(d.Value), &i) != nil || i.Revision <= 0 {
			invalid = append(invalid, errors.New("a saved waiting review request is damaged and was kept; check the lifecycle table in DynamoDB"))
			continue
		}
		result = append(result, i)
	}
	return result, errors.Join(invalid...)
}

// Replay acknowledges only the observed delivery and revision. A revision may
// restart after the previous request was deleted, so the delivery identity also
// prevents an older replay from deleting a newly created request.
func (s Store) Replay(ctx context.Context, run func(context.Context, Intent) error) error {
	open, e := s.Barrier().Open(ctx, "admission_open")
	if e != nil {
		return e
	}
	if !open {
		return maintenance.ErrPaused
	}
	pending, pendingErr := s.Pending(ctx)
	if len(pending) > 0 {
		logctx.Phase(ctx, "replay_saved_reviews")
	}
	var failures []error
	if pendingErr != nil {
		failures = append(failures, pendingErr)
	}
	var cursor struct{ Key string }
	var previous any
	read := s.get(ctx, "replay-cursor", &cursor)
	if read == nil {
		previous = cursor
	} else if !errors.Is(read, ErrMissing) {
		return read
	}
	sort.SliceStable(pending, func(i, j int) bool {
		a, b := pending[i].key(), pending[j].key()
		if (a > cursor.Key) != (b > cursor.Key) {
			return a > cursor.Key
		}
		return a < b
	})
	for _, i := range pending {
		cursor.Key = i.key()
		if e := s.Record(ctx, "replay-cursor", cursor, previous); errors.Is(e, ErrStale) {
			var current struct{ Key string }
			if read := s.get(ctx, "replay-cursor", &current); read == nil {
				previous = current
			} else if errors.Is(read, ErrMissing) {
				previous = nil
			} else {
				failures = append(failures, read)
			}
		} else if e != nil {
			return errors.Join(errors.Join(failures...), e)
		} else {
			previous = cursor
		}
		attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := run(attempt, i)
		cancel()
		if e := err; e != nil {
			if !errors.Is(e, ErrReplayPending) {
				failures = append(failures, fmt.Errorf("replay waiting request %d/%d: %w", i.RepositoryID, i.Pull, e))
			}
			continue
		}
		_, e = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{maintenance.Check(s.Table, "admission_open"), {Delete: &types.Delete{TableName: aws.String(s.Table), Key: maintenance.Key(i.key()), ConditionExpression: aws.String("revision = :r AND #delivery = :delivery"), ExpressionAttributeNames: map[string]string{"#delivery": "delivery"}, ExpressionAttributeValues: map[string]types.AttributeValue{":r": maintenance.N(i.Revision), ":delivery": maintenance.S(i.Delivery)}}}}})
		if e != nil && !maintenance.Conflict(e) {
			return fmt.Errorf("acknowledge waiting request: %w", e)
		}
	}
	return errors.Join(failures...)
}
