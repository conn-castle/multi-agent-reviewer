package maintenance

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type managedLaunch struct{}
type launchSendKey struct{}

type launchSendState struct {
	entered atomic.Bool
	sent    atomic.Bool
}

const maxLaunchClaimAttempts = 4

func executionWriter(in *sfn.StartExecutionInput) (Writer, error) {
	machine, name := aws.ToString(in.StateMachineArn), aws.ToString(in.Name)
	if machine == "" || name == "" {
		return Writer{}, errors.New("native workflow requires a deterministic name")
	}
	arn := executionIdentity(machine, name)
	return Writer{ID: ExecutionWriterID(arn), Kind: "sfn", Native: arn, Pin: hashValue(aws.ToString(in.Input)), Started: time.Now().Unix()}, nil
}
func executionIdentity(machine, name string) string {
	// StartExecution callers use an unqualified machine ARN.
	return replaceExecution(machine) + ":" + name
}
func replaceExecution(machine string) string {
	for i := 0; i+14 <= len(machine); i++ {
		if machine[i:i+14] == ":stateMachine:" {
			return machine[:i] + ":execution:" + machine[i+14:]
		}
	}
	return ""
}
func digestString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// runLaunch owns exactly one native API invocation, including its SDK retries.
// A retained pending/uncertain predecessor cannot be retired by a later denied
// retry. Exact encrypted request bytes remain available for reconciliation.
func (s Store) runLaunch(ctx context.Context, input any, invoke func(context.Context) (middleware.InitializeOutput, middleware.Metadata, error)) (middleware.InitializeOutput, middleware.Metadata, error) {
	var w Writer
	var e error
	switch in := input.(type) {
	case *sfn.StartExecutionInput:
		w, e = executionWriter(in)
	case *ecs.RunTaskInput:
		w, e = taskWriter(in)
	default:
		return invoke(ctx)
	}
	if e != nil {
		return middleware.InitializeOutput{}, middleware.Metadata{}, e
	}
	raw, e := json.Marshal(input)
	if e != nil {
		return middleware.InitializeOutput{}, middleware.Metadata{}, e
	}
	if len(raw) > 300000 {
		return middleware.InitializeOutput{}, middleware.Metadata{}, errors.New("native launch request exceeds retained record limit; no launch attempted")
	}
	var nonce [24]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return middleware.InitializeOutput{}, middleware.Metadata{}, e
	}
	w.LaunchOwner = hex.EncodeToString(nonce[:])
	w.LaunchState = "prepared"
	w.Request = string(raw)

	var priorItem map[string]dt.AttributeValue
	reentry := false
	read := func(key string) string {
		if v, ok := priorItem[key].(*dt.AttributeValueMemberS); ok {
			return v.Value
		}
		return ""
	}
	for attempt := 0; attempt < maxLaunchClaimAttempts; attempt++ {
		if e = s.Ensure(ctx, w, true); e != nil {
			return middleware.InitializeOutput{}, middleware.Metadata{}, e
		}
		var priorKey string
		priorKey, priorItem, e = s.getWriterOrFinished(ctx, w.ID)
		if e != nil {
			return middleware.InitializeOutput{}, middleware.Metadata{}, e
		}
		reentry = mayHaveLaunched(priorItem)
		if reentry {
			if read("launch_request") != w.Request || read("pin") != w.Pin || read("native") != w.Native {
				return middleware.InitializeOutput{}, middleware.Metadata{}, errors.New("native re-entry differs from the retained exact request")
			}
			w.LaunchOwner = read("launch_owner")
			// The same admission fence applies even to a retained response. Never
			// replace the pending owner or let a later rejection erase its evidence.
			_, e = transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{Check(s.Table, "admission_open"), {ConditionCheck: &dt.ConditionCheck{TableName: aws.String(s.Table), Key: Key(priorKey), ConditionExpression: aws.String("launch_owner=:owner AND launch_state=:state AND pin=:pin AND launch_request=:request"), ExpressionAttributeValues: map[string]dt.AttributeValue{":owner": S(w.LaunchOwner), ":state": S(read("launch_state")), ":pin": S(w.Pin), ":request": S(w.Request)}}}}})
			if e != nil {
				if isConditionalCheckFailed(e) {
					open, readErr := s.Open(ctx, "admission_open")
					if readErr == nil && !open {
						return middleware.InitializeOutput{}, middleware.Metadata{}, ErrPaused
					}
					if readErr != nil {
						return middleware.InitializeOutput{}, middleware.Metadata{}, readErr
					}
				}
				return middleware.InitializeOutput{}, middleware.Metadata{}, e
			}
			if response := read("launch_response"); response != "" {
				var result any
				switch input.(type) {
				case *sfn.StartExecutionInput:
					result = &sfn.StartExecutionOutput{}
				case *ecs.RunTaskInput:
					result = &ecs.RunTaskOutput{}
				}
				if e = json.Unmarshal([]byte(response), result); e != nil {
					return middleware.InitializeOutput{}, middleware.Metadata{}, e
				}
				return middleware.InitializeOutput{Result: result}, middleware.Metadata{}, nil
			}
			if read("launch_state") == "finished" {
				// A registration is finished once AWS showed nothing running under
				// it. Reconstruct only the identity and status that implies.
				switch input.(type) {
				case *sfn.StartExecutionInput:
					return middleware.InitializeOutput{}, middleware.Metadata{}, &st.ExecutionAlreadyExists{Message: aws.String("retained native execution is terminal")}
				case *ecs.RunTaskInput:
					if arn := read("task_arn"); arn != "" {
						return middleware.InitializeOutput{Result: &ecs.RunTaskOutput{Tasks: []et.Task{{TaskArn: aws.String(arn), LastStatus: aws.String("STOPPED")}}}}, middleware.Metadata{}, nil
					}
				}
				return middleware.InitializeOutput{}, middleware.Metadata{}, errors.New("native launch already finished; inspect retained native task identity; no request resent")
			}
			started := int64(0)
			if value, ok := priorItem["started"].(*dt.AttributeValueMemberN); ok {
				started, _ = strconv.ParseInt(value.Value, 10, 64)
			}
			window := 90 * 24 * time.Hour
			if _, ok := input.(*ecs.RunTaskInput); ok {
				window = time.Hour
			}
			// The request deadline bounds the final send inside the native guarantee,
			// including SDK retries. Beyond it, only retained native evidence can help.
			deadline := time.Unix(started, 0).Add(window)
			if started <= 0 || !time.Now().Before(deadline) {
				return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("native idempotency window elapsed (%s); inspect retained request and authoritative launch/stop evidence; no request resent", w.ID)
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
			break
		}
		// Only one invocation can move the exact prepared request to pending.
		// A prior authoritative rejection permits a new attempt of that request.
		_, e = transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{Check(s.Table, "admission_open"), {Update: &dt.Update{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), UpdateExpression: aws.String("SET launch_owner=:owner, launch_state=:pending, launch_request=:request, started=:started REMOVE expires"), ConditionExpression: aws.String("pin=:pin AND (#native=:native) AND (launch_state=:prepared OR launch_state=:rejected)"), ExpressionAttributeNames: map[string]string{"#native": "native"}, ExpressionAttributeValues: map[string]dt.AttributeValue{":owner": S(w.LaunchOwner), ":pending": S("pending"), ":request": S(w.Request), ":pin": S(w.Pin), ":native": S(w.Native), ":prepared": S("prepared"), ":rejected": S("rejected"), ":started": N(w.Started)}}}}})
		if Conflict(e) {
			open, readErr := s.Open(ctx, "admission_open")
			if readErr == nil && !open {
				return middleware.InitializeOutput{}, middleware.Metadata{}, ErrPaused
			}
			logRegistrationCancelled(ctx, "claim_native_launch", w.Kind, e)
			if readErr != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, readErr
			}
			_, winnerItem, readErr := s.getWriterOrFinished(ctx, w.ID)
			if readErr != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, readErr
			}
			if mayHaveLaunched(winnerItem) {
				if attempt+1 == maxLaunchClaimAttempts {
					return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("native launch claim conflicted repeatedly (%s); inspect retained registration before retrying: %w", w.ID, ErrConflict)
				}
				continue
			}
			return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("native launch is already registered or unconfirmed (%s); inspect the retained exact launch request and native identity before retrying", w.ID)
		}
		if e != nil {
			logRegistrationCancelled(ctx, "claim_native_launch", w.Kind, e)
			return middleware.InitializeOutput{}, middleware.Metadata{}, e
		}
		break
	}
	var out middleware.InitializeOutput
	var metadata middleware.Metadata
	var launchErr error
	var sendState launchSendState
	noSend := ctx.Err() != nil
	if noSend {
		launchErr = ctx.Err()
	} else {
		invokeCtx := context.WithValue(context.WithValue(ctx, managedLaunch{}, true), launchSendKey{}, &sendState)
		out, metadata, launchErr = invoke(invokeCtx)
	}
	state, code, nativeID := "uncertain", "", ""
	if launchErr == nil {
		switch response := out.Result.(type) {
		case *sfn.StartExecutionOutput:
			if response != nil && aws.ToString(response.ExecutionArn) == w.Native {
				state = "launched"
			}
		case *ecs.RunTaskOutput:
			if response != nil && len(response.Tasks) > 0 {
				state = "launched"
				if len(response.Tasks) == 1 {
					nativeID = aws.ToString(response.Tasks[0].TaskArn)
				}
			}
			attempts, ok := retry.GetAttemptResults(metadata)
			if response != nil && len(response.Tasks) == 0 && len(response.Failures) > 0 && ok && len(attempts.Results) == 1 && attempts.Results[0].Err == nil {
				state, code = "rejected", "ECSFailure"
				launchErr = errors.New("ECS rejected the task launch; inspect the retained request and task definition")
			}
		}
	} else if noSend {
		state, code = "rejected", "ContextCanceledBeforeInvoke"
	} else if rejection, ok := rejectedLaunch(launchErr, metadata); ok {
		state, code = "rejected", rejection
	} else if sendState.entered.Load() && !sendState.sent.Load() {
		if errors.Is(launchErr, context.Canceled) || errors.Is(launchErr, context.DeadlineExceeded) {
			state, code = "rejected", "ContextCanceledBeforeSend"
		} else {
			state, code = "rejected", "PreSendError"
		}
	} else if reentry {
		if _, isSFN := input.(*sfn.StartExecutionInput); isSFN {
			var alreadyExists *st.ExecutionAlreadyExists
			if errors.As(launchErr, &alreadyExists) {
				state = "launched"
			}
		}
	}
	// A later rejection says nothing about the predecessor. Keep its original
	// pending/uncertain registration, even if every attempt of this retry rejects.
	if reentry && state != "launched" {
		return out, metadata, launchErrOrUnknown(launchErr)
	}
	requestID, _ := awsmiddleware.GetRequestIDMetadata(metadata)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// The outcome of this attempt, written as one unit by either save below:
	// its rejection code, request ID and, once launched, its launch time,
	// reply and task.
	outcome := []string{"rejection_code=:code", "launch_request_id=:request_id"}
	values := map[string]dt.AttributeValue{":code": S(code), ":request_id": S(requestID), ":owner": S(w.LaunchOwner), ":pin": S(w.Pin)}
	if state == "launched" {
		// Lifecycle settlement does not believe AWS reporting no such launch
		// for a while after this moment, as AWS's reads can lag its acceptance.
		outcome = append(outcome, "launched_at=if_not_exists(launched_at, :launched_at)")
		values[":launched_at"] = N(time.Now().Unix())
		if launchErr == nil {
			response, marshal := json.Marshal(out.Result)
			if marshal == nil && len(response) <= 80000 {
				outcome = append(outcome, "launch_response=:response")
				values[":response"] = S(string(response))
			}
		}
	}
	if state == "rejected" {
		outcome = append(outcome, "expires=:expires")
		values[":expires"] = N(time.Now().Add(rejectedWriterTTL).Unix())
	}
	if nativeID != "" {
		outcome = append(outcome, "task_arn=:task")
		values[":task"] = S(nativeID)
	}
	with := func(extra map[string]dt.AttributeValue) map[string]dt.AttributeValue {
		all := maps.Clone(values)
		maps.Copy(all, extra)
		return all
	}
	update := &dt.Update{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), UpdateExpression: aws.String("SET launch_state=:state, " + strings.Join(outcome, ", ")), ConditionExpression: aws.String("launch_owner=:owner AND launch_state=:pending AND pin=:pin"), ExpressionAttributeValues: with(map[string]dt.AttributeValue{":state": S(state), ":pending": S("pending")})}
	if reentry {
		update.ConditionExpression = aws.String("launch_owner=:owner AND (launch_state=:pending OR launch_state=:uncertain OR launch_state=:launched) AND pin=:pin")
		update.ExpressionAttributeValues[":uncertain"] = S("uncertain")
		update.ExpressionAttributeValues[":launched"] = S("launched")
	}
	_, save := transactWithRetry(cleanup, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: update}}})
	if state == "launched" && isConditionalCheckFailed(save) {
		// Pause or an end event can finish the registration while this launch
		// is in flight, once AWS shows its workflow or task ended; the save
		// above then fails its condition. AWS's reply still proves the launch:
		// write this attempt's outcome on the finished registration as the save
		// above would have, replacing what is there, while the registration
		// stays finished, and return the reply. An exact re-entry then returns
		// the same reply. A recorded different task is an error, not an
		// overwrite. A save that failed for another reason, such as
		// throttling, is reported below as it is.
		extra := map[string]dt.AttributeValue{":finished": S("finished"), ":fin_expires": N(time.Now().Add(finishedWriterTTL).Unix())}
		kept := &dt.Update{TableName: aws.String(s.Table), Key: Key("finished/" + w.ID), UpdateExpression: aws.String("SET " + strings.Join(outcome, ", ") + ", expires=if_not_exists(expires, :fin_expires)"), ConditionExpression: aws.String("launch_owner=:owner AND launch_state=:finished AND pin=:pin"), ExpressionAttributeValues: with(extra)}
		if nativeID != "" {
			kept.ConditionExpression = aws.String(aws.ToString(kept.ConditionExpression) + " AND (attribute_not_exists(task_arn) OR task_arn=:empty OR task_arn=:task)")
			kept.ExpressionAttributeValues[":empty"] = S("")
		}
		_, e := transactWithRetry(cleanup, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: kept}}})
		if isConditionalCheckFailed(e) {
			keptLegacy := &dt.Update{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), UpdateExpression: aws.String("SET " + strings.Join(outcome, ", ")), ConditionExpression: aws.String("launch_owner=:owner AND launch_state=:finished AND pin=:pin"), ExpressionAttributeValues: with(map[string]dt.AttributeValue{":finished": S("finished")})}
			if nativeID != "" {
				keptLegacy.ConditionExpression = aws.String(aws.ToString(keptLegacy.ConditionExpression) + " AND (attribute_not_exists(task_arn) OR task_arn=:empty OR task_arn=:task)")
				keptLegacy.ExpressionAttributeValues[":empty"] = S("")
			}
			_, e = transactWithRetry(cleanup, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: keptLegacy}}})
		}
		if e == nil {
			return out, metadata, launchErr
		}
		save = errors.Join(save, e)
	}
	if save != nil {
		return out, metadata, fmt.Errorf("native launch outcome could not be retained (%s); preserve registration and inspect the exact request: %w", w.ID, errors.Join(launchErr, save))
	}
	if state == "uncertain" {
		return out, metadata, fmt.Errorf("native launch remains unconfirmed (%s); exact request and native identity are retained; inspect native launch/stop evidence before retrying: %w", w.ID, launchErrOrUnknown(launchErr))
	}
	return out, metadata, launchErr
}

