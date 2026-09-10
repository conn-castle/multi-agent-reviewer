package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Fargate metadata is read by the trusted host, not supplied to native agents.
// Only timestamps and task identity survive this allowlist projection.
// https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate-response.html
type taskTiming struct {
	Version       string `json:"version"`
	TaskARN       string
	Family        string
	Revision      string
	PullStartedAt *time.Time
	PullStoppedAt *time.Time
	Containers    []struct {
		Image       string
		ImageID     string
		KnownStatus string
		ExitCode    *int
		CreatedAt   *time.Time
		StartedAt   *time.Time
		FinishedAt  *time.Time
	}
}

func (t *Trace) captureTask(ctx context.Context) error {
	endpoint := os.Getenv("ECS_CONTAINER_METADATA_URI_V4")
	if endpoint == "" {
		return nil
	} // Local and Lambda execution have no ECS metadata.
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Host != "169.254.170.2" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("task timing metadata endpoint is invalid")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	defer client.CloseIdleConnections()
	return t.captureTaskTiming(ctx, client, strings.TrimSuffix(endpoint, "/")+"/task")
}

func (t *Trace) captureTaskTiming(ctx context.Context, client *http.Client, endpoint string) error {
	readCtx, stopRead := context.WithTimeout(ctx, 3*time.Second)
	body, err := readTaskTiming(readCtx, client, endpoint)
	stopRead()
	if err != nil {
		return errors.New("task timing metadata could not be read")
	}
	// Local metadata and the remote S3 write have independent bounded budgets.
	// Credential discovery/TLS must not spend the metadata request's remainder.
	writeCtx, stopWrite := context.WithTimeout(ctx, 5*time.Second)
	defer stopWrite()
	size, sum := artifacts.HashBytes(body)
	if err := t.store.PutImmutable(writeCtx, t.bucket, t.prefix+"/task.json", bytes.NewReader(body), size, sum, "application/json"); err != nil {
		return errors.New("task timing metadata could not be retained")
	}
	return nil
}

func readTaskTiming(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("metadata status")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return nil, errors.New("metadata size")
	}
	var timing taskTiming
	if err := json.Unmarshal(raw, &timing); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(timing.TaskARN, "arn:aws:ecs:") || !strings.Contains(timing.TaskARN, ":task/") {
		return nil, errors.New("metadata task identity")
	}
	timing.Version = "task-timing.v1"
	return json.Marshal(timing)
}
