package authhandoff

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const maxValueBytes = 4096

var ErrInvalid = failure.New("authentication handoff is invalid")

type SSMClient interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(ctx context.Context, params *ssm.PutParameterInput, optFns ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	DeleteParameter(ctx context.Context, params *ssm.DeleteParameterInput, optFns ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

type Checkpoint struct {
	Type          string `json:"type"`
	URL           string `json:"url"`
	Code          string `json:"code,omitempty"`
	ResponseShape string `json:"response_shape"`
}

type Envelope struct {
	Kind       string      `json:"kind"`
	Provider   string      `json:"provider"`
	AttemptID  string      `json:"attempt_id"`
	HandoffID  string      `json:"handoff_id"`
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	Response   string      `json:"response,omitempty"`
	Result     string      `json:"result,omitempty"`
	Account    *Account    `json:"account,omitempty"`
}

// Account is non-secret identity information reported by the native sign-in
// credential. It describes that sign-in, not current subscription entitlement.
type Account struct {
	Email string `json:"email,omitempty"`
	ID    string `json:"id,omitempty"`
	Plan  string `json:"plan,omitempty"`
}

type Binding struct {
	Provider            string
	AttemptID           string
	HandoffID           string
	CheckpointParameter string
	ResponseParameter   string
	ResultParameter     string
}

type Handoff struct {
	client  SSMClient
	binding Binding
	started time.Time
}

func New(client SSMClient, binding Binding) (*Handoff, error) {
	if client == nil || binding.Provider == "" || binding.AttemptID == "" || binding.HandoffID == "" || binding.CheckpointParameter == "" {
		return nil, ErrInvalid
	}
	return &Handoff{client: client, binding: binding, started: time.Now()}, nil
}

// Progress records fixed lifecycle labels only, never native output, URLs,
// authorization codes, handoff IDs, credential contents, or error strings.
// attrs may add allowlisted values such as a native exit code or signal name.
// Absolute timestamps correlate browser submission with the separate task;
// elapsed time is relative to this process's handoff initialization.
func (h *Handoff) Progress(ctx context.Context, event string, attrs ...any) {
	base := []any{"provider", h.binding.Provider,
		"attempt_id", h.binding.AttemptID, "event", event,
		"time_unix_ms", time.Now().UnixMilli(), "elapsed_ms", time.Since(h.started).Milliseconds()}
	level := slog.LevelInfo
	switch event {
	case "native_started", "native_exited", "native_wait_timed_out_or_cancelled", "native_credentials_observed", "native_result_rejected", "native_success_observed", "native_code_prompt_observed", "native_success_heading_observed", "native_token_prefix_observed", "native_error_screen_observed":
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "provider_auth_progress", append(base, attrs...)...)
}

// PublishConnected follows native success and durable credential persistence.
// This receipt survives temporary approval cleanup.
func (h *Handoff) PublishConnected(ctx context.Context) error {
	return h.PublishConnectedAccount(ctx, nil)
}

func (h *Handoff) PublishConnectedAccount(ctx context.Context, account *Account) error {
	return h.publishResult(ctx, "connected", account)
}

func (h *Handoff) PublishDisconnected(ctx context.Context) error {
	return h.publishResult(ctx, "disconnected", nil)
}

func (h *Handoff) publishResult(ctx context.Context, result string, account *Account) error {
	if h.binding.ResultParameter == "" {
		return nil
	}
	if account != nil && !validAccount(*account) {
		return ErrInvalid
	}
	body, err := json.Marshal(Envelope{Kind: "result", Provider: h.binding.Provider, AttemptID: h.binding.AttemptID, HandoffID: h.binding.HandoffID, Result: result, Account: account})
	if err != nil || len(body) > maxValueBytes {
		return ErrInvalid
	}
	_, err = h.client.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(h.binding.ResultParameter), Value: aws.String(string(body)), Type: types.ParameterTypeSecureString, Overwrite: aws.Bool(false)})
	if err != nil {
		return ssmFailure(ctx, "saved connection could not be confirmed", "PutParameter", "result", err)
	}
	if result == "connected" {
		h.Progress(ctx, "connection_confirmed")
	} else {
		h.Progress(ctx, "connection_disconnected")
	}
	return nil
}

