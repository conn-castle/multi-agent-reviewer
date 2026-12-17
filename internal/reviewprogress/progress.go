// Package reviewprogress persists automatic admission and the last reviewed PR commit.
// Every error it returns other than ErrDuplicate and ErrLimit is MAR-authored:
// Error() never carries DynamoDB SDK or JSON text, which would otherwise reach
// the Lambda error message and the Step Functions failure cause. DynamoDB
// failures keep their allowlisted service metadata (artifacts.ServiceDetails)
// and match ErrStorage; exhausted write conflicts match ErrBusy; a
// completion or allowance update without its admission matches ErrNoMatchingAdmission.
package reviewprogress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

const Key = "review-progress"

var ErrDuplicate = errors.New("automatic review already admitted for this head")
var ErrLimit = errors.New("automatic review follow-up limit reached; request a manual review or raise the repository limit")
var ErrNoChanges = errors.New("automatic review has no changes since the shared review checkpoint")

// Failure classes a caller distinguishes with errors.Is. Each returned failure
// keeps its own specific MAR-authored message (which operation failed).
var (
	// ErrStorage is a DynamoDB service failure (outage, throttling or
	// denial); artifacts.ServiceDetails gives its allowlisted metadata.
	ErrStorage = failure.New("review progress storage request failed")
	// ErrBusy is a write that kept conflicting with concurrent updates.
	ErrBusy = failure.New("review progress remained busy")
	// ErrNoMatchingAdmission indicates a missing or mismatched run admission.
	ErrNoMatchingAdmission = failure.New("review completion has no matching admission")
	// ErrAllowanceLocked is returned when releasing a run whose pre-agent gate
	// has already locked its slot for execution.
	ErrAllowanceLocked = failure.New("review allowance is already locked for execution")
	// ErrAllowanceReleased is returned when locking a generation-0 run whose
	// slot was already released by a competing decision.
	ErrAllowanceReleased = failure.New("review allowance was already released")
)

// classFailure authors message while errors.Is matches class and cause.
func classFailure(message string, class, cause error) error {
	if cause == nil {
		return &failure.Error{Message: message, Cause: class}
	}
	return &failure.Error{Message: message, Cause: errors.Join(class, cause)}
}

type Checkpoint struct {
	Ordinal int64  `json:"ordinal"`
	Head    string `json:"head"`
	Base    string `json:"base"`
}
type Admission struct {
	Rejection  string      `json:"rejection,omitempty"`
	RunID      string      `json:"run_id"`
	Ordinal    int64       `json:"ordinal"`
	Automatic  bool        `json:"automatic"`
	Followups  int         `json:"followups"`
	Head       string      `json:"head"`
	Base       string      `json:"base"`
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
}
type Request struct {
	LifecycleEpoch    int64
	RepositoryID      int64
	PullNumber        int
	RunID, Head, Base string
	Automatic         bool
	Limit             int
	// NoChanges compares the successful checkpoint with Head. It is called
	// only for an automatic follow-up on the same PR base, before the claim.
	NoChanges func(context.Context, string, string) (bool, error)
}
type Store interface {
	Admit(context.Context, Request) (Admission, error)
	Complete(context.Context, int64, int, Admission) error
	ReleaseAllowance(context.Context, int64, int, string) error
	LockAllowance(context.Context, int64, int, string) error
	ReclaimAllowance(context.Context, int64, int, string) error
}
type API interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}
type DynamoStore struct {
	API            API
	Table          string
	LifecycleTable string
}
type state struct {
	Revision   int64       `json:"revision"`
	Ordinal    int64       `json:"ordinal"`
	Initial    bool        `json:"initial"`
	Followups  int         `json:"followups"`
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
}

func (st *state) claimAllowance() {
	if st.Initial {
		st.Followups++
	}
	st.Initial = true
}

func prefix(repo int64, pr int) string { return fmt.Sprintf("%d/%d/", repo, pr) }
func key(sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: Key}, "sk": &types.AttributeValueMemberS{Value: sk}}
}
func (s DynamoStore) get(ctx context.Context, sk string, dest any) (bool, error) {
	item, err := s.getItem(ctx, sk, dest)
	return item != nil, err
}
func (s DynamoStore) getItem(ctx context.Context, sk string, dest any) (map[string]types.AttributeValue, error) {
	if s.API == nil || s.Table == "" {
		return nil, failure.New("review progress storage is not configured")
	}
	out, err := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: key(sk), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, classFailure("review progress could not be read", ErrStorage, artifacts.ServiceFailure(ctx, "DynamoDB", "GetItem", s.Table, err))
	}
	if out == nil {
		return nil, failure.New("review progress storage response is invalid")
	}
	if len(out.Item) == 0 {
		return nil, nil
	}
	data, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return nil, failure.New("review progress data is invalid")
	}
	if err := json.Unmarshal([]byte(data.Value), dest); err != nil {
		return nil, failure.Wrap("review progress data is invalid", err)
	}
	return out.Item, nil
}
func (s DynamoStore) put(sk string, value any, revision int64) (types.TransactWriteItem, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return types.TransactWriteItem{}, failure.Wrap("review progress could not be encoded", err)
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
	case "no_changes":
		return a, ErrNoChanges
	default:
		return Admission{}, failure.New("stored review admission outcome is invalid")
	}
}

