package recorder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

const (
	maxEventBytes = 256 << 10
	workTime      = 105 * time.Second
	workReserve   = 15 * time.Second
	stopIOTime    = 5 * time.Second
)

var eventID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var clusterARN = regexp.MustCompile(`^(arn:[a-z0-9-]+):ecs:([a-z0-9-]+):([0-9]{12}):cluster/[A-Za-z0-9_-]+$`)
var familyName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

type recorder struct {
	bucket, queue, cluster, account, region string
	families                                map[string]uint8
	machines                                map[string]uint8
	store                                   *artifacts.S3
	gate                                    maintenance.Store
	states                                  *sfn.Client
}

// New creates the production queue handler and binds its exact AWS namespaces.
func New(cfg aws.Config, env func(string) string) (lambda.Handler, error) {
	var namespace struct {
		Machines []string         `json:"machines"`
		Families map[string]uint8 `json:"families"`
	}
	cluster, bucket, queue := env("MAR_CLUSTER_ARN"), env("MAR_BUCKET"), env("MAR_RECORDER_QUEUE_ARN")
	parts := clusterARN.FindStringSubmatch(cluster)
	if len(parts) == 0 || !artifacts.ValidBucket(bucket) ||
		!strings.HasPrefix(queue, parts[1]+":sqs:"+parts[2]+":"+parts[3]+":") ||
		json.Unmarshal([]byte(env("MAR_RECORDER_NAMESPACE")), &namespace) != nil ||
		len(namespace.Machines) < 2 || len(namespace.Machines) > 3 || len(namespace.Families) == 0 {
		return nil, errors.New("recorder configuration is invalid")
	}
	r := &recorder{bucket: bucket, queue: queue, cluster: cluster, account: parts[3], region: parts[2],
		machines: make(map[string]uint8), families: make(map[string]uint8)}
	for i, machine := range namespace.Machines {
		example := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":validation"
		if exact, ok := executionMachine(example); !ok || exact != machine ||
			!strings.HasPrefix(machine, parts[1]+":states:"+parts[2]+":"+parts[3]+":stateMachine:") ||
			r.machines[machine] != 0 {
			return nil, errors.New("recorder state machine configuration is invalid")
		}
		r.machines[machine] = 1 << i
	}
	for family, allowed := range namespace.Families {
		if !familyName.MatchString(family) || allowed == 0 || allowed >= 1<<len(namespace.Machines) {
			return nil, errors.New("recorder task family configuration is invalid")
		}
		r.families[parts[1]+":ecs:"+parts[2]+":"+parts[3]+":task-definition/"+family] = allowed
	}

	cfg.Retryer = func() aws.Retryer {
		return retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 2 })
	}
	table := env("MAR_LIFECYCLE_TABLE")
	r.gate = maintenance.Store{API: dynamodb.NewFromConfig(cfg), Table: table}
	r.states = sfn.NewFromConfig(cfg)
	r.store = &artifacts.S3{Client: s3.NewFromConfig(maintenance.Configure(cfg, table))}
	return logctx.Lambda(maintenance.WrapWithWriterDeadline(r.handle, cfg, table)), nil
}

type event struct {
	ID      string          `json:"id"`
	Source  string          `json:"source"`
	Type    string          `json:"detail-type"`
	Account string          `json:"account"`
	Region  string          `json:"region"`
	Detail  json.RawMessage `json:"detail"`
}

type item struct {
	job, eventID, task, run, execution string
	generation                         int64
}

type outcome struct {
	operation string
	err       error
	retry     bool
}

func refused(operation, detail string) outcome {
	return outcome{operation: operation, err: failure.New(detail)}
}

func retryFailure(operation string, err error) outcome {
	return outcome{operation: operation, err: err, retry: true}
}

func (r *recorder) handle(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
	deadline := time.Now().Add(workTime)
	if end, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, end.Add(-workReserve))
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	reply := events.SQSEventResponse{BatchItemFailures: []events.SQSBatchItemFailure{}}
	for _, message := range batch.Records {
		identity, result := r.record(ctx, message)
		if result.err != nil {
			receiveCount, _ := strconv.Atoi(message.Attributes["ApproximateReceiveCount"])
			attrs := []slog.Attr{
				slog.String("job", identity.job), slog.String("event_id", identity.eventID),
				slog.String("operation", result.operation), slog.Int("receive_count", receiveCount),
			}
			if identity.task != "" {
				attrs = append(attrs, slog.String(logctx.TaskARN, logctx.ECSTaskARN(identity.task)))
			}
			if identity.run != "" {
				attrs = append(attrs, slog.String("run_id", identity.run), slog.Int64("generation", identity.generation))
			} else if identity.execution != "" {
				attrs = append(attrs, slog.String("execution_arn", identity.execution))
			}
			cause := logctx.CauseOf(result.err)
			// CauseOf screens the dependency attributes. Bound additional fields
			// from a chain of wrapped errors before logging them.
			cause.ErrorTypes = nil
			if len(cause.ErrorCode) > 64 {
				cause.ErrorCode = ""
			}
			if len(cause.ServiceRequestID) > 64 {
				cause.ServiceRequestID = ""
			}
			attrs = append(attrs, cause.Attr())
			slog.LogAttrs(ctx, slog.LevelError, "review_recorder_failed", attrs...)
		}
		if result.retry {
			reply.BatchItemFailures = append(reply.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: message.MessageId})
		}
	}
	return reply, nil
}