func (h *Handoff) Connected(ctx context.Context) (bool, error) {
	connected, _, err := h.Connection(ctx)
	return connected, err
}

func (h *Handoff) Connection(ctx context.Context) (bool, *Account, error) {
	result, account, err := h.ConnectionResult(ctx)
	return result == "connected", account, err
}

func (h *Handoff) ConnectionResult(ctx context.Context) (string, *Account, error) {
	if h.binding.ResultParameter == "" {
		return "", nil, nil
	}
	raw, found, err := h.get(ctx, h.binding.ResultParameter)
	if err != nil || !found {
		return "", nil, err
	}
	env, err := h.decodeEnvelope(raw, "result")
	if err != nil || (env.Result != "connected" && env.Result != "disconnected") || env.Checkpoint != nil || env.Response != "" || env.Account != nil && (env.Result != "connected" || !validAccount(*env.Account)) {
		return "", nil, ErrInvalid
	}
	return env.Result, env.Account, nil
}

func validAccount(a Account) bool {
	for _, value := range []string{a.Email, a.ID, a.Plan} {
		if len(value) > 254 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
			return false
		}
	}
	return a.Email != "" || a.ID != "" || a.Plan != ""
}

// ForgetResult retires a terminal attempt, never a running task's receipt.
func (h *Handoff) ForgetResult(ctx context.Context) error {
	if h.binding.ResultParameter == "" {
		return nil
	}
	return h.delete(ctx, h.binding.ResultParameter)
}

func (h *Handoff) Publish(ctx context.Context, checkpoint Checkpoint) error {
	if err := validateCheckpoint(checkpoint); err != nil {
		return err
	}
	body, err := json.Marshal(Envelope{
		Kind:       "checkpoint",
		Provider:   h.binding.Provider,
		AttemptID:  h.binding.AttemptID,
		HandoffID:  h.binding.HandoffID,
		Checkpoint: &checkpoint,
	})
	if err != nil || len(body) > maxValueBytes {
		return ErrInvalid
	}
	_, err = h.client.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(h.binding.CheckpointParameter),
		Type:      types.ParameterTypeSecureString,
		Value:     aws.String(string(body)),
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return ssmFailure(ctx, "authentication checkpoint could not be published", "PutParameter", "checkpoint", err)
	}
	h.Progress(ctx, "approval_ready")
	return nil
}

func (h *Handoff) TakeCheckpoint(ctx context.Context) (Checkpoint, bool, error) {
	checkpoint, found, err := h.PeekCheckpoint(ctx)
	if err != nil || !found {
		return checkpoint, found, err
	}
	if err := h.delete(ctx, h.binding.CheckpointParameter); err != nil {
		return Checkpoint{}, false, err
	}
	return checkpoint, true, nil
}

// PeekCheckpoint allows an authenticated UI to resume an approval without
// consuming the native task's checkpoint on the first page refresh.
func (h *Handoff) PeekCheckpoint(ctx context.Context) (Checkpoint, bool, error) {
	var zero Checkpoint
	value, found, err := h.get(ctx, h.binding.CheckpointParameter)
	if err != nil || !found {
		return zero, false, err
	}
	env, err := h.decodeEnvelope(value, "checkpoint")
	if err != nil || env.Checkpoint == nil {
		return zero, false, ErrInvalid
	}
	if err := validateCheckpoint(*env.Checkpoint); err != nil {
		return zero, false, err
	}
	return *env.Checkpoint, true, nil
}

func (h *Handoff) PutResponse(ctx context.Context, response string) error {
	if h.binding.ResponseParameter == "" || response == "" || len(response) > maxValueBytes {
		return ErrInvalid
	}
	body, err := json.Marshal(Envelope{
		Kind:      "response",
		Provider:  h.binding.Provider,
		AttemptID: h.binding.AttemptID,
		HandoffID: h.binding.HandoffID,
		Response:  response,
	})
	if err != nil || len(body) > maxValueBytes {
		return ErrInvalid
	}
	_, err = h.client.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(h.binding.ResponseParameter),
		Type:      types.ParameterTypeSecureString,
		Value:     aws.String(string(body)),
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return ssmFailure(ctx, "authentication response could not be stored", "PutParameter", "response", err)
	}
	h.Progress(ctx, "response_stored")
	return nil
}

