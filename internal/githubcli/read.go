package githubcli

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

// Only REST reads are replayed. Writes may have succeeded before their response
// was lost, so their callers must reconcile instead of using this retry loop.
func (c Client) read(ctx context.Context, operation, path string, args []string) ([]byte, error) {
	var out []byte
	err := retry.Do(ctx, "github_read", func() error {
		finish := requestTiming(ctx, operation, path)
		var err error
		out, err = c.invoke(ctx, args, nil)
		if err == nil {
			body, _ := responseBody(out)
			if !json.Valid(body) {
				err = InvalidResponse(operation, path, out, "GitHub response was not valid JSON")
			}
		}
		finish(out, err)
		if err != nil {
			var invalid *RequestError
			if errors.As(err, &invalid) {
				return err
			}
			return requestFailure(operation, path, err, out)
		}
		return nil
	}, transientRequestFailure)
	return out, err
}

func transientRequestFailure(err error) bool {
	var request *RequestError
	return errors.As(err, &request) && transientReadFailure(request)
}

// GraphQLRead is only for trusted, read-only queries. General GraphQL and REST
// mutations remain single-attempt operations because replay may duplicate writes.
func (c Client) GraphQLRead(ctx context.Context, payload []byte) ([]byte, error) {
	var body []byte
	err := retry.Do(ctx, "github_graphql_read", func() error {
		var err error
		body, err = c.GraphQL(ctx, payload)
		return err
	}, transientRequestFailure)
	return body, err
}

func transientReadFailure(err *RequestError) bool {
	switch err.Transport {
	case "timeout", "dns", "connection_reset", "connection_refused":
		return true
	case "http":
		return err.Diagnostic.Status == 500 || err.Diagnostic.Status == 502 || err.Diagnostic.Status == 503 || err.Diagnostic.Status == 504
	default:
		return false
	}
}