// Lookup reads the canonical run claim strongly, including rejected admissions.
// Callers proving that an old epoch never admitted must read it AFTER observing
// the epoch fence; a missing native DescribeExecution response is insufficient.
func (s DynamoStore) Lookup(ctx context.Context, repo int64, pr int, run string) (Admission, bool, error) {
	var a Admission
	found, err := s.get(ctx, prefix(repo, pr)+"run/"+run, &a)
	return a, found, err
}

func (s DynamoStore) Admit(ctx context.Context, r Request) (Admission, error) {
	if s.LifecycleTable == "" {
		return Admission{}, failure.New("review admission requires the lifecycle table")
	}
	if r.RepositoryID < 1 || r.PullNumber < 1 || r.RunID == "" || r.Limit < 0 {
		return Admission{}, failure.New("review admission request is invalid")
	}
	pre := prefix(r.RepositoryID, r.PullNumber)
	for i := 0; i < 32; i++ {
		a, found, err := s.Lookup(ctx, r.RepositoryID, r.PullNumber, r.RunID)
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
			if rejection == "" && st.Checkpoint != nil && st.Checkpoint.Base == r.Base && st.Checkpoint.Head != r.Head && r.NoChanges != nil {
				unchanged, err := r.NoChanges(ctx, st.Checkpoint.Head, r.Head)
				if err != nil {
					return a, failure.Wrap("review changes could not be compared", err)
				}
				if unchanged {
					rejection = "no_changes"
				}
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
			st.claimAllowance()
		}
		a = Admission{RunID: r.RunID, Ordinal: st.Ordinal, Automatic: r.Automatic, Followups: st.Followups, Head: r.Head, Base: r.Base, Checkpoint: st.Checkpoint}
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
		items = append(items, maintenance.CheckEpoch(s.LifecycleTable, r.LifecycleEpoch))
		_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		if err == nil {
			return admissionResult(a)
		}
		if conflict(err) {
			out, readErr := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.LifecycleTable), Key: maintenance.Key(maintenance.Control), ConsistentRead: aws.Bool(true)})
			if readErr != nil {
				return Admission{}, classFailure("lifecycle admission could not be read", ErrStorage, readErr)
			}
			if out == nil {
				return Admission{}, failure.New("lifecycle admission response is empty")
			}
			open, ok := out.Item["admission_open"].(*types.AttributeValueMemberBOOL)
			epoch, hasEpoch := out.Item["admission_epoch"].(*types.AttributeValueMemberN)
			if !ok || !open.Value || !hasEpoch || epoch.Value != strconv.FormatInt(r.LifecycleEpoch, 10) {
				return Admission{}, maintenance.ErrPaused
			}
		}
		if !conflict(err) {
			return Admission{}, classFailure("review admission could not be saved", ErrStorage, artifacts.ServiceFailure(ctx, "DynamoDB", "TransactWriteItems", s.Table, err))
		}
	}
	return Admission{}, classFailure("review admission remained busy; retry preparation", ErrBusy, nil)
}
func (s DynamoStore) Complete(ctx context.Context, repo int64, pr int, a Admission) error {
	pre := prefix(repo, pr)
	var admitted Admission
	found, err := s.get(ctx, pre+"run/"+a.RunID, &admitted)
	if err != nil {
		return err
	}
	if !found || admitted.Rejection != "" || admitted.Ordinal != a.Ordinal || admitted.Head != a.Head || admitted.Base != a.Base {
		return ErrNoMatchingAdmission
	}
	for i := 0; i < 32; i++ {
		var st state
		found, err := s.get(ctx, pre+"state", &st)
		if err != nil {
			return err
		}
		if !found {
			return failure.New("review progress state is missing")
		}
		if st.Checkpoint != nil && st.Checkpoint.Ordinal >= a.Ordinal {
			return nil
		}
		st.Checkpoint = &Checkpoint{Ordinal: a.Ordinal, Head: a.Head, Base: a.Base}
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
			return classFailure("review checkpoint could not be saved", ErrStorage, artifacts.ServiceFailure(ctx, "DynamoDB", "TransactWriteItems", s.Table, err))
		}
	}
	return classFailure("review checkpoint remained busy; retry Publish", ErrBusy, nil)
}

type allowanceAction uint8

const (
	allowanceRelease allowanceAction = iota
	allowanceLock
	allowanceReclaim
)

// ReleaseAllowance returns an unused slot without changing the admission or head
// claim. Once a run's slot is locked for execution, it returns ErrAllowanceLocked.
func (s DynamoStore) ReleaseAllowance(ctx context.Context, repo int64, pr int, runID string) error {
	return s.updateAllowance(ctx, repo, pr, runID, allowanceRelease)
}