func (h *Handoff) WaitResponse(ctx context.Context) (string, error) {
	if h.binding.ResponseParameter == "" {
		return "", ErrInvalid
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		value, found, err := h.get(ctx, h.binding.ResponseParameter)
		if err != nil {
			return "", err
		}
		if found {
			env, err := h.decodeEnvelope(value, "response")
			if err != nil || env.Response == "" {
				return "", ErrInvalid
			}
			if err := h.delete(ctx, h.binding.ResponseParameter); err != nil {
				return "", err
			}
			h.Progress(ctx, "response_received")
			return env.Response, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *Handoff) Cleanup(ctx context.Context) error {
	var first error
	if err := h.delete(ctx, h.binding.CheckpointParameter); err != nil && first == nil {
		first = err
	}
	if h.binding.ResponseParameter != "" {
		if err := h.delete(ctx, h.binding.ResponseParameter); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (h *Handoff) decodeEnvelope(raw, wantKind string) (Envelope, error) {
	var env Envelope
	if json.Unmarshal([]byte(raw), &env) != nil {
		return Envelope{}, ErrInvalid
	}
	if env.Kind != wantKind || env.Provider != h.binding.Provider || env.AttemptID != h.binding.AttemptID || env.HandoffID != h.binding.HandoffID {
		return Envelope{}, ErrInvalid
	}
	return env, nil
}

func (h *Handoff) get(ctx context.Context, name string) (string, bool, error) {
	out, err := h.client.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err != nil {
		var notFound *types.ParameterNotFound
		if errors.As(err, &notFound) {
			return "", false, nil
		}
		return "", false, ssmFailure(ctx, "authentication handoff could not be read", "GetParameter", h.role(name), err)
	}
	if out.Parameter == nil || out.Parameter.Value == nil {
		return "", false, nil
	}
	return aws.ToString(out.Parameter.Value), true, nil
}

func (h *Handoff) delete(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	_, err := h.client.DeleteParameter(ctx, &ssm.DeleteParameterInput{Name: aws.String(name)})
	if err == nil {
		return nil
	}
	var notFound *types.ParameterNotFound
	if errors.As(err, &notFound) {
		return nil
	}
	return ssmFailure(ctx, "authentication handoff could not be deleted", "DeleteParameter", h.role(name), err)
}

// role names a handoff parameter by its function. Parameter paths embed the
// attempt layout and never appear in failure text or logs.
func (h *Handoff) role(name string) string {
	switch name {
	case h.binding.CheckpointParameter:
		return "checkpoint"
	case h.binding.ResponseParameter:
		return "response"
	case h.binding.ResultParameter:
		return "result"
	default:
		return "parameter"
	}
}

// ssmFailure keeps a fixed MAR message as Error() and the allowlisted SSM
// metadata (error code, request ID, HTTP status, transport) in the chain, so
// callers can log a distinct cause without rendering SDK error text. A
// cancelled caller is not an SSM failure and returns the context error.
func ssmFailure(ctx context.Context, message, operation, role string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return failure.Wrap(message, ctxErr)
	}
	return failure.Wrap(message, artifacts.ServiceFailure(ctx, "SSM", operation, "auth-handoff-"+role, err))
}

func validateCheckpoint(checkpoint Checkpoint) error {
	if checkpoint.URL == "" || !strings.HasPrefix(checkpoint.URL, "https://") {
		return ErrInvalid
	}
	switch checkpoint.ResponseShape {
	case "browser-device-approval", "authorization-code":
	default:
		return ErrInvalid
	}
	if checkpoint.ResponseShape == "browser-device-approval" && checkpoint.Code == "" {
		return ErrInvalid
	}
	return nil
}
