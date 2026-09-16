// Package webhook authenticates GitHub deliveries and starts the existing review workflow.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type Starter interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

type Handler struct {
	Store           artifacts.Store
	Settings        reviewsettings.Store
	Secret          func(context.Context) ([]byte, error)
	SFN             Starter
	Machine, Bucket string
	InstallationID  int64
}

func (h Handler) Handle(ctx context.Context, req events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	reply := func(code int, message string) (events.LambdaFunctionURLResponse, error) {
		return events.LambdaFunctionURLResponse{StatusCode: code, Body: message, Headers: map[string]string{"Content-Type": "text/plain", "Cache-Control": "no-store"}}, nil
	}
	if req.RequestContext.HTTP.Method != "POST" {
		return reply(405, "POST required")
	}
	if len(req.Body) > 2<<20 {
		return reply(413, "delivery too large")
	}
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		body, err = base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return reply(400, "invalid body encoding")
		}
	}
	headers := make(map[string]string, len(req.Headers))
	for key, value := range req.Headers {
		headers[strings.ToLower(key)] = value
	}
	secret, err := h.Secret(ctx)
	if err != nil || len(secret) == 0 {
		slog.ErrorContext(ctx, "GitHub webhook secret could not be loaded", "code", safeErrorCode(err))
		return reply(503, "webhook authentication unavailable; redeliver from GitHub after resolving configuration")
	}
	want := hmac.New(sha256.New, secret)
	_, _ = want.Write(body)
	for i := range secret {
		secret[i] = 0
	}
	signature := headers["x-hub-signature-256"]
	if !strings.HasPrefix(signature, "sha256=") {
		return reply(401, "invalid signature")
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil || !hmac.Equal(got, want.Sum(nil)) {
		return reply(401, "invalid signature")
	}
	if headers["x-github-event"] == "ping" {
		return reply(200, "pong")
	}
	if headers["x-github-event"] != "pull_request" {
		return reply(200, "event ignored")
	}
	var event struct {
		Action       string `json:"action"`
		Number       int    `json:"number"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
		PullRequest struct {
			State string `json:"state"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return reply(400, "invalid delivery")
	}
	if event.Installation.ID != h.InstallationID || h.InstallationID <= 0 {
		return reply(403, "installation not configured")
	}
	switch event.Action {
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		return reply(200, "action ignored")
	}
	if event.PullRequest.State == "closed" {
		return reply(200, "closed pull request ignored")
	}
	if event.PullRequest.State != "open" || event.Number <= 0 || event.Repository.ID <= 0 {
		return reply(400, "invalid pull request")
	}
	if _, _, err := prepare.ParseRepository(event.Repository.FullName); err != nil {
		return reply(400, "invalid repository")
	}
	delivery := headers["x-github-delivery"]
	if delivery == "" || len(delivery) > 128 {
		return reply(400, "delivery identity required")
	}
	if strings.TrimSpace(h.Machine) == "" || !artifacts.ValidBucket(h.Bucket) {
		slog.ErrorContext(ctx, "GitHub webhook is missing required workflow configuration")
		return reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	// Delivery identity pins the run prefix and Step Functions name so a
	// redelivery reuses the first stored input instead of leaking another.
	id := sha256.Sum256([]byte(delivery))
	runID := hex.EncodeToString(id[:])[:16]
	name := fmt.Sprintf("github-%x", id[:])
	start := func(raw []byte) (events.LambdaFunctionURLResponse, error) {
		_, err := h.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(h.Machine), Name: aws.String(name), Input: aws.String(string(raw))})
		var exists *types.ExecutionAlreadyExists
		if errors.As(err, &exists) {
			return reply(200, "delivery already accepted")
		}
		if err != nil {
			slog.ErrorContext(ctx, "GitHub-triggered workflow could not be started", "delivery", delivery, "code", safeErrorCode(err))
			return reply(503, "workflow could not be started; redeliver from GitHub")
		}
		slog.InfoContext(ctx, "GitHub-triggered review accepted", "delivery", delivery, "run_id", runID)
		return reply(202, "review trigger accepted")
	}
	probe := hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket}
	if raw, ok, err := hosted.ReuseStoredExecution(ctx, h.Store, probe); err != nil {
		slog.Error("review execution input failed", "run_id", runID, "delivery_id", delivery, "error", err)
		return reply(500, "review input could not be encoded")
	} else if ok {
		return start(raw)
	}
	var settings *reviewsettings.Snapshot
	if h.Settings != nil {
		document, loadErr := h.Settings.Load(ctx)
		if loadErr != nil {
			slog.ErrorContext(ctx, "review settings unavailable", "code", safeErrorCode(loadErr))
			return reply(503, "review settings unavailable; redeliver after resolving configuration")
		}
		resolved, resolveErr := document.Resolve(event.Repository.ID)
		if resolveErr != nil {
			slog.ErrorContext(ctx, "review settings invalid", "code", safeErrorCode(resolveErr))
			return reply(503, "review settings invalid; redeliver after resolving configuration")
		}
		if len(resolved.Settings.Enabled()) == 0 {
			return reply(200, "all reviewers disabled for repository")
		}
		settings = &resolved
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Automatic: true, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket, Settings: settings})
	if err != nil {
		return reply(500, "review input could not be created")
	}
	input.RunID = runID
	raw, err := hosted.EncodeExecution(ctx, input, h.Store)
	if err != nil {
		slog.Error("review execution input failed", "run_id", input.RunID, "delivery_id", delivery, "error", err)
		return reply(500, "review input could not be encoded")
	}
	return start(raw)
}

func safeErrorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return "unavailable"
}