// mayHaveLaunched reports whether a registration's request was, or could have
// been, sent and not rejected. A prepared request was never sent.
func mayHaveLaunched(item map[string]dt.AttributeValue) bool {
	state, ok := item["launch_state"].(*dt.AttributeValueMemberS)
	return ok && (state.Value == "pending" || state.Value == "uncertain" || state.Value == "launched" || state.Value == "finished")
}

// ExecutionFence ties the transaction that retires an unsent launch to
// the execution it protects. Commit it together with the replacement claim.
type ExecutionFence struct {
	Name  string
	Items []dt.TransactWriteItem
}

// FenceExecution returns nil if the request may have reached Step Functions.
// Otherwise the transaction races the transition to pending. A later start
// sees a finished registration and returns ExecutionAlreadyExists. Once
// admission closes, only Drain may settle a prepared launch.
func (s Store) FenceExecution(ctx context.Context, in *sfn.StartExecutionInput) (*ExecutionFence, error) {
	w, e := executionWriter(in)
	if e != nil {
		return nil, e
	}
	_, item, e := s.getWriterOrFinished(ctx, w.ID)
	if e != nil || mayHaveLaunched(item) {
		return nil, e
	}
	raw, e := json.Marshal(in)
	if e != nil {
		return nil, e
	}
	table := aws.String(s.Table)
	return &ExecutionFence{Name: *in.Name, Items: []dt.TransactWriteItem{
		Check(s.Table, "admission_open"),
		{Update: &dt.Update{
			TableName: table, Key: Key("writer/" + w.ID),
			UpdateExpression:         aws.String("SET launch_state=:finished, launch_request=:request, pin=:pin, #native=:native, launch_owner=if_not_exists(launch_owner, :none), expires=:expires"),
			ConditionExpression:      aws.String("attribute_not_exists(pk) OR (pin=:pin AND launch_state IN (:prepared, :rejected))"),
			ExpressionAttributeNames: map[string]string{"#native": "native"},
			ExpressionAttributeValues: map[string]dt.AttributeValue{
				":finished": S("finished"), ":prepared": S("prepared"), ":rejected": S("rejected"),
				":request": S(string(raw)), ":pin": S(w.Pin), ":native": S(w.Native),
				":none": S(""), ":expires": N(time.Now().Add(rejectedWriterTTL).Unix()),
			},
		}},
		{ConditionCheck: &dt.ConditionCheck{TableName: table, Key: Key("finished/" + w.ID), ConditionExpression: aws.String("attribute_not_exists(pk)")}},
	}}, nil
}

