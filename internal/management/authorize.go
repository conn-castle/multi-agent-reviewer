package management

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacapacity"
)

// AuthorizePaid checks only numeric identity and the current grant generation.
// It is exposed through an IAM-only Lambda, never an HTTP route.
func AuthorizePaid(ctx context.Context, c Config, store Store, id int64) (bool, error) {
	if !c.Valid() || id <= 0 {
		return false, nil
	}
	_, err := (Handler{Store: store}).grant(ctx, c, User{ID: id})
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	return err == nil, err
}

type PaidAuthorization struct {
	SenderID int64 `json:"sender_id"`
}
type PaidAuthorizationResult struct {
	Allowed bool `json:"allowed"`
}

// PaidAuthorizer checks the sender's current grant through the IAM-only Lambda.
// The lookup is read-only, so retrying transient invocation failures is safe.
func PaidAuthorizer(client lambdacapacity.Client, function, action string) func(context.Context, int64) (bool, error) {
	return func(ctx context.Context, id int64) (bool, error) {
		raw, _ := json.Marshal(PaidAuthorization{SenderID: id})
		out, err := lambdacapacity.InvokeReadOnly(ctx, client, &lambda.InvokeInput{FunctionName: aws.String(function), Payload: raw})
		if err != nil {
			return false, artifacts.ServiceFailure(ctx, "Lambda", "Invoke", function, err)
		}
		if out == nil || out.FunctionError != nil {
			return false, failure.New(action + " administrator authorization failed")
		}
		var result PaidAuthorizationResult
		if json.Unmarshal(out.Payload, &result) != nil {
			return false, failure.New(action + " authorization result is invalid")
		}
		return result.Allowed, nil
	}
}
