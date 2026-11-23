package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// Waiter connects AWS events to the update workflow's waits. Every relevant
// event, and every step before it looks at AWS, increments a counter. The wait
// that follows a step parks its Step Functions task token only if the counter
// is still the step's own. So an event that arrives between the step's look
// and the park is never lost (the park fails and the wait ends at once), and
// only the latest step's wait can be parked: a wait whose step was overtaken,
// such as one still in flight from a stopped Parallel branch or an earlier
// execution, ends at once instead of displacing the current wait's token.
//
// The record's format is read by the next release's code during the update
// that installs it, so it must stay compatible.
type Waiter interface {
	// Look increments the counter for a step about to look at AWS and returns
	// the step's value.
	Look(ctx context.Context) (int64, error)
	// Park stores token if the counter still equals seq. False means an event
	// or another step came after the step that returned seq.
	Park(ctx context.Context, token string, seq int64) (bool, error)
	// Wake increments the counter and removes and returns the parked token.
	Wake(ctx context.Context) (string, error)
}

// TaskAPI ends a parked wait.
type TaskAPI interface {
	SendTaskSuccess(context.Context, *sfn.SendTaskSuccessInput, ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error)
}

type signalAPI interface {
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// Signals is the Waiter record in the lifecycle table.
type Signals struct {
	API   signalAPI
	Table string
}

const waiterKey = "waiter"

func (s Signals) Look(ctx context.Context) (int64, error) {
	out, e := s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: maintenance.Key(waiterKey),
		UpdateExpression:          aws.String("ADD seq :one"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": maintenance.N(1)},
		ReturnValues:              types.ReturnValueUpdatedNew,
	})
	if e != nil {
		return 0, e
	}
	if out == nil || number(out.Attributes, "seq") <= 0 {
		return 0, errors.New("empty waiter record response")
	}
	return number(out.Attributes, "seq"), nil
}

func (s Signals) Park(ctx context.Context, token string, seq int64) (bool, error) {
	_, e := s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: maintenance.Key(waiterKey),
		UpdateExpression:          aws.String("SET #token = :token"),
		ConditionExpression:       aws.String("seq = :seq"),
		ExpressionAttributeNames:  map[string]string{"#token": "token"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":token": maintenance.S(token), ":seq": maintenance.N(seq)},
	})
	var changed *types.ConditionalCheckFailedException
	if errors.As(e, &changed) {
		return false, nil
	}
	return e == nil, e
}

func (s Signals) Wake(ctx context.Context) (string, error) {
	out, e := s.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.Table), Key: maintenance.Key(waiterKey),
		UpdateExpression:          aws.String("ADD seq :one REMOVE #token"),
		ExpressionAttributeNames:  map[string]string{"#token": "token"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": maintenance.N(1)},
		ReturnValues:              types.ReturnValueAllOld,
	})
	if e != nil || out == nil {
		return "", e
	}
	token, _ := out.Attributes["token"].(*types.AttributeValueMemberS)
	if token == nil {
		return "", nil
	}
	return token.Value, nil
}

// Wake records an AWS event and ends the update's parked wait, if any. Once
// the token is removed, a retry of the event cannot end that wait, so a
// failure to end it is logged and the wait ends at its safety re-check
// (TimeoutSecondsPath) instead. A failure to record the event is returned to
// the caller: the Failure function returns it so that Lambda runs it again,
// and the update worker logs it.
func (u Updater) Wake(ctx context.Context) error {
	_, e := u.WakeWithConfirmation(ctx)
	return e
}

// WakeWithConfirmation is Wake, and also reports whether Step Functions
// accepted the callback that ends the parked wait.
func (u Updater) WakeWithConfirmation(ctx context.Context) (bool, error) {
	token, e := u.Signals.Wake(ctx)
	if e != nil || token == "" {
		return false, e
	}
	released, e := u.release(ctx, token)
	if e != nil {
		slog.ErrorContext(ctx, "lifecycle_wake_failed", awsFailure(e))
	}
	return released, nil
}

// wait parks the workflow's task token until the next event. If an event
// arrived since the step looked at AWS, the wait ends at once. If the token
// cannot be parked or the wait cannot be ended, the error is logged and the
// wait ends at its safety re-check, which runs the step again: an error here
// would fail the update. A step that could not update the event counter
// reports seq 0, and its wait likewise ends at the re-check.
func (u Updater) wait(ctx context.Context, in StepInput) error {
	if in.Token == "" {
		return errors.New("the update's wait has no task token")
	}
	if u.Signals == nil {
		return errors.New("the update's waits are not configured")
	}
	if in.Seq <= 0 {
		return nil
	}
	logctx.Phase(logctx.With(ctx, "update_operation_id", logctx.Token(in.Operation), "execution_arn", logctx.ExecutionARN(in.Execution)), "wait_for_update_event")
	parked, e := u.Signals.Park(ctx, in.Token, in.Seq)
	switch {
	case e != nil:
		slog.ErrorContext(ctx, "lifecycle_wait_unparked", "operation", in.Operation, awsFailure(failure.Wrap("could not wait for AWS", e)))
	case !parked:
		if _, e = u.release(ctx, in.Token); e != nil {
			slog.ErrorContext(ctx, "lifecycle_wait_unreleased", "operation", in.Operation, awsFailure(e))
		}
	}
	return nil
}

// release ends a parked wait. A wait that already ended, by its safety
// re-check or an earlier event, is not an error.
func (u Updater) release(ctx context.Context, token string) (bool, error) {
	_, e := u.Tasks.SendTaskSuccess(ctx, &sfn.SendTaskSuccessInput{TaskToken: aws.String(token), Output: aws.String(`{"woken":true}`)})
	var timedOut *sfnt.TaskTimedOut
	var missing *sfnt.TaskDoesNotExist
	var invalid *sfnt.InvalidToken
	if errors.As(e, &timedOut) || errors.As(e, &missing) || errors.As(e, &invalid) {
		return false, nil
	}
	if e != nil {
		return false, failure.Wrap("could not continue the update workflow", e)
	}
	return true, nil
}

// awsFailure keeps the existing operator-facing reason for a failed AWS call:
// err's MAR-authored message followed by the screened AWS error code, or else
// the dependency's type, never the dependency's text. The dependency is the
// cause of the first MAR-authored failure in err's chain, however err wraps
// it, so a wrapper's type is never reported. Without an authored message the
// reason is the diagnosis of err itself.
func awsFailure(err error) slog.Attr {
	cause := logctx.CauseOf(err)
	dependency := err
	var authored interface {
		error
		AuthoredFailure()
	}
	if errors.As(err, &authored) {
		if wrapped := errors.Unwrap(authored); wrapped != nil {
			dependency = wrapped
		}
	}
	reason := fmt.Sprintf("dependency failure (%T)", dependency)
	if cause.ErrorCode != "" {
		reason = "AWS " + cause.ErrorCode
	}
	if cause.Detail != "" {
		reason = cause.Detail + ": " + reason
	}
	return slog.Group("", "reason", reason, cause.Attr())
}
