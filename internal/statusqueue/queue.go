// Package statusqueue owns ordered delivery, not review or Resume authority.
package statusqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

const (
	Version     = 1
	Group       = maintenance.StatusGroup
	GroupPrefix = maintenance.StatusGroupPrefix
	Prefix      = "status-queue/"
	MaxBytes    = 256 * 1024
	WorkBudget  = 70 * time.Second
)

// ValidGroup reports whether group is the legacy shared group or a valid
// scoped SQS FIFO MessageGroupId for statusqueue deliveries.
func ValidGroup(group string) bool {
	return maintenance.ValidStatusGroup(group)
}

// MessageGroupID scopes SQS FIFO ordering per run or execution when identifiers
// are present, falling back to Group otherwise. Every returned ID is <= 83
// characters and uses only SQS FIFO safe characters.
func MessageGroupID(e Envelope) string {
	if e.Event.CheckAction != nil && e.Event.CheckAction.RunID != "" {
		if artifacts.ValidID(e.Event.CheckAction.RunID) {
			return GroupPrefix + "run/" + e.Event.CheckAction.RunID
		}
		sum := sha256.Sum256([]byte("run\n" + e.Event.CheckAction.RunID))
		return GroupPrefix + "run/" + hex.EncodeToString(sum[:])
	}
	if e.Event.ExecutionARN != "" {
		sum := sha256.Sum256([]byte("exec\n" + e.Event.ExecutionARN))
		return GroupPrefix + "exec/" + hex.EncodeToString(sum[:])
	}
	return Group
}

// Envelope is private transport. Tokens and signed actions must never be logged
// or copied to receipts. RequestID is fresh per ingress attempt, stable on send retry.
type Envelope struct {
	Version   int                `json:"version"`
	Kind      string             `json:"kind"`
	RequestID string             `json:"request_id,omitempty"`
	EventID   string             `json:"event_id,omitempty"`
	TaskToken string             `json:"task_token,omitempty"`
	Deadline  string             `json:"deadline,omitempty"`
	Event     reviewstatus.Event `json:"event"`
}

type Sender interface {
	SendMessage(context.Context, *sqs.SendMessageInput, ...func(*sqs.Options)) (*sqs.SendMessageOutput, error)
}

func Nonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errors.New("status queue request identity unavailable")
	}
	return hex.EncodeToString(b[:]), nil
}

func Send(ctx context.Context, client Sender, url string, e Envelope) (string, error) {
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > MaxBytes || validate(e) != nil {
		return "", errors.New("status queue envelope invalid")
	}
	out, err := client.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(url), MessageGroupId: aws.String(MessageGroupID(e)), MessageBody: aws.String(string(raw))})
	if err != nil {
		return "", artifacts.ServiceFailure(ctx, "SQS", "SendMessage", "status-queue", err)
	}
	if out == nil || aws.ToString(out.MessageId) == "" {
		return "", errors.New("status queue enqueue acknowledgment missing")
	}
	return *out.MessageId, nil
}

type Store interface {
	artifacts.Store
	ExactObjectExists(context.Context, string, string) (bool, error)
}
type Callbacks interface {
	SendTaskHeartbeat(context.Context, *sfn.SendTaskHeartbeatInput, ...func(*sfn.Options)) (*sfn.SendTaskHeartbeatOutput, error)
	SendTaskSuccess(context.Context, *sfn.SendTaskSuccessInput, ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error)
	SendTaskFailure(context.Context, *sfn.SendTaskFailureInput, ...func(*sfn.Options)) (*sfn.SendTaskFailureOutput, error)
}

// Receipt contains only bounded projections, safe codes and digests. It is
// durable delivery evidence, never a new source of canonical review status.
type Receipt struct {
	Version     int                 `json:"version"`
	MessageID   string              `json:"message_id"`
	Digest      string              `json:"digest"`
	RequestID   string              `json:"request_id,omitempty"`
	CompletedAt string              `json:"completed_at"`
	Result      reviewstatus.Result `json:"result"`
	ErrorType   string              `json:"error_type,omitempty"`
	Cause       string              `json:"cause,omitempty"`
}

var noncePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
var codePattern = regexp.MustCompile(`^(ReportFailed\.[A-Za-z0-9._-]+|StageBudget\.[A-Za-z0-9._-]+|ExecutionDeadline\.[A-Za-z0-9._-]+)$`)
var errInvalidReceipt = errors.New("status queue receipt invalid; inspect private delivery evidence")

func validate(e Envelope) error {
	valid := false
	switch e.Kind {
	case "workflow":
		valid = e.RequestID == "" && e.TaskToken != "" && len(e.TaskToken) <= 4096 && e.Deadline != "" && e.Event.CheckAction == nil
	case "refresh":
		valid = e.RequestID == "" && e.EventID != "" && len(e.EventID) <= 256 && e.TaskToken == "" && e.Event.CheckAction == nil
	case "resume":
		valid = noncePattern.MatchString(e.RequestID) && e.TaskToken == "" && e.Event.CheckAction != nil
	}
	if e.Version != Version || !valid || e.Event.Normalization != nil || e.Event.Consolidation != nil || e.Event.Publish != nil {
		return errors.New("invalid status queue envelope")
	}
	if e.Kind != "resume" && e.Event.ExecutionARN == "" {
		return errors.New("status queue execution identity missing")
	}
	return nil
}

func ReceiptKey(queueARN, messageID, requestID string) string {
	id := queueARN + "\n" + messageID
	if requestID != "" {
		id = queueARN + "\nrequest\n" + requestID
	}
	sum := sha256.Sum256([]byte(id))
	return Prefix + hex.EncodeToString(sum[:]) + "/result.json"
}

// LoadReceipt proves absence using exact listing; access denial is never absence.
func LoadReceipt(ctx context.Context, store Store, bucket, key string) (*Receipt, error) {
	exists, err := store.ExactObjectExists(ctx, bucket, key)
	if err != nil || !exists {
		return nil, err
	}
	var buf bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &buf, MaxBytes); err != nil {
		return nil, err
	}
	var r Receipt
	if json.Unmarshal(buf.Bytes(), &r) != nil || r.Version != Version || r.MessageID == "" || !artifacts.ValidSHA256(r.Digest) || r.CompletedAt == "" || (r.ErrorType != "" && !codePattern.MatchString(r.ErrorType)) || len(r.Cause) > 256 {
		return nil, errInvalidReceipt
	}
	if _, err := time.Parse(time.RFC3339Nano, r.CompletedAt); err != nil {
		return nil, errInvalidReceipt
	}
	return &r, nil
}

func (r Receipt) Matches(messageID, digest, requestID string) bool {
	// A retried ingress request can receive a different SQS ID after dedup
	// expires. Its nonce and complete payload still identify the same work.
	return r.Digest == digest && r.RequestID == requestID && (requestID != "" || r.MessageID == messageID)
}

// Worker must run with batch size one per FIFO group (scoped per run/execution
// or the legacy shared group). Resolve runs Resume's existing durable
// controller before the report mutation claim.
type Worker struct {
	Store            Store
	Bucket, QueueARN string
	Callbacks        Callbacks
	Resolve          func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error)
	Report           func(context.Context, reviewstatus.Event) (reviewstatus.Result, error)
	Classify         func(error) string
}

type reportLogKey struct{}

// reportLog is scoped to one fresh report call.
type reportLog struct {
	messageID string
	classify  func(error) string
	errorType string
	logged    bool
}

func (r *reportLog) classifyError(err error) string {
	if r.classify != nil {
		if code := r.classify(err); codePattern.MatchString(code) {
			return code
		}
	}
	return "ReportFailed.unclassified"
}

