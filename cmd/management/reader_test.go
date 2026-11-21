package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

type readerSecretFixture struct {
	value string
	err   error
	reads int
}

func (f *readerSecretFixture) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	f.reads++
	if aws.ToString(in.SecretId) != "reader-secret-arn" {
		return nil, errors.New("wrong secret")
	}
	if f.err != nil {
		return nil, f.err
	}
	return &secretsmanager.GetSecretValueOutput{SecretString: aws.String(f.value)}, nil
}

// readerDataAPI accepts the provisioning transaction and reports a verified,
// read-only role, recording what it was sent.
type readerDataAPI struct {
	calls    int
	sent     []string
	failWith error
}

func (a *readerDataAPI) BeginTransaction(_ context.Context, in *rdsdata.BeginTransactionInput, _ ...func(*rdsdata.Options)) (*rdsdata.BeginTransactionOutput, error) {
	a.calls++
	if aws.ToString(in.SecretArn) != "master-secret-arn" || aws.ToString(in.ResourceArn) != "cluster-arn" {
		return nil, errors.New("provisioning did not use the master secret by ARN")
	}
	if a.failWith != nil {
		return nil, a.failWith
	}
	return &rdsdata.BeginTransactionOutput{TransactionId: aws.String("tx")}, nil
}
func (a *readerDataAPI) ExecuteStatement(_ context.Context, in *rdsdata.ExecuteStatementInput, _ ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	a.calls++
	a.sent = append(a.sent, aws.ToString(in.Sql))
	for _, p := range in.Parameters {
		a.sent = append(a.sent, p.Value.(*types.FieldMemberStringValue).Value)
	}
	return &rdsdata.ExecuteStatementOutput{FormattedRecords: aws.String(`[{"login":true,"schema_usage":true}]`)}, nil
}
func (a *readerDataAPI) CommitTransaction(context.Context, *rdsdata.CommitTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.CommitTransactionOutput, error) {
	a.calls++
	return &rdsdata.CommitTransactionOutput{}, nil
}
func (a *readerDataAPI) RollbackTransaction(context.Context, *rdsdata.RollbackTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.RollbackTransactionOutput, error) {
	return &rdsdata.RollbackTransactionOutput{}, nil
}

const readerPassword = `generated'"\password$$-1234`

// invoke runs the deployed entrypoint shape, cfn.LambdaWrap, and returns the
// response CloudFormation receives at its pre-signed URL.
func invoke(t *testing.T, p readerProvisioning, request cfn.RequestType) (cfn.Response, string) {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "history-reader-provision"))
	defer slog.SetDefault(previous)
	var response cfn.Response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &response)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	event := cfn.Event{RequestType: request, RequestID: "request", ResponseURL: server.URL, LogicalResourceID: "HistoryReader", StackID: "stack", PhysicalResourceID: readerPhysicalID}
	if _, err := cfn.LambdaWrap(p.handle)(ctx, event); err != nil {
		t.Fatalf("response was not delivered: %v", err)
	}
	return response, logs.String()
}

func readerFixture(secret string) (readerProvisioning, *readerSecretFixture, *readerDataAPI) {
	secrets := &readerSecretFixture{value: secret}
	api := &readerDataAPI{}
	return readerProvisioning{Secrets: secrets, ReaderSecret: "reader-secret-arn", Provisioner: postgres.ReaderProvisioner{API: api, Cluster: "cluster-arn", MasterSecret: "master-secret-arn", Database: "mar", RetryDelay: time.Millisecond}}, secrets, api
}