func launchErrOrUnknown(e error) error {
	if e != nil {
		return e
	}
	return errors.New("native response did not prove launch or rejection")
}

// Only explicit service rejection responses count. Every SDK attempt must be a
// known rejection; a lost response/5xx followed by AccessDenied remains uncertain.
func rejectedAttempts(metadata middleware.Metadata) (string, bool) {
	attempts, ok := retry.GetAttemptResults(metadata)
	if !ok || len(attempts.Results) == 0 {
		return "", false
	}
	code := ""
	for _, attempt := range attempts.Results {
		var unsent *launchNotSent
		if errors.As(attempt.Err, &unsent) {
			code = "ContextCanceledBeforeSend"
			continue
		}
		var response *smithyhttp.ResponseError
		var api smithy.APIError
		if !errors.As(attempt.Err, &response) || !errors.As(attempt.Err, &api) || (response.HTTPStatusCode() != 400 && response.HTTPStatusCode() != 403 && response.HTTPStatusCode() != 429) {
			return "", false
		}
		switch api.ErrorCode() {
		case "ThrottlingException", "Throttling", "TooManyRequestsException", "ExecutionLimitExceeded", "AccessDenied", "AccessDeniedException", "InvalidExecutionInput", "InvalidArn", "InvalidName", "ValidationException", "InvalidParameterException", "ClientException", "ClusterNotFoundException", "StateMachineDoesNotExist", "StateMachineDeleting", "UnrecognizedClientException", "InvalidSignatureException":
			code = api.ErrorCode()
		default:
			return "", false
		}
	}
	return code, true
}

