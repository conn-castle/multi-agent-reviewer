package githubcli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func requestTiming(ctx context.Context, operation, path string) func([]byte, error) {
	resource, _, _ := strings.Cut(path, "?")
	end := telemetry.StartRequest(ctx, telemetry.Event{Name: "github_query", Operation: operation, Resource: resource})
	return func(raw []byte, err error) {
		body, headers := responseBody(raw)
		e := telemetry.Event{ResponseBytes: int64(len(body))}
		if len(raw) > 0 {
			e.ResponseSHA256 = fmt.Sprintf("%x", sha256.Sum256(body))
		}
		if headers != nil {
			e.RequestID = clipToken(headers.Get("X-Github-Request-Id"), 128)
			e.HTTPStatus, _ = strconv.Atoi(headers.Get("X-Mar-HTTP-Status"))
		}
		end(e, err)
	}
}