func TestHistoryReaderCustomResourceProvisionsOnCreateAndUpdateAndRetainsOnDelete(t *testing.T) {
	secret, _ := json.Marshal(map[string]string{"username": postgres.HistoryReaderRole, "password": readerPassword})
	for _, request := range []cfn.RequestType{cfn.RequestCreate, cfn.RequestUpdate} {
		p, secrets, api := readerFixture(string(secret))
		response, logs := invoke(t, p, request)
		if response.Status != cfn.StatusSuccess || response.PhysicalResourceID != readerPhysicalID || secrets.reads != 1 || api.calls == 0 {
			t.Fatalf("%s: %+v reads=%d calls=%d", request, response, secrets.reads, api.calls)
		}
		for _, sent := range append(api.sent, logs, response.Reason) {
			if strings.Contains(sent, readerPassword) {
				t.Fatalf("%s: plaintext password left the provisioner", request)
			}
		}
	}
	// Delete neither reads the secret nor touches the database.
	p, secrets, api := readerFixture(string(secret))
	response, _ := invoke(t, p, cfn.RequestDelete)
	if response.Status != cfn.StatusSuccess || response.PhysicalResourceID != readerPhysicalID || secrets.reads != 0 || api.calls != 0 {
		t.Fatalf("delete was not a retaining no-op: %+v reads=%d calls=%d", response, secrets.reads, api.calls)
	}
}

func TestHistoryReaderCustomResourceFailsDeploymentWithSanitizedReasons(t *testing.T) {
	valid, _ := json.Marshal(map[string]string{"username": postgres.HistoryReaderRole, "password": readerPassword})
	for _, tc := range []struct {
		name, secret, reason string
		secretErr, dbErr     error
	}{
		{name: "secret unreadable", secretErr: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: readerPassword}, reason: "history reader secret could not be read (AccessDeniedException)"},
		{name: "secret not JSON", secret: readerPassword, reason: "history reader secret is not a JSON credential"},
		{name: "wrong user", secret: `{"username":"mar","password":"` + "x" + `"}`, reason: "history reader secret does not name the history reader role"},
		{name: "database rejects", secret: string(valid), dbErr: &types.BadRequestException{Message: aws.String("ERROR near '" + readerPassword + "'")}, reason: "history reader provisioning failed at begin_transaction (BadRequestException) after 1 attempt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, secrets, api := readerFixture(tc.secret)
			secrets.err, api.failWith = tc.secretErr, tc.dbErr
			response, logs := invoke(t, p, cfn.RequestUpdate)
			if response.Status != cfn.StatusFailed || response.Reason != tc.reason {
				t.Fatalf("failure response: %+v", response)
			}
			found := false
			for _, line := range logctxtest.Lines(t, []byte(logs)) {
				if line["msg"] != "history_reader_provision_failed" {
					continue
				}
				found = true
				if line["level"] != "ERROR" || line["detail"] != tc.reason || line["error_types"] == nil || line["reason"] != nil {
					t.Fatalf("reader failure lost its diagnosis: %v", line)
				}
				if tc.secretErr != nil && line["error_code"] != "AccessDeniedException" || tc.dbErr != nil && line["error_code"] != "BadRequestException" {
					t.Fatalf("reader failure lost its code: %v", line)
				}
			}
			if !found {
				t.Fatalf("missing reader provisioning record: %s", logs)
			}
			if strings.Contains(logs, readerPassword) || strings.Contains(response.Reason, readerPassword) {
				t.Fatal("secret material reached logs or the CloudFormation reason")
			}
		})
	}
}

func TestHistoryReaderCustomResourceAnswersBeforeTheLambdaDeadline(t *testing.T) {
	secret, _ := json.Marshal(map[string]string{"username": postgres.HistoryReaderRole, "password": readerPassword})
	p, _, api := readerFixture(string(secret))
	api.failWith = &types.DatabaseResumingException{}
	p.Provisioner.RetryDelay = 10 * time.Millisecond
	// The Lambda deadline is near: retries stop readerReserve before it, so
	// CloudFormation receives a failure rather than waiting for a timeout.
	ctx, cancel := context.WithTimeout(context.Background(), readerReserve+200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, err := p.handle(ctx, cfn.Event{RequestType: cfn.RequestCreate})
	if err == nil || !strings.Contains(err.Error(), "retry the deployment") || time.Since(started) > time.Second {
		t.Fatalf("paused database did not end inside the reserve: %v after %s", err, time.Since(started))
	}
}
