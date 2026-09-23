package githubcli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func requestTiming(ctx context.Context, operation, path string) func(response, error) {
	resource, _, _ := strings.Cut(path, "?")
	end := telemetry.StartRequest(ctx, telemetry.Event{Name: "github_query", Operation: operation, Resource: resource})
	return func(resp response, err error) {
		e := telemetry.Event{ResponseBytes: int64(len(resp.body))}
		if len(resp.raw) > 0 {
			e.ResponseSHA256 = fmt.Sprintf("%x", sha256.Sum256(resp.body))
		}
		if resp.headers != nil {
			e.RequestID = clipToken(resp.headers.Get("X-Github-Request-Id"), 128)
			e.HTTPStatus = resp.includedStatus()
		}
		end(e, err)
	}
}