func (r *recorder) record(ctx context.Context, message events.SQSMessage) (item, outcome) {
	id := item{job: "event"}
	if message.EventSource != "aws:sqs" || message.EventSourceARN != r.queue {
		return id, refused("validate_event", "unexpected queue source")
	}
	if len(message.Body) > maxEventBytes {
		return id, refused("validate_event", "event size limit exceeded")
	}
	var e event
	if json.Unmarshal([]byte(message.Body), &e) != nil || !eventID.MatchString(e.ID) ||
		e.Account != r.account || e.Region != r.region {
		return id, refused("validate_event", "event identity is invalid")
	}
	id.eventID = e.ID
	switch {
	case e.Source == "aws.ecs" && e.Type == "ECS Task State Change":
		id.job = "ecs_stop"
		stop, ok := r.reviewTaskStop(e.Detail)
		if !ok {
			return id, refused("validate_event", "ECS stop identity or stop time is invalid")
		}
		id.task = stop.Task
		gate, cancel := context.WithTimeout(ctx, stopIOTime)
		defer cancel()
		if result := r.preflight(gate); result != (outcome{}) {
			return id, result
		}
		cancel()
		report := stopReport(e.Detail, stop)
		return id, r.save(ctx, ReportKey(report.Task), maxStopReportBytes, report, func(body []byte) bool {
			first, err := DecodeStopReport(body, report.Cluster, report.Task, report.Group)
			return err == nil && first.Definition == report.Definition && first.StoppedAt.Equal(report.StoppedAt)
		})
	case e.Source == "aws.states" && e.Type == "Step Functions Execution Status Change":
		id.job = "execution_end"
		return r.executionEnd(ctx, id, e.Detail)
	default:
		return id, refused("validate_event", "event source or type is invalid")
	}
}

func (r *recorder) preflight(ctx context.Context) outcome {
	if r.gate.Table == "" {
		return outcome{}
	}
	open, err := r.gate.Open(ctx, "writers_open")
	if err != nil {
		return readFailure("read_writer_gate", err)
	}
	if !open {
		return outcome{retry: true}
	}
	return outcome{}
}

func (r *recorder) save(ctx context.Context, key string, limit int64, record any, same func([]byte) bool) outcome {
	body, err := json.Marshal(record)
	if err != nil || int64(len(body)) > limit {
		return refused("encode_record", "record encoding failed or exceeded the size limit")
	}
	if !same(body) {
		return refused("encode_record", "record facts failed validation")
	}
	size, sum := artifacts.HashBytes(body)
	// The I/O bound starts after encoding, validation and hashing, so a large
	// record's CPU time cannot spend the store calls' time.
	ctx, cancel := context.WithTimeout(ctx, stopIOTime)
	defer cancel()
	ctx = artifacts.WithExpectedFailureLevel(ctx, slog.LevelDebug)
	put := func() error {
		return r.store.PutImmutable(ctx, r.bucket, key, bytes.NewReader(body), size, sum, "application/json")
	}
	err = put()
	if errors.Is(err, artifacts.ErrConditionalConflict) {
		err = put()
	}
	switch {
	case err == nil:
		return outcome{}
	case errors.Is(err, maintenance.ErrPaused):
		return outcome{retry: true}
	case !errors.Is(err, artifacts.ErrAlreadyExists):
		return retryFailure("put_record", err)
	}
	first, err := r.readExact(ctx, key, limit)
	if err != nil && !errors.Is(err, artifacts.ErrSizeLimit) {
		return readFailure("read_record", err)
	}
	if err != nil || !same(first) {
		return refused("compare_record", "stored record is invalid or represents a different identity")
	}
	return outcome{}
}

// readExact makes one bounded GET for the key that lost its conditional PUT.
// The queue owns retry and the handler owns logging this read's outcome.
func (r *recorder) readExact(ctx context.Context, key string, limit int64) ([]byte, error) {
	obj, err := r.store.Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(key),
	}, func(options *s3.Options) {
		options.Retryer = aws.NopRetryer{}
	})
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	body, err := io.ReadAll(io.LimitReader(obj.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, artifacts.ErrSizeLimit
	}
	return body, nil
}

func readFailure(operation string, err error) outcome {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return outcome{retry: true}
	}
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		switch response.HTTPStatusCode() {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return outcome{retry: true}
		}
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		code := api.ErrorCode()
		_, throttled := retry.DefaultThrottleErrorCodes[code]
		if throttled || code == "KmsThrottlingException" || code == "RequestTimeout" || code == "RequestTimeoutException" {
			return outcome{retry: true}
		}
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return outcome{retry: true}
	}
	return retryFailure(operation, err)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