type ExecutionStarter interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}
type TaskStarter interface {
	RunTask(context.Context, *ecs.RunTaskInput, ...func(*ecs.Options)) (*ecs.RunTaskOutput, error)
}

func captureLaunchMetadata(destination *middleware.Metadata) func(*middleware.Stack) error {
	return func(stack *middleware.Stack) error {
		if e := guardLaunchSend(stack); e != nil {
			return e
		}
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("MARLaunchOutcome", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			if state, _ := ctx.Value(launchSendKey{}).(*launchSendState); state != nil {
				state.entered.Store(true)
			}
			out, metadata, e := next.HandleInitialize(ctx, in)
			*destination = metadata
			return out, metadata, e
		}), middleware.Before)
	}
}
func (s Store) StartExecution(ctx context.Context, api ExecutionStarter, in *sfn.StartExecutionInput) (*sfn.StartExecutionOutput, error) {
	out, _, e := s.runLaunch(ctx, in, func(ctx context.Context) (middleware.InitializeOutput, middleware.Metadata, error) {
		var metadata middleware.Metadata
		result, e := api.StartExecution(ctx, in, func(o *sfn.Options) { o.APIOptions = append(o.APIOptions, captureLaunchMetadata(&metadata)) })
		return middleware.InitializeOutput{Result: result}, metadata, e
	})
	result, _ := out.Result.(*sfn.StartExecutionOutput)
	return result, e
}
func (s Store) RunTask(ctx context.Context, api TaskStarter, in *ecs.RunTaskInput) (*ecs.RunTaskOutput, error) {
	out, _, e := s.runLaunch(ctx, in, func(ctx context.Context) (middleware.InitializeOutput, middleware.Metadata, error) {
		var metadata middleware.Metadata
		result, e := api.RunTask(ctx, in, func(o *ecs.Options) { o.APIOptions = append(o.APIOptions, captureLaunchMetadata(&metadata)) })
		return middleware.InitializeOutput{Result: result}, metadata, e
	})
	result, _ := out.Result.(*ecs.RunTaskOutput)
	return result, e
}

