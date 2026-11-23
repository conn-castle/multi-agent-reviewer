package logctx

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync/atomic"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
)

type invocationHandler func(context.Context, []byte) ([]byte, error)

func (h invocationHandler) Invoke(ctx context.Context, payload []byte) ([]byte, error) {
	return h(ctx, payload)
}

type invocationErrorKey struct{}

// Lambda attaches the invocation ID before middleware runs. When the handler
// returns an error and no Error record was written with the invocation context
// during the invocation, it writes invocation_failed with the error's cause
// fields: a failure is logged once, where it is handled. Any Error record
// counts, so a handler that logs one failure at Error and then returns a
// different error leaves the returned error to the Lambda runtime's own
// payload record. A panic always gets its own record before it continues to
// the Lambda runtime.
func Lambda(handler any) lambda.Handler {
	return wrapLambda(handler, false)
}

// LambdaWithStart logs the invocation before Lambda middleware can block.
func LambdaWithStart(handler any) lambda.Handler {
	return wrapLambda(handler, true)
}

func wrapLambda(handler any, start bool) lambda.Handler {
	h := lambda.NewHandler(handler)
	return invocationHandler(func(ctx context.Context, payload []byte) ([]byte, error) {
		if invocation, ok := lambdacontext.FromContext(ctx); ok {
			ctx = With(ctx, LambdaRequestID, RequestID(invocation.AwsRequestID))
		}
		if start && slog.Default().Enabled(ctx, slog.LevelInfo) {
			Phase(lambdaIdentity(ctx, payload), "invocation_start")
		}
		var written atomic.Bool
		ctx = context.WithValue(ctx, invocationErrorKey{}, &written)
		defer func() {
			if value := recover(); value != nil {
				var stack [4096]byte
				n := runtime.Stack(stack[:], false)
				slog.ErrorContext(ctx, "invocation_failed", "panic", true,
					"panic_type", fmt.Sprintf("%T", value), "stack", string(stack[:n]))
				panic(value)
			}
		}()
		response, err := h.Invoke(ctx, payload)
		if err != nil && !written.Load() {
			slog.LogAttrs(ctx, slog.LevelError, "invocation_failed", CauseOf(err).Attr())
		}
		return response, err
	})
}

// CloudFormation logs just before the SDK sends the custom-resource response.
func CloudFormation(handle cfn.CustomResourceFunction) cfn.CustomResourceLambdaFunction {
	return cfn.LambdaWrap(func(ctx context.Context, event cfn.Event) (string, map[string]any, error) {
		ctx = With(ctx, "cloudformation_request_id", RequestID(event.RequestID), "stack_arn", CloudFormationID(event.StackID))
		id, data, err := handle(ctx, event)
		Phase(ctx, "respond_cloudformation")
		return id, data, err
	})
}
