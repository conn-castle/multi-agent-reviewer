// Package lambdacapacity adds bounded retries for pre-start capacity rejection.
package lambdacapacity

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
)

type Client interface {
	Invoke(context.Context, *lambda.InvokeInput, ...func(*lambda.Options)) (*lambda.InvokeOutput, error)
}

// Invoke never retries an ambiguous service error or a function/application
// result. Its short wait remains bounded by the caller's original deadline.
func Invoke(ctx context.Context, c Client, in *lambda.InvokeInput) (*lambda.InvokeOutput, error) {
	return invoke(ctx, c, in, func(o *lambda.Options) { o.RetryMaxAttempts = 1 })
}

// InvokeReadOnly allows up to nine SDK attempts for transient and capacity
// errors under the caller's original deadline, without an outer retry loop.
// It retains the client's standard backoff and transient error handling.
// Use it only when replaying the function is safe:
// a failed response may follow a successfully executed invocation.
func InvokeReadOnly(ctx context.Context, c Client, in *lambda.InvokeInput) (*lambda.InvokeOutput, error) {
	return c.Invoke(ctx, in, func(o *lambda.Options) { o.RetryMaxAttempts = 9 })
}

func invoke(ctx context.Context, c Client, in *lambda.InvokeInput, options ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	for attempt := 0; ; attempt++ {
		out, err := c.Invoke(ctx, in, options...)
		var api smithy.APIError
		if err == nil || !errors.As(err, &api) || api.ErrorCode() != "TooManyRequestsException" || attempt >= 8 {
			return out, err
		}
		delay := time.Duration(rand.Int64N(int64(min(2*time.Second, 100*time.Millisecond<<attempt)) + 1))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}
