package logctx

import (
	"context"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
)

type invocationHandler func(context.Context, []byte) ([]byte, error)

func (h invocationHandler) Invoke(ctx context.Context, payload []byte) ([]byte, error) {
	return h(ctx, payload)
}

// Lambda attaches the invocation ID before the handler or its middleware runs.
func Lambda(handler any) lambda.Handler {
	h := lambda.NewHandler(handler)
	return invocationHandler(func(ctx context.Context, payload []byte) ([]byte, error) {
		if invocation, ok := lambdacontext.FromContext(ctx); ok {
			ctx = With(ctx, LambdaRequestID, invocation.AwsRequestID)
		}
		return h.Invoke(ctx, payload)
	})
}
