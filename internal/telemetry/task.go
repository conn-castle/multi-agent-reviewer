package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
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
	endpoint, err := taskMetadataEndpoint()
	if err != nil || endpoint == "" {
		return err
	}
	client := taskMetadataClient()
	defer client.CloseIdleConnections()
	return t.captureTaskTiming(ctx, client, endpoint)
}

// TaskARN reads the Fargate task identity from the same allowlisted metadata
// projection used by durable task timing. Local runs have no task identity.
func TaskARN(ctx context.Context) (string, error) {
	endpoint, err := taskMetadataEndpoint()
	if err != nil || endpoint == "" {
		return "", err
	}
	client := taskMetadataClient()
	defer client.CloseIdleConnections()
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return readTaskARN(readCtx, client, endpoint)
}

func readTaskARN(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	body, err := readTaskTiming(ctx, client, endpoint)
	if err != nil {
		return "", err
	}
	var timing taskTiming
	if err := json.Unmarshal(body, &timing); err != nil {
		return "", failure.Wrap("task timing metadata identity could not be decoded", err)
	}
	return timing.TaskARN, nil
}

func taskMetadataEndpoint() (string, error) {
	endpoint := os.Getenv("ECS_CONTAINER_METADATA_URI_V4")
	if endpoint == "" {
		return "", nil
	} // Local and Lambda execution have no ECS metadata.
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Host != "169.254.170.2" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", failure.New("task timing metadata endpoint is invalid")
	}
	return strings.TrimSuffix(endpoint, "/") + "/task", nil
}

func taskMetadataClient() *http.Client {
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	return client
}

func (t *Trace) captureTaskTiming(ctx context.Context, client *http.Client, endpoint string) error {
	// No upload can start inside the host's completion reserve, so the metadata
	// read must not spend that reserve either.
	readDeadline := time.Now().Add(3 * time.Second)
	host, bounded := ctx.Value(diagnosticDeadlineKey{}).(time.Time)
	if bounded {
		if !time.Now().Before(host) {
			return failure.Wrap("task timing metadata could not be retained: stage started inside the host completion reserve", errDiagnosticBudgetExhausted)
		}
		if host.Before(readDeadline) {
			readDeadline = host
		}
	}
	const reserveBegan = "task timing metadata could not be retained: host completion reserve began during startup"
	readCtx, stopRead := context.WithDeadline(ctx, readDeadline)
	body, err := readTaskTiming(readCtx, client, endpoint)
	stopRead()
	if err != nil {
		if bounded && ctx.Err() == nil && !time.Now().Before(host) && errors.Is(err, context.DeadlineExceeded) {
			// The reserve, not the metadata endpoint or the stage, ended the read.
			return failure.Wrap(reserveBegan, errDiagnosticBudgetExhausted)
		}
		// readTaskTiming authors the specific reason at its root.
		return err
	}
	if err := t.putTiming(ctx, t.prefix+"/task.json", body); err != nil {
		if errors.Is(err, errDiagnosticBudgetExhausted) {
			return failure.Wrap(reserveBegan, err)
		}
		return failure.Wrap("task timing metadata could not be retained", err)
	}
	return nil
}

// readTaskTiming returns MAR-authored failures that name which check failed;
// the metadata response body and transport text never reach the message.
func readTaskTiming(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, failure.Wrap("task timing metadata request could not be built", err)
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, failure.Wrap("task timing metadata request failed", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, failure.New(fmt.Sprintf("task timing metadata returned HTTP %d", response.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil {
		return nil, failure.Wrap("task timing metadata response could not be read", err)
	}
	if len(raw) > 1<<20 {
		return nil, failure.New("task timing metadata exceeds 1 MiB")
	}
	var timing taskTiming
	if err := json.Unmarshal(raw, &timing); err != nil {
		return nil, failure.Wrap("task timing metadata is not valid JSON", err)
	}
	if !strings.HasPrefix(timing.TaskARN, "arn:aws:ecs:") || !strings.Contains(timing.TaskARN, ":task/") {
		return nil, failure.New("task timing metadata does not identify an ECS task")
	}
	timing.Version = "task-timing.v1"
	body, err := json.Marshal(timing)
	if err != nil {
		return nil, failure.Wrap("task timing metadata could not be encoded", err)
	}
	return body, nil
}