// LockAllowance pins an admitted automatic run's held slot once generation-0
// pre-agent licensing allows execution, preventing a late competing denial from
// releasing it. If a competing decision already released the slot, it returns
// ErrAllowanceReleased.
func (s DynamoStore) LockAllowance(ctx context.Context, repo int64, pr int, runID string) error {
	return s.updateAllowance(ctx, repo, pr, runID, allowanceLock)
}

// ReclaimAllowance counts a resumed review once (or locks an unmarked legacy
// slot), even if newer runs filled the limit.
func (s DynamoStore) ReclaimAllowance(ctx context.Context, repo int64, pr int, runID string) error {
	return s.updateAllowance(ctx, repo, pr, runID, allowanceReclaim)
}

func (s DynamoStore) updateAllowance(ctx context.Context, repo int64, pr int, runID string, action allowanceAction) error {
	if repo < 1 || pr < 1 || runID == "" {
		return failure.New("review allowance update request is invalid")
	}
	pre := prefix(repo, pr)
	runSK := pre + "run/" + runID
	for i := 0; i < 32; i++ {
		var admitted Admission
		run, err := s.getItem(ctx, runSK, &admitted)
		if err != nil {
			return err
		}
		if run == nil || admitted.RunID != runID || (admitted.Rejection == "" && admitted.Ordinal < 1) {
			return classFailure("review allowance update has no matching admission", ErrNoMatchingAdmission, nil)
		}
		if !admitted.Automatic || admitted.Rejection != "" {
			return nil
		}
		// Older and newly admitted runs have no marker until pre-agent decides:
		// absent = reserved, true = released, false = locked for execution.
		marker, marked := run["allowance_released"]
		var released bool
		if marked {
			b, ok := marker.(*types.AttributeValueMemberBOOL)
			if !ok {
				return failure.New("review progress allowance state is invalid")
			}
			released = b.Value
		}

		var targetReleased bool
		var delta int
		switch action {
		case allowanceRelease:
			if marked {
				if released {
					return nil
				}
				return ErrAllowanceLocked
			}
			targetReleased = true
			delta = -1
		case allowanceLock:
			if marked {
				if !released {
					return nil
				}
				return ErrAllowanceReleased
			}
		case allowanceReclaim:
			if marked && !released {
				return nil
			}
			if marked && released {
				delta = 1
			}
		}

		var items []types.TransactWriteItem
		if delta != 0 {
			var st state
			found, err := s.get(ctx, pre+"state", &st)
			if err != nil {
				return err
			}
			if !found {
				return failure.New("review progress state is missing")
			}
			if st.Revision < 1 {
				return failure.New("review progress state revision is invalid")
			}
			old := st.Revision
			st.Revision++
			if delta > 0 {
				st.claimAllowance()
			} else {
				if !st.Initial || st.Followups < 0 {
					return failure.New("review progress state has no automatic allowance to release")
				}
				if st.Followups > 0 {
					st.Followups--
				} else {
					st.Initial = false
				}
			}
			statePut, err := s.put(pre+"state", st, old)
			if err != nil {
				return err
			}
			items = append(items, statePut)
		}

		// Compare both the run marker and (when changing counts) PR revision in
		// the same transaction so concurrent retries cannot double-count or flip
		// a committed decision. Like Complete, allowance transitions omit
		// maintenance.CheckEpoch because in-flight admitted runs drain during
		// maintenance pauses and recoveries span epochs; maintenance.Configure
		// still enforces owner write authorization on the DynamoDB client.
		item := key(runSK)
		item["data"] = run["data"]
		item["allowance_released"] = &types.AttributeValueMemberBOOL{Value: targetReleased}
		condition := "#data = :data AND attribute_not_exists(#rel)"
		values := map[string]types.AttributeValue{":data": run["data"]}
		if marked {
			condition = "#data = :data AND #rel = :prev"
			values[":prev"] = marker
		}
		runPut := types.TransactWriteItem{Put: &types.Put{
			TableName:                 aws.String(s.Table),
			Item:                      item,
			ConditionExpression:       aws.String(condition),
			ExpressionAttributeNames:  map[string]string{"#data": "data", "#rel": "allowance_released"},
			ExpressionAttributeValues: values,
		}}
		items = append(items, runPut)
		_, err = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		if err == nil {
			return nil
		}
		if !conflict(err) {
			verb := "reclaimed"
			switch action {
			case allowanceRelease:
				verb = "released"
			case allowanceLock:
				verb = "locked"
			}
			return classFailure("review allowance could not be "+verb, ErrStorage, artifacts.ServiceFailure(ctx, "DynamoDB", "TransactWriteItems", s.Table, err))
		}
	}
	return classFailure("review allowance remained busy; retry pre-agent licensing", ErrBusy, nil)
}
