package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const (
	historyTime     = 95 * time.Second
	historyPageSize = 50
	historyPageCap  = 32 << 20
	historyByteCap  = 512 << 20
	historyReadsCap = 1024
)

var (
	errHistoryCap           = errors.New("execution history limit exceeded")
	errHistoryContradiction = errors.New("execution history is inconsistent")
)

func executionMachine(execution string) (string, bool) {
	parts := executionEndARN.FindStringSubmatch(execution)
	if len(parts) == 0 {
		return "", false
	}
	return parts[1] + ":stateMachine:" + parts[2], true
}

type terminal struct {
	Execution  string `json:"executionArn"`
	Machine    string `json:"stateMachineArn"`
	Status     string `json:"status"`
	StopMillis int64  `json:"stopDate"`
}

func (r *recorder) executionEnd(ctx context.Context, id item, detail json.RawMessage) (item, outcome) {
	var e terminal
	if json.Unmarshal(detail, &e) != nil {
		return id, refused("validate_event", "execution terminal event is invalid")
	}
	if machine, ok := executionMachine(e.Execution); !ok || machine != e.Machine ||
		r.machines[e.Machine] == 0 || !ExecutionEndStatus(e.Status) || e.StopMillis <= 0 {
		return id, refused("validate_event", "execution terminal identity is invalid")
	}
	_, name, _ := cutLast(e.Execution, ':')
	if logctx.Token(name) != "" {
		id.execution = e.Execution
	}
	logctx.Phase(logctx.ReviewExecution(ctx, e.Execution), "collect_execution_end_evidence")
	deadline := time.Now().Add(historyTime)
	if end, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, end.Add(-stopIOTime))
	}
	reads, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if result := r.preflight(reads); result != (outcome{}) {
		return id, result
	}
	ex, result := r.describe(reads, e)
	if ex == nil {
		return id, result
	}
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(ex.Input)))
	if err != nil || req.Bucket != r.bucket {
		return id, refused("validate_execution_input", "execution input or artifacts bucket is invalid")
	}
	id.run = req.RunID
	if req.Recovery != nil {
		id.generation = req.Recovery.Generation
		if id.generation < 1 || name != "resume-"+req.RunID+"-"+strconv.FormatInt(id.generation, 10) {
			return id, refused("validate_execution_input", "Resume generation does not match the execution name")
		}
	} else if name != req.RunID && !legacyExecutionName(name, req.RunID) {
		return id, refused("validate_execution_input", "run does not match the execution name")
	}
	history, err := r.getHistory(reads, e, req.Providers)
	switch {
	case errors.Is(err, errHistoryCap):
		return id, refused("read_history", "execution history limit exceeded")
	case errors.Is(err, errHistoryContradiction):
		return id, refused("validate_history", "history contains an invalid previous event ID")
	case errors.Is(err, errHistoryIncomplete):
		return id, retryFailure("read_history", failure.Wrap("execution history incomplete", err))
	case err != nil:
		return id, readFailure("read_history", err)
	}
	record, err := DeriveExecutionEnd(ex, history)
	switch {
	case errors.Is(err, errTerminalPending):
		// History can lag the event. The queue's receive limit bounds the wait.
		return id, wait("derive_execution_end", nil)
	case errors.Is(err, errTerminalContradiction):
		return id, refused("validate_history", "history ended at or after the stop time without the event's terminal event")
	case errors.Is(err, errHistoryContradiction):
		return id, refused("validate_history", "history has a terminal event out of order")
	case err != nil:
		return id, refused("derive_execution_end", "execution end derivation failed")
	}
	if reads.Err() != nil {
		return id, readFailure("derive_execution_end", reads.Err())
	}
	redrive := *record.RedriveCount
	var malformedDescription bool
	if id.generation == 0 {
		description, first, malformed := history.reviewDescription(r.machines[e.Machine], id.run, redrive)
		malformedDescription = malformed
		if description != nil {
			earlier, result := r.earlierDescriptionCut(reads, id.run, e.Execution, first, redrive, description)
			if result != (outcome{}) {
				return id, result
			}
			if !earlier {
				record.Description, err = json.Marshal(description)
				if err != nil {
					return id, refused("encode_review_description", "Prepare review description could not be encoded")
				}
			}
		}
	}
	cancel()
	key := ExecutionEndKey(id.run, id.generation, redrive)
	saved := r.save(ctx, key, MaxExecutionEndBytes, record, func(body []byte) bool {
		first, err := DecodeExecutionEnd(body, id.run, id.generation, redrive)
		if err != nil || first.ExecutionARN != e.Execution || first.Status != e.Status ||
			first.StoppedAt == nil || first.StoppedAt.UnixMilli() != e.StopMillis {
			return false
		}
		if len(record.Description) != 0 && len(first.Description) == 0 {
			slog.WarnContext(ctx, "review_description_absent_from_committed_end", "run_id", id.run, "key", key)
		}
		return true
	})
	if saved != (outcome{}) {
		return id, saved
	}
	if malformedDescription {
		return id, refused("validate_review_description", "Prepare result contains an invalid review description")
	}
	return id, outcome{}
}