func rejectedLaunch(e error, metadata middleware.Metadata) (string, bool) {
	var invalid *smithy.InvalidParamsError
	var value smithy.InvalidParamsError
	if errors.As(e, &invalid) || errors.As(e, &value) {
		attempts, _ := retry.GetAttemptResults(metadata)
		if len(attempts.Results) == 0 {
			return "InvalidParams", true
		}
	}
	return rejectedAttempts(metadata)
}

// Closing admission fences a prepared request: the before-effect transition
// can no longer win. This is conditional state proof, not lease/listing inference.
func (s Store) RejectPrepared(ctx context.Context, w Writer) error {
	_, e := transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{ConditionCheck: &dt.ConditionCheck{TableName: aws.String(s.Table), Key: Key(Control), ConditionExpression: aws.String("admission_open=:closed"), ExpressionAttributeValues: map[string]dt.AttributeValue{":closed": &dt.AttributeValueMemberBOOL{Value: false}}}}, {Update: &dt.Update{TableName: aws.String(s.Table), Key: Key("writer/" + w.ID), UpdateExpression: aws.String("SET launch_state=:rejected, rejection_code=:code, expires=:expires"), ConditionExpression: aws.String("launch_state=:prepared AND launch_owner=:owner AND pin=:pin"), ExpressionAttributeValues: map[string]dt.AttributeValue{":rejected": S("rejected"), ":prepared": S("prepared"), ":owner": S(w.LaunchOwner), ":pin": S(w.Pin), ":code": S("AdmissionClosedBeforeLaunch"), ":expires": N(time.Now().Add(rejectedWriterTTL).Unix())}}}}})
	return e
}