// ReportFailureFields projects the same error the worker will put in the
// receipt, using the classifier of this delivery.
func ReportFailureFields(ctx context.Context, callbackErr error) (messageID, errorType string) {
	if r, _ := ctx.Value(reportLogKey{}).(*reportLog); r != nil && r.messageID != "" {
		r.errorType = r.classifyError(callbackErr)
		return r.messageID, r.errorType
	}
	return "", ""
}

// MarkReportFailureLogged records that the handler emitted its correlated Error.
func MarkReportFailureLogged(ctx context.Context) {
	if r, _ := ctx.Value(reportLogKey{}).(*reportLog); r != nil && r.errorType != "" {
		r.logged = true
	}
}

func (w Worker) Handle(ctx context.Context, raw json.RawMessage) (retErr error) {
	// Include probes and storage dependencies in the dequeue work budget;
	// persistence and callback use the remaining runtime headroom.
	work, cancel := context.WithTimeout(ctx, WorkBudget)
	defer cancel()
	messageID := ""
	defer func() {
		if retErr != nil {
			slog.ErrorContext(ctx, "status_queue_delivery_incomplete", "message_id", messageID, logctx.CauseOf(retErr).Attr())
			// The worker's fixed messages were returned as plain errors.
			// Preserve the Lambda runtime's error type for these failures.
			if authored, ok := retErr.(*failure.Error); ok {
				retErr = errors.New(authored.Error())
			}
		}
	}()
	var batch events.SQSEvent
	if json.Unmarshal(raw, &batch) != nil || len(batch.Records) != 1 {
		slog.ErrorContext(ctx, "status_queue_rejected", "reason", "expected_one_sqs_record")
		return nil
	}
	m := batch.Records[0]
	messageID = m.MessageId
	if m.EventSource != "aws:sqs" || m.EventSourceARN != w.QueueARN || !ValidGroup(m.Attributes["MessageGroupId"]) || m.MessageId == "" {
		slog.ErrorContext(ctx, "status_queue_rejected", "reason", "source_or_group_invalid")
		return nil
	}
	var e Envelope
	if len(m.Body) > MaxBytes || json.Unmarshal([]byte(m.Body), &e) != nil || validate(e) != nil {
		slog.ErrorContext(ctx, "status_queue_rejected", "reason", "envelope_invalid", "message_id", m.MessageId)
		// Decode only the private callback header when the full envelope is
		// rejected. A waiting workflow must receive a failure, not a silent
		// twenty-minute timeout. Never probe or callback a foreign source/group.
		var header struct {
			TaskToken string `json:"task_token"`
		}
		if len(m.Body) <= 1024*1024 && json.Unmarshal([]byte(m.Body), &header) == nil && header.TaskToken != "" && len(header.TaskToken) <= 4096 {
			return w.callback(ctx, Envelope{TaskToken: header.TaskToken}, Receipt{
				ErrorType: "ReportFailed.invalid_request",
				Cause:     "Queued report request is invalid; inspect status queue rejection logs.",
			})
		}
		return nil
	}
	ctx = logctx.ReviewExecution(logctx.With(ctx, "message_id", logctx.Token(m.MessageId)), e.Event.ExecutionARN)
	work = logctx.ReviewExecution(logctx.With(work, "message_id", logctx.Token(m.MessageId)), e.Event.ExecutionARN)
	ctx = maintenance.WithParent(ctx, e.Event.ExecutionARN)
	work = maintenance.WithParent(work, e.Event.ExecutionARN)
	// A probe has no configured heartbeat timer; it checks token liveness only.
	if e.TaskToken != "" {
		_, err := w.Callbacks.SendTaskHeartbeat(work, &sfn.SendTaskHeartbeatInput{TaskToken: aws.String(e.TaskToken)})
		if closed(err) {
			slog.InfoContext(ctx, "status_queue_callback_closed", "message_id", m.MessageId)
			return nil
		}
		if err != nil {
			return artifacts.ServiceFailure(ctx, "StepFunctions", "SendTaskHeartbeat", w.QueueARN, err)
		}
	}
	sum := sha256.Sum256([]byte(m.Body))
	digest := hex.EncodeToString(sum[:])
	key := ReceiptKey(w.QueueARN, m.MessageId, e.RequestID)
	r, err := LoadReceipt(work, w.Store, w.Bucket, key)
	if err != nil {
		if errors.Is(err, errInvalidReceipt) || errors.Is(err, artifacts.ErrSizeLimit) {
			return w.rejectEvidence(ctx, e, m.MessageId, "receipt_invalid")
		}
		return failure.Wrap("status queue receipt read failed", err)
	}
	if r != nil {
		if !r.Matches(m.MessageId, digest, e.RequestID) {
			return w.rejectEvidence(ctx, e, m.MessageId, "receipt_identity_mismatch")
		}
		slog.InfoContext(ctx, "work_skipped", "operation", "report", "reason", "status_receipt_already_committed")
		return w.callback(ctx, e, *r)
	}
	r = &Receipt{Version: Version, MessageID: m.MessageId, Digest: digest, RequestID: e.RequestID}
	var failureLogged bool
	event := e.Event
	// Queue wait does not consume work time. Only callback-bound workflow jobs
	// inherit the original hour; refresh/terminal messages reload ended executions.
	event.StageStartedAt = ""
	event.ExecutionDeadline = ""
	if e.TaskToken != "" {
		d, parse := time.Parse(time.RFC3339Nano, e.Deadline)
		if parse != nil {
			r.ErrorType = "StageBudget.invalid_request"
		} else if !time.Now().Before(d) {
			r.ErrorType = "ExecutionDeadline.timed_out"
		} else {
			event.ExecutionDeadline = e.Deadline
		}
	}
	claimKey := key[:len(key)-len("result.json")] + "claim.json"
	exists, err := w.Store.ExactObjectExists(work, w.Bucket, claimKey)
	if err != nil {
		return failure.Wrap("status queue claim read failed", err)
	}
	if exists {
		var existing bytes.Buffer
		if _, _, err := w.Store.GetExact(work, w.Bucket, claimKey, &existing, 1024); err != nil {
			if errors.Is(err, artifacts.ErrSizeLimit) {
				return w.rejectEvidence(ctx, e, m.MessageId, "claim_invalid")
			}
			return failure.Wrap("status queue claim evidence unreadable", err)
		}
		var claim struct {
			Version           int `json:"version"`
			MessageID, Digest string
		}
		if json.Unmarshal(existing.Bytes(), &claim) != nil || claim.Version != Version || claim.MessageID == "" {
			return w.rejectEvidence(ctx, e, m.MessageId, "claim_invalid")
		}
		if (e.RequestID == "" && claim.MessageID != m.MessageId) || claim.Digest != digest {
			return w.rejectEvidence(ctx, e, m.MessageId, "claim_identity_mismatch")
		}
		if r.ErrorType == "" {
			r.ErrorType = "ReportFailed.unknown"
		}
	} else if r.ErrorType == "" {
		if w.Resolve != nil && event.CheckAction != nil {
			var skip bool
			event, skip, err = w.Resolve(work, event)
			// Recovery owns replay and lost-launch reconciliation. No mutation claim
			// may turn a pre-root click or recoverable launch into a spent action.
			if err != nil {
				// Resume has its own durable reentry authority. Retrying its
				// application here would hold every status update behind the
				// same FIFO message for nine minutes per attempt. Acknowledge
				// without a delivery claim; an explicit click/redelivery can
				// reenter the controller using its unchanged business identity.
				slog.ErrorContext(ctx, "status_queue_resume_failed", "message_id", m.MessageId,
					"classification", reviewer.Classify(err), "action", "retry_resume")
				return nil
			}
			if skip {
				return nil
			}
		}
		claim, _ := json.Marshal(struct {
			Version           int `json:"version"`
			MessageID, Digest string
		}{Version, m.MessageId, digest})
		size, hash := artifacts.HashBytes(claim)
		err = w.Store.PutImmutable(work, w.Bucket, claimKey, bytes.NewReader(claim), size, hash, "application/json")
		if err != nil {
			// Never recover ownership with PutVerified. Even our own bytes after an
			// ambiguous response cannot prove this invocation is entitled to execute.
			exists, readErr := w.Store.ExactObjectExists(work, w.Bucket, claimKey)
			if readErr != nil || !exists {
				return failure.Wrap("status queue claim acquisition unconfirmed; no report started", errors.Join(err, readErr))
			}
			r.ErrorType = "ReportFailed.unknown"
		} else {
			reportLog := &reportLog{messageID: logctx.Token(m.MessageId), classify: w.Classify}
			r.Result, err = w.Report(context.WithValue(work, reportLogKey{}, reportLog), event)
			if err != nil {
				failureLogged = reportLog.logged
				if failureLogged {
					r.ErrorType = reportLog.errorType
				} else {
					r.ErrorType = reportLog.classifyError(err)
				}
			}
		}
	}
	return w.complete(ctx, e, *r, key, failureLogged)
}

