package githubcli

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

// Only REST reads are replayed. Writes may have succeeded before their response
// was lost, so their callers must reconcile instead of using this retry loop.
func (c Client) read(ctx context.Context, operation, path string, args []string) (response, error) {
	var resp response
	err := retry.Do(ctx, "github_read", func() error {
		finish := requestTiming(ctx, operation, path)
		out, err := c.invoke(ctx, args, nil)
		resp = parseResponse(out)
		if err != nil {
			err = requestFailure(operation, path, err, resp)
		} else if !json.Valid(resp.body) {
			err = invalidResponse(ctx, operation, path, resp, "GitHub response was not valid JSON")
		}
		finish(resp, err)
		return err
	}, transientRequestFailure)
	return resp, err
}

func transientRequestFailure(err error) bool {
	var request *RequestError
	return errors.As(err, &request) && transientReadFailure(request)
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
