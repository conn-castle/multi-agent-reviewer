package lambdacapacity

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
)

type fake struct {
	calls           int
	failure         error
	functionFailure bool
}

func (f *fake) Invoke(_ context.Context, _ *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	f.calls++
	var options lambda.Options
	for _, opt := range opts {
		opt(&options)
	}
	if options.RetryMaxAttempts != 1 {
		panic("SDK ambiguous retries enabled")
	}
	if f.failure != nil && (f.calls == 1 || f.functionFailure) {
		return nil, f.failure
	}
	out := &lambda.InvokeOutput{StatusCode: 200}
	if f.functionFailure {
		value := "Unhandled"
		out.FunctionError = &value
	}
	return out, nil
}
func TestOnlyExplicitCapacityRejectionRetries(t *testing.T) {
	for _, code := range []string{"TooManyRequestsException", "ServiceException", "AWSLambdaException", "SdkClientException"} {
		t.Run(code, func(t *testing.T) {
			f := &fake{failure: &smithy.GenericAPIError{Code: code, Message: "private"}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, err := Invoke(ctx, f, &lambda.InvokeInput{})
			if code == "TooManyRequestsException" {
				if err != nil || f.calls != 2 {
					t.Fatalf("safe rejection did not retry: %v calls=%d", err, f.calls)
				}
			} else if err == nil || f.calls != 1 {
				t.Fatalf("ambiguous failure retried: %v calls=%d", err, f.calls)
			}
		})
	}
}
func TestDeadlineAndApplicationFailureNeverReplay(t *testing.T) {
	f := &fake{failure: &smithy.GenericAPIError{Code: "TooManyRequestsException"}, functionFailure: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Invoke(ctx, f, &lambda.InvokeInput{})
	if !errors.Is(err, context.Canceled) || f.calls != 1 {
		t.Fatal("deadline not bounded")
	}
	f = &fake{functionFailure: true}
	out, err := Invoke(context.Background(), f, &lambda.InvokeInput{})
	if err != nil || out.FunctionError == nil || f.calls != 1 {
		t.Fatal("application replayed")
	}
}

// Exercise the real SDK boundary: a read-only lookup may safely recover from
// an ambiguous service response, while a mutating invocation must not replay.
func TestReadOnlyInvocationRetainsTransientSDKRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly bool
		status   int
		code     string
		want     int32
		rejects  int32
	}{
		{"read_only_service", true, 500, "ServiceException", 2, 1},
		{"mutating_service", false, 500, "ServiceException", 1, 1},
		{"read_only_capacity", true, 429, "TooManyRequestsException", 2, 1},
		{"read_only_capacity_after_three_rejections", true, 429, "TooManyRequestsException", 4, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) <= tc.rejects {
					w.Header().Set("X-Amzn-ErrorType", tc.code)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"message":"temporary"}`))
					return
				}
				_, _ = w.Write([]byte(`{"allowed":true}`))
			}))
			defer server.Close()
			client := lambda.New(lambda.Options{
				Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				BaseEndpoint: aws.String(server.URL),
				Retryer:      retry.NewStandard(func(o *retry.StandardOptions) { o.MaxBackoff = time.Millisecond }),
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			call := Invoke
			if tc.readOnly {
				call = InvokeReadOnly
			}
			out, err := call(ctx, client, &lambda.InvokeInput{FunctionName: aws.String("authorize")})
			if calls.Load() != tc.want {
				t.Fatalf("HTTP calls=%d want %d", calls.Load(), tc.want)
			}
			if tc.readOnly {
				if err != nil || out == nil || string(out.Payload) != `{"allowed":true}` {
					t.Fatalf("read-only lookup failed: %v %#v", err, out)
				}
			} else if err == nil {
				t.Fatal("ambiguous mutation reported successful")
			}
		})
	}
}

func TestReadOnlySustainedThrottleUsesOneSDKRetryBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-ErrorType", "TooManyRequestsException")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"capacity unavailable"}`))
	}))
	defer server.Close()
	client := lambda.New(lambda.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL),
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) { o.MaxBackoff = time.Millisecond })})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := InvokeReadOnly(ctx, client, &lambda.InvokeInput{FunctionName: aws.String("authorize")})
	if err == nil || calls.Load() != 9 {
		t.Fatalf("SDK throttle budget multiplied: error=%v HTTP calls=%d", err, calls.Load())
	}
}

func TestReadOnlyCallerDeadlineAndCancellationStopSDKBackoff(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Amzn-ErrorType", "TooManyRequestsException")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"message":"capacity unavailable"}`))
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			var backoffs atomic.Int32
			client := lambda.New(lambda.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL),
				Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) {
						backoffs.Add(1)
						if mode == "cancel" {
							cancel()
						}
						return time.Hour, nil
					})
				})})
			_, err := InvokeReadOnly(ctx, client, &lambda.InvokeInput{FunctionName: aws.String("authorize")})
			want := context.DeadlineExceeded
			if mode == "cancel" {
				want = context.Canceled
			}
			if !errors.Is(err, want) || calls.Load() != 1 || backoffs.Load() != 1 {
				t.Fatalf("caller bound did not stop SDK backoff: error=%v HTTP calls=%d backoffs=%d", err, calls.Load(), backoffs.Load())
			}
		})
	}
}

func TestReadOnlyFunctionErrorIsReturnedWithoutReplay(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amz-Function-Error", "Unhandled")
		_, _ = w.Write([]byte(`{"errorMessage":"application failed"}`))
	}))
	defer server.Close()
	client := lambda.New(lambda.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL),
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) { o.MaxBackoff = time.Millisecond })})
	out, err := InvokeReadOnly(context.Background(), client, &lambda.InvokeInput{FunctionName: aws.String("authorize")})
	if err != nil || out == nil || aws.ToString(out.FunctionError) != "Unhandled" || calls.Load() != 1 {
		t.Fatalf("function result replayed or lost: error=%v output=%+v HTTP calls=%d", err, out, calls.Load())
	}
}