// Fail any waiting callback and acknowledge poison evidence to unblock the FIFO
// group, preserving immutable evidence without replaying an uncertain report.
func (w Worker) rejectEvidence(ctx context.Context, e Envelope, messageID, reason string) error {
	slog.ErrorContext(ctx, "status_queue_evidence_invalid", "message_id", messageID, "reason", reason, "action", "reconcile_private_evidence")
	return w.callback(ctx, e, Receipt{ErrorType: "ReportFailed.invalid_evidence", Cause: "Stored delivery evidence is invalid; reconcile private queue evidence before explicit repair."})
}

func (w Worker) complete(ctx context.Context, e Envelope, r Receipt, key string, failureLogged bool) error {
	if r.ErrorType != "" {
		r.Cause = "Ordered reporting failed; inspect reporter logs and private queue delivery evidence."
		if !failureLogged {
			slog.ErrorContext(ctx, "status_queue_report_failed", "message_id", r.MessageID, "error_type", r.ErrorType)
		}
	}
	r.CompletedAt = time.Now().UTC().Format(time.RFC3339Nano)
	rawReceipt, err := json.Marshal(r)
	if err != nil || len(rawReceipt) > MaxBytes {
		return failure.Wrap("status queue result exceeds receipt bound", err)
	}
	size, hash := artifacts.HashBytes(rawReceipt)
	if err := artifacts.PutVerified(ctx, w.Store, w.Bucket, key, bytes.NewReader(rawReceipt), size, hash, "application/json"); err != nil {
		return failure.Wrap("status queue result persistence failed; report will not be replayed", err)
	}
	return w.callback(ctx, e, r)
}

func closed(err error) bool {
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "TaskTimedOut", "TaskDoesNotExist", "InvalidToken":
			return true
		}
	}
	return false
}

func (w Worker) callback(ctx context.Context, e Envelope, r Receipt) error {
	if e.TaskToken == "" {
		return nil
	}
	var err error
	operation := "SendTaskSuccess"
	if r.ErrorType != "" {
		operation = "SendTaskFailure"
		_, err = w.Callbacks.SendTaskFailure(ctx, &sfn.SendTaskFailureInput{TaskToken: aws.String(e.TaskToken), Error: aws.String(r.ErrorType), Cause: aws.String(r.Cause)})
	} else {
		raw, marshal := json.Marshal(r.Result)
		if marshal != nil {
			return failure.Wrap("status queue callback encoding failed", marshal)
		}
		_, err = w.Callbacks.SendTaskSuccess(ctx, &sfn.SendTaskSuccessInput{TaskToken: aws.String(e.TaskToken), Output: aws.String(string(raw))})
	}
	if err != nil && !closed(err) {
		return artifacts.ServiceFailure(ctx, "StepFunctions", operation, w.QueueARN, err)
	}
	return nil
}