// CaptureLaunchMetadata retains the SDK's complete attempt history for native
// adapters that already have their own before-effect ownership records.
func CaptureLaunchMetadata(destination *middleware.Metadata) func(*middleware.Stack) error {
	return captureLaunchMetadata(destination)
}

// TaskLaunchRejection proves no task launched only when all SDK attempts are
// definitive rejections, or the sole response explicitly reports only failures.
func TaskLaunchRejection(e error, out *ecs.RunTaskOutput, metadata middleware.Metadata) (string, bool) {
	if e != nil {
		return rejectedLaunch(e, metadata)
	}
	attempts, ok := retry.GetAttemptResults(metadata)
	if out != nil && len(out.Tasks) == 0 && len(out.Failures) > 0 && ok && len(attempts.Results) == 1 && attempts.Results[0].Err == nil {
		return "ECSFailure", true
	}
	return "", false
}

// The transport is reached through Deserialize after serialization/signing and
// inside each SDK attempt. Only this explicit short-circuit proves no send;
// a context error returned after next is always ambiguous.
type launchNotSent struct{ error }

func (e *launchNotSent) Unwrap() error { return e.error }

func guardLaunchSend(stack *middleware.Stack) error {
	if _, exists := stack.Deserialize.Get("MARLaunchBeforeSend"); exists {
		return nil
	}
	return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc("MARLaunchBeforeSend", func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
		if e := ctx.Err(); e != nil {
			return middleware.DeserializeOutput{}, middleware.Metadata{}, &launchNotSent{e}
		}
		if state, _ := ctx.Value(launchSendKey{}).(*launchSendState); state != nil {
			state.sent.Store(true)
		}
		return next.HandleDeserialize(ctx, in)
	}), middleware.Before)
}