// Older webhooks name the execution github-<delivery hash> and use its
// first 16 hex digits as the run ID.
func legacyExecutionName(name, run string) bool {
	hash, ok := strings.CutPrefix(name, "github-")
	return ok && len(hash) == 64 && strings.HasPrefix(hash, run) && artifacts.ValidSHA256(hash)
}

// describe confirms the execution exists and supplies the facts a redrive
// does not change. Its status, stop time and redrive fields describe only the
// latest attempt, so they decide nothing about the event.
func (r *recorder) describe(ctx context.Context, e terminal) (*sfn.DescribeExecutionOutput, outcome) {
	ex, err := r.states.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(e.Execution)})
	var absent *types.ExecutionDoesNotExist
	switch {
	case errors.As(err, &absent):
		return nil, wait("describe_execution", err)
	case err != nil:
		return nil, readFailure("describe_execution", err)
	case aws.ToString(ex.ExecutionArn) != e.Execution || aws.ToString(ex.StateMachineArn) != e.Machine:
		return nil, refused("describe_execution", "description identifies a different execution or state machine")
	}
	return ex, outcome{}
}

// getHistory reads the execution's history up to the event's own terminal
// event, or to its end when that event is not there yet.
func (r *recorder) getHistory(ctx context.Context, e terminal, providers []cloudstage.ProviderWork) (*ExecutionHistory, error) {
	history := NewExecutionHistory(r.cluster, types.ExecutionStatus(e.Status), e.StopMillis)
	history.providers = providers
	httpClient := &historyHTTP{client: r.states.Options().HTTPClient}
	input := &sfn.GetExecutionHistoryInput{
		ExecutionArn: aws.String(e.Execution), IncludeExecutionData: aws.Bool(true),
		ReverseOrder: false, MaxResults: historyPageSize,
	}
	seen := map[string]bool{}
	for {
		page, err := r.states.GetExecutionHistory(ctx, input, func(o *sfn.Options) { o.HTTPClient = httpClient })
		if err != nil {
			return nil, err
		}
		if err := history.Add(page); err != nil {
			return nil, err
		}
		if history.ended {
			if len(history.events) == 0 {
				return nil, errHistoryIncomplete
			}
			return history, nil
		}
		token := aws.ToString(page.NextToken)
		if seen[token] {
			return nil, errHistoryIncomplete
		}
		seen[token] = true
		input.NextToken = page.NextToken
	}
}

// historyHTTP meters raw response bytes and actual SDK HTTP attempts. Each
// page is decoded and projected before the next response is requested.
type historyHTTP struct {
	client    sfn.HTTPClient
	attempts  int
	bytesRead int64
	capped    bool
}

func (h *historyHTTP) Do(req *http.Request) (*http.Response, error) {
	if h.capped || h.attempts >= historyReadsCap || h.bytesRead >= historyByteCap {
		return nil, errHistoryCap
	}
	h.attempts++
	resp, err := h.client.Do(req)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	remaining := min(int64(historyPageCap), historyByteCap-h.bytesRead)
	if resp.ContentLength > remaining {
		h.capped = true
		_ = resp.Body.Close()
		return nil, errHistoryCap
	}
	resp.Body = &historyBody{ReadCloser: resp.Body, remaining: remaining, total: &h.bytesRead, capped: &h.capped}
	return resp, nil
}

type historyBody struct {
	io.ReadCloser
	remaining int64
	total     *int64
	capped    *bool
}

func (b *historyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.remaining+1)])
	b.remaining -= int64(n)
	*b.total += int64(n)
	if b.remaining < 0 {
		*b.capped = true
		return 0, errHistoryCap
	}
	return n, err
}
