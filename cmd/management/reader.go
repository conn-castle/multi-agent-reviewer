package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

// readerPhysicalID stays constant so an update never makes CloudFormation
// delete a "previous" reader.
const readerPhysicalID = "mar-history-reader"

// readerReserve leaves time to roll back and answer CloudFormation before the
// Lambda deadline; an unanswered custom resource would hang the deployment.
const readerReserve = 30 * time.Second

type readerSecretAPI interface {
	GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

type readerProvisioning struct {
	Secrets      readerSecretAPI
	ReaderSecret string
	Provisioner  postgres.ReaderProvisioner
}

// handle is the CloudFormation custom resource. Create and Update converge the
// reader before the management service uses it. Delete changes nothing: the
// history database, its data and the retained reader secret outlive the stack.
// Returned errors are MAR-authored; CloudFormation shows them as the reason.
func (p readerProvisioning) handle(ctx context.Context, event cfn.Event) (string, map[string]any, error) {
	slog.InfoContext(ctx, "history_reader_request", "request_type", string(event.RequestType))
	if event.RequestType == cfn.RequestDelete {
		return readerPhysicalID, nil, nil
	}
	if event.RequestType != cfn.RequestCreate && event.RequestType != cfn.RequestUpdate {
		return readerPhysicalID, nil, errors.New("history reader provisioning received an unsupported request type")
	}
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-readerReserve))
		defer cancel()
	}
	logctx.Phase(ctx, "load_reader_secret")
	password, err := p.readerPassword(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "history_reader_provision_failed", logctx.CauseOf(err).Attr())
		return readerPhysicalID, nil, err
	}
	logctx.Phase(ctx, "provision_history_reader")
	if err := p.Provisioner.Provision(ctx, password); err != nil {
		slog.ErrorContext(ctx, "history_reader_provision_failed", logctx.CauseOf(err).Attr())
		return readerPhysicalID, nil, err
	}
	return readerPhysicalID, nil, nil
}

func (p readerProvisioning) readerPassword(ctx context.Context) (string, error) {
	if p.Secrets == nil || p.ReaderSecret == "" {
		return "", failure.New("history reader provisioning is not configured")
	}
	out, err := p.Secrets.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(p.ReaderSecret)})
	if err != nil {
		message := "history reader secret could not be read"
		var api smithy.APIError
		if errors.As(err, &api) {
			if code := logctx.Token(api.ErrorCode()); code != "" {
				message += " (" + code + ")"
			}
		}
		return "", failure.Wrap(message, err)
	}
	var secret struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if out == nil || out.SecretString == nil || json.Unmarshal([]byte(*out.SecretString), &secret) != nil {
		return "", failure.New("history reader secret is not a JSON credential")
	}
	if secret.Username != postgres.HistoryReaderRole || secret.Password == "" {
		return "", failure.New("history reader secret does not name the history reader role")
	}
	return secret.Password, nil
}
