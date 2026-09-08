package authhandoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

const maxValueBytes = 4096

var ErrInvalid = errors.New("authentication handoff is invalid")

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
}

type Binding struct {
	Provider            string
	AttemptID           string
	HandoffID           string
	CheckpointParameter string
	ResponseParameter   string
}

type Handoff struct {
	client  SSMClient
	binding Binding
}

func New(client SSMClient, binding Binding) (*Handoff, error) {
	if client == nil || binding.Provider == "" || binding.AttemptID == "" || binding.HandoffID == "" || binding.CheckpointParameter == "" {
		return nil, ErrInvalid
	}
	return &Handoff{client: client, binding: binding}, nil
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
		return fmt.Errorf("authentication checkpoint could not be published: %w", err)
	}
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
		return fmt.Errorf("authentication response could not be stored: %w", err)
	}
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
		return "", false, fmt.Errorf("authentication handoff could not be read: %w", err)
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
	return fmt.Errorf("authentication handoff could not be deleted: %w", err)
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
