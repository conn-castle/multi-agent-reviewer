package management

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/release"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const codexApprovalURL = "https://auth.openai.com/codex/device"
const connectionWindow = 20 * time.Minute

//go:embed connection.js
var connectionScript []byte

type ConnectionAttempt struct {
	Operation string `json:"operation,omitempty"`
	// Retired is the attempt a disconnect replaced. Its approval material is
	// removed before the removal task starts, including on a retried start.
	Retired         *ConnectionAttempt `json:"retired,omitempty"`
	Submitted       bool               `json:"submitted,omitempty"`
	Provider        string             `json:"provider"`
	Input           string             `json:"input"`
	ID              string             `json:"id"`
	HandoffID       string             `json:"handoff_id"`
	Machine         string             `json:"machine"`
	Created         int64              `json:"created"`
	ResultParameter string             `json:"result_parameter"`
}

type ConnectionStore interface {
	Get(context.Context, string, string) (Record, error)
	Create(context.Context, string, string, Record) error
	Replace(context.Context, string, string, Record, Record) error
}

type ConnectionExecutions interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}

type Connections struct {
	Store      ConnectionStore
	Executions ConnectionExecutions
	Parameters authhandoff.SSMClient
	Machine    string
	Provider   string
	Machines   map[string]string
}

type connectionView struct {
	Disconnect                                       bool
	Attempt, State, Message, Code, URL               string
	Refresh, Start, Resume                           bool
	Provider, Name                                   string
	Response, Connected, Required, RequirementsKnown bool
	Account                                          *authhandoff.Account
	AccountNote                                      string
}

// Client outcomes of a connection request. The handler renders them as 409
// and 400 and logs them as rejections, not as dependency failures.
var (
	errAttemptStale    = failure.New("approval attempt expired")
	errResponseInvalid = failure.New("authorization response is invalid or expired")
)

var providerNames = map[string]string{"codex": "Codex", "claude": "Claude", "antigravity": "Antigravity", "grok": "Grok", "muse": "Muse"}

func (c *Connections) provider() string {
	if c.Provider == "" {
		return "codex"
	}
	return c.Provider
}
func (c *Connections) key() string { return "connection:" + c.provider() }
func (c *Connections) forProvider(provider string) *Connections {
	if c == nil || !reviewsettings.Known(provider) {
		return nil
	}
	next := *c
	next.Provider = provider
	if provider != "codex" || c.Machines[provider] != "" {
		next.Machine = c.Machines[provider]
	}
	if next.Machine == "" {
		return nil
	}
	return &next
}

func (a ConnectionAttempt) request() cloudstage.AuthRequest {
	p := a.Provider
	prefix := cloudstage.AuthHandoffPrefix + "/ui-" + p + "/" + a.ID
	r := cloudstage.AuthRequest{Operation: a.Operation, Provider: p, AttemptID: a.ID, HandoffID: a.HandoffID, CheckpointParameter: prefix + "/checkpoint", ResultParameter: a.ResultParameter}
	if p == "antigravity" || p == "claude" {
		r.ResponseParameter = prefix + "/response"
	}
	return r
}

func (a ConnectionAttempt) arn() string {
	return strings.Replace(a.Machine, ":stateMachine:", ":execution:", 1) + ":" + a.ID
}

func (c *Connections) handoff(a ConnectionAttempt) (*authhandoff.Handoff, error) {
	if a.ResultParameter == "" {
		return nil, failAttempt("connection_record_invalid", "stored connection result binding is missing", a.ID, nil)
	}
	r := a.request()
	raw, _ := json.Marshal(r)
	if _, err := cloudstage.DecodeAuth(raw); err != nil {
		return nil, failAttempt("connection_record_invalid", "stored connection attempt is invalid", a.ID, nil)
	}
	input, err := cloudstage.DecodeAuth([]byte(a.Input))
	if err != nil || input != r {
		return nil, failAttempt("connection_record_invalid", "stored connection request is invalid", a.ID, nil)
	}
	h, err := authhandoff.New(c.Parameters, authhandoff.Binding{Provider: r.Provider, AttemptID: r.AttemptID, HandoffID: r.HandoffID, CheckpointParameter: r.CheckpointParameter, ResponseParameter: r.ResponseParameter, ResultParameter: r.ResultParameter})
	if err != nil {
		return nil, failAttempt("connection_record_invalid", "stored connection handoff is invalid", a.ID, err)
	}
	return h, nil
}

func (c *Connections) current(ctx context.Context) (Record, error) {
	r, err := c.Store.Get(ctx, c.key(), "current")
	if errors.Is(err, ErrMissing) {
		return Record{}, nil
	}
	if err != nil {
		return r, fail("connection_record_read_failed", "stored connection could not be read", err)
	}
	if r.Connection == nil || r.Connection.request().Provider != c.provider() || r.Connection.Machine != c.Machine || !strings.Contains(c.Machine, ":stateMachine:") || r.Connection.Created <= 0 {
		return r, fail("connection_record_mismatch", "stored connection does not match this deployment", nil)
	}
	if _, err := c.handoff(*r.Connection); err != nil {
		return r, err
	}
	return r, nil
}

// catalogConnected reads the canonical durable credential receipt.
func (c *Connections) catalogConnected(ctx context.Context, record Record) (bool, error) {
	if record.Connection == nil || record.Connection.Operation == "disconnect" {
		return false, nil
	}
	attempt := *record.Connection
	handoff, err := c.handoff(attempt)
	if err != nil {
		return false, err
	}
	return handoff.Connected(ctx)
}

func (c *Connections) status(ctx context.Context, r Record, now time.Time) (connectionView, error) {
	name := providerNames[c.provider()]
	v := connectionView{Provider: c.provider(), Name: name, State: "Not connected", Message: "Connect your account to complete review setup.", Start: true}
	if r.Connection == nil {
		return v, nil
	}
	a := *r.Connection
	v.Attempt = a.ID
	if a.Operation == "disconnect" {
		handoff, err := c.handoff(a)
		if err != nil {
			return v, err
		}
		result, _, err := handoff.ConnectionResult(ctx)
		if err != nil {
			return v, err
		}
		if result == "disconnected" {
			v.State, v.Message = "Disconnected", "Saved credentials were removed. Reconnect to use this provider. This does not revoke its remote session."
			return v, nil
		}
	}
	out, err := c.Executions.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(a.arn())})
	var missing *sfntypes.ExecutionDoesNotExist
	if errors.As(err, &missing) {
		if a.Operation == "disconnect" {
			v.State, v.Message = "Disconnect start not confirmed", "Retry disconnect to confirm the same credential-removal task."
			v.Start, v.Resume, v.Disconnect = false, true, true
			return v, nil
		}
		// SFN retains terminal executions for a finite window. The durable
		// sign-in receipt remains authoritative after that window expires.
		if !now.Before(time.Unix(a.Created, 0).Add(connectionWindow)) {
			handoff, e := c.handoff(a)
			if e != nil {
				return v, e
			}
			connected, account, e := handoff.Connection(ctx)
			if e != nil {
				return v, e
			}
			if connected {
				v.Connected, v.Start, v.Disconnect = true, true, true
				v.State, v.Message = "Connected", "Credentials are securely saved. Run a review to confirm current model access and usage."
				v.Account = account
				return v, nil
			}
		}
		v.Resume = true
		v.State, v.Message = "Start not confirmed", "AWS has not confirmed the login task. Retry safely to resume this same attempt."
		if now.Unix() >= a.Created+int64(connectionWindow/time.Second) {
			v.Resume = false
			v.State, v.Message = "Status unavailable", "This attempt is no longer available. Start a new connection check; no successful sign-in has been assumed."
		}
		v.Disconnect = removableAfterSignIn(v)
		return v, nil
	}
	if err != nil || out == nil {
		return v, failAttempt("connection_describe_failed", name+" connection status could not be read; retry shortly", a.ID, err)
	}
	if a.Operation == "disconnect" {
		v.Start = false
		switch out.Status {
		case sfntypes.ExecutionStatusRunning:
			v.State, v.Message, v.Refresh = "Disconnecting", "Removing saved credentials. Active reviews using this account may fail.", true
		case sfntypes.ExecutionStatusSucceeded:
			v.State, v.Message, v.Disconnect = "Disconnect not confirmed", "The task ended without a durable credential-removal receipt. Retry disconnect before reconnecting.", true
		case sfntypes.ExecutionStatusFailed, sfntypes.ExecutionStatusTimedOut, sfntypes.ExecutionStatusAborted:
			v.State, v.Message = "Disconnect incomplete", "Credential removal could not be confirmed. Retry disconnect before reconnecting."
			v.Disconnect = out.Status == sfntypes.ExecutionStatusFailed || out.StopDate != nil && !now.Before(out.StopDate.Add(17*time.Minute))
			v.Refresh = !v.Disconnect
		default:
			return v, failAttempt("connection_status_unexpected", "Disconnect has an unexpected execution status", a.ID, nil)
		}
		return v, nil
	}
	handoff, err := c.handoff(a)
	if err != nil {
		return v, err
	}
	connected, account, err := handoff.Connection(ctx)
	if err != nil {
		return v, failAttempt("connection_result_read_failed", name+" saved connection could not be read", a.ID, err)
	}
	if connected {
		v.Connected, v.Start = true, out.Status == sfntypes.ExecutionStatusSucceeded || out.Status == sfntypes.ExecutionStatusFailed
		v.Account = account
		if account == nil {
			if c.provider() == "claude" {
				v.AccountNote = "Claude does not provide account identity through this setup-token sign-in."
			} else {
				v.AccountNote = "This provider did not include account identity in its saved sign-in credential."
			}
		} else if account.Email == "" {
			v.AccountNote = "This provider did not include an email in the saved sign-in credential."
		}
		if (out.Status == sfntypes.ExecutionStatusTimedOut || out.Status == sfntypes.ExecutionStatusAborted) && out.StopDate != nil {
			v.Start = !now.Before(out.StopDate.Add(17 * time.Minute))
		}
		v.State, v.Message = "Connected", "Your account is connected and credentials are securely saved. You can return to the workspace."
		v.Disconnect = v.Start
		if out.Status == sfntypes.ExecutionStatusFailed || out.Status == sfntypes.ExecutionStatusTimedOut || out.Status == sfntypes.ExecutionStatusAborted {
			if out.Status == sfntypes.ExecutionStatusAborted && aws.ToString(out.Error) == release.Interrupted {
				v.Message += " An application release interrupted the background login task; your saved connection is intact."
			} else {
				v.Message += " Background task cleanup did not finish successfully; your saved connection is intact."
			}
		}
		return v, nil
	}
	switch out.Status {
	case sfntypes.ExecutionStatusRunning:
		v.State, v.Message, v.Start, v.Refresh = "Starting "+name, "Starting a private login task. The approval link will appear here automatically. This usually takes less than a minute.", false, true
		checkpoint, found, err := handoff.PeekCheckpoint(ctx)
		if err != nil {
			return v, failAttempt("connection_checkpoint_read_failed", name+" approval instruction could not be read", a.ID, err)
		}
		if found {
			if !cloudstage.ValidApprovalCheckpoint(c.provider(), checkpoint) {
				return v, failAttempt("connection_checkpoint_invalid", name+" returned an invalid approval instruction", a.ID, nil)
			}
			v.State, v.Message = "Approve in your browser", "Open the "+name+" approval page and enter this one-time code. Return here after approving; this page checks progress automatically."
			v.Code, v.URL = checkpoint.Code, checkpoint.URL
			v.Response = checkpoint.ResponseShape == "authorization-code"
			if v.Response {
				v.Message = "Open the approval page, sign in, and paste the authorization code here. Your provider credentials are stored automatically."
			}
			if a.Submitted {
				v.Response = false
				v.Code, v.URL = "", ""
				v.State = "Completing sign-in"
				v.Message = "Code received. Confirming sign-in with your provider and securely saving credentials. You do not need to submit it again."
			}
		}
	case sfntypes.ExecutionStatusSucceeded:
		slog.ErrorContext(ctx, "connection_result_missing", "provider", c.provider(), "attempt_id", a.ID)
		v.State, v.Message = "Sign-in could not be confirmed", "AWS finished the sign-in task without a saved connection receipt. Start a new connection check. If it happens again, ask your AWS operator to inspect this attempt’s authentication logs."
		v.Start = true
	case sfntypes.ExecutionStatusFailed:
		v.State, v.Message = "Connection task failed", "The login task did not complete all steps successfully. Credentials may have been saved if only checkpoint cleanup failed. You can retry; if it keeps failing, ask your AWS operator to inspect the "+name+" authentication task logs."
	case sfntypes.ExecutionStatusTimedOut, sfntypes.ExecutionStatusAborted:
		v.State, v.Message = "Connection expired", "The login did not finish within its time limit. AWS may still be stopping the task."
		// Integrated cancellation is best effort. Leave the native task's own
		// deadline time to elapse before permitting another credential writer.
		v.Start = out.StopDate != nil && !now.Before(out.StopDate.Add(17*time.Minute))
		if v.Start {
			v.Message = "The previous login attempt expired. Start a new attempt to receive a fresh approval code."
		} else if out.StopDate != nil {
			v.Refresh = true
			v.Message = fmt.Sprintf("The login expired. Allowing the native task time to stop before another login. Retry becomes available at %s; this page checks automatically.", out.StopDate.Add(17*time.Minute).UTC().Format("15:04 UTC"))
		} else {
			v.Message = "AWS has not reported when this execution stopped. Refresh status before retrying; no new login will be started until that is known."
		}
		if out.Status == sfntypes.ExecutionStatusAborted && aws.ToString(out.Error) == release.Interrupted {
			v.State = "Release interrupted connection"
			switch {
			case v.Start:
				v.Message = "An application release interrupted this login. Start a new connection attempt after the release finishes."
			case out.StopDate != nil:
				v.Message = fmt.Sprintf("An application release interrupted this login. Allowing the native task time to stop before another login. Retry becomes available at %s; wait until the release also finishes.", out.StopDate.Add(17*time.Minute).UTC().Format("15:04 UTC"))
			default:
				v.Message = "An application release interrupted this login. AWS has not confirmed when it stopped; refresh status before retrying after the release finishes."
			}
		}
	default:
		return v, failAttempt("connection_status_unexpected", name+" connection has an unexpected execution status", a.ID, nil)
	}
	v.Disconnect = removableAfterSignIn(v)
	return v, nil
}

// removableAfterSignIn reports whether credentials may be removed after a
// sign-in attempt that left no connected receipt. A failed login preserves the
// saved account, and starting it retired the previous receipt, so removal is
// offered whenever another credential writer would be: once the native task
// has safely stopped and the attempt is not an unconfirmed start.
func removableAfterSignIn(v connectionView) bool {
	return v.Start && !v.Resume
}

func (c *Connections) Start(ctx context.Context, expected string, now time.Time) error {
	current, err := c.current(ctx)
	if err != nil {
		return err
	}
	// A start that is stale, not offered or already done by a concurrent
	// submit is a no-op: the handler redirects to the connection page, which
	// shows the current attempt.
	noop := func(reason, attempt string) error {
		attrs := []any{"provider", c.provider(), "reason", reason}
		if attempt != "" {
			attrs = append(attrs, "attempt_id", attempt)
		}
		slog.InfoContext(ctx, "connection_start_noop", attrs...)
		return nil
	}
	currentID := ""
	if current.Connection != nil {
		currentID = current.Connection.ID
	}
	if current.Connection != nil && current.Connection.ID != expected || current.Connection == nil && expected != "" {
		return noop("attempt_stale", currentID)
	}
	v, err := c.status(ctx, current, now)
	if err != nil {
		return err
	}
	if !v.Start {
		return noop("start_not_offered", currentID)
	}
	name := providerNames[c.provider()]
	// Retry an uncertain StartExecution with exactly the original name/input.
	// A terminal execution instead gets a fresh name, since SFN retains names.
	resumed := current.Connection != nil && v.Resume
	if !resumed {
		if current.Connection != nil {
			previous := current.Connection.ID
			h, err := c.handoff(*current.Connection)
			if err != nil {
				return err
			}
			if err := h.Cleanup(ctx); err != nil {
				return failAttempt("connection_cleanup_failed", name+" connection handoff cleanup failed", previous, err)
			}
			if err := h.ForgetResult(ctx); err != nil {
				return failAttempt("connection_result_forget_failed", name+" previous connection result could not be cleared", previous, err)
			}
		}
		id, err := artifacts.NewID()
		if err != nil {
			return fail("connection_id_failed", "connection attempt identifier could not be created", err)
		}
		handoff, err := hosted.NewHandoffID()
		if err != nil {
			return fail("connection_id_failed", "connection handoff identifier could not be created", err)
		}
		next := Record{Connection: &ConnectionAttempt{Provider: c.provider(), ID: id, HandoffID: handoff, Machine: c.Machine, Created: now.Unix()}}
		next.Connection.ResultParameter = cloudstage.AuthHandoffPrefix + "/ui-" + c.provider() + "/" + id + "/result"
		raw, _ := json.Marshal(next.Connection.request())
		next.Connection.Input = string(raw)
		if current.Connection == nil {
			err = c.Store.Create(ctx, c.key(), "current", next)
		} else {
			err = c.Store.Replace(ctx, c.key(), "current", current, next)
		}
		if errors.Is(err, ErrExists) {
			// A concurrent submit recorded its own attempt first; this one
			// (next) was never recorded or started.
			return noop("start_race_lost", id)
		}
		if err != nil {
			return failAttempt("connection_record_write_failed", name+" connection attempt could not be recorded", id, err)
		}
		current = next
	}
	attempt := current.Connection.ID
	_, err = c.Executions.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(attempt), Input: aws.String(current.Connection.Input)})
	var exists *sfntypes.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		// An earlier submit already started this attempt; the status on the
		// redirected GET is authoritative.
		return noop("execution_already_exists", attempt)
	}
	if err != nil {
		return failAttempt("connection_start_unconfirmed", name+" start was not confirmed. Return to the connection page and retry the same attempt", attempt, err)
	}
	slog.InfoContext(ctx, "connection_started", "provider", c.provider(), "attempt_id", attempt, "resumed", resumed)
	return nil
}

func (h Handler) connection(w http.ResponseWriter, r *http.Request, config Config, session Record) {
	ctx := r.Context()
	provider := strings.TrimPrefix(r.URL.Path, "/connections/")
	c := h.Connections.forProvider(provider)
	if c == nil {
		operationFailed(ctx, 503, "connection_unconfigured", nil, "provider", provider)
		failurePage(ctx, w, 503, "Provider connections are unavailable in this deployment.")
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == "POST" {
		action, submitted := "start", r.PostForm.Get("attempt")
		var err error
		if r.PostForm.Get("action") == "respond" {
			action = "respond"
			err = c.respond(ctx, submitted, r.PostForm.Get("response"), h.now())
		} else {
			err = c.Start(ctx, submitted, h.now())
		}
		if err != nil {
			attrs := []any{"provider", provider, "action", action}
			// A submitted attempt is logged only when it has the minted ID shape.
			if attemptOf(err) == "" && artifacts.ValidID(submitted) {
				attrs = append(attrs, "attempt_id", submitted)
			}
			status := 503
			switch {
			case errors.Is(err, errAttemptStale):
				status = 409
				rejectedFailure(ctx, status, "connection_attempt_stale", err, attrs...)
			case errors.Is(err, errResponseInvalid):
				status = 400
				rejectedFailure(ctx, status, "connection_response_invalid", err, attrs...)
			default:
				operationFailed(ctx, status, "connection_dependency_failed", err, attrs...)
			}
			render(ctx, w, status, page{Title: "Unable to connect " + providerNames[provider], Message: "Your connection request could not be confirmed. Return to connection status and retry. Authorization codes must come from the current approval page.", BackURL: r.URL.Path})
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
		return
	}
	record, err := c.current(ctx)
	if err != nil {
		unavailable(ctx, w, "connection_status", err, "provider", provider, "action", "status")
		return
	}
	v, err := c.status(ctx, record, h.now())
	if err != nil {
		unavailable(ctx, w, "connection_status", err, "provider", provider, "action", "status")
		return
	}
	// Keep same-origin forms verifiable; approval anchors explicitly suppress
	// referrers. Device codes appear only in this authenticated no-store body.
	w.Header().Set("Referrer-Policy", "same-origin")
	// Correlate what the browser was sent with the native task's approval_ready
	// record. Approval URLs, codes and account metadata stay out of logs.
	slog.InfoContext(ctx, "connection_status_rendered", "provider", provider, "attempt_id", v.Attempt,
		"state", v.State, "approval_available", v.URL != "", "connected", v.Connected, "polling", v.Refresh && !v.Response)
	render(ctx, w, 200, page{Title: "Connect " + v.Name, User: session.User, Owner: config.Owner, CSRF: session.CSRF, Connection: &v})
}

func (c *Connections) respond(ctx context.Context, expected, response string, now time.Time) error {
	r, err := c.current(ctx)
	if err != nil {
		return err
	}
	if r.Connection == nil || r.Connection.ID != expected {
		return errAttemptStale
	}
	if r.Connection.Submitted {
		// A repeated submit (double click or resubmitted form) stores nothing.
		slog.InfoContext(ctx, "connection_respond_noop", "provider", c.provider(), "reason", "response_already_submitted", "attempt_id", r.Connection.ID)
		return nil
	}
	v, err := c.status(ctx, r, now)
	if err != nil {
		return err
	}
	response = strings.TrimSpace(response)
	if !v.Response || !cloudstage.ValidAuthorizationResponse(response) {
		return errResponseInvalid
	}
	h, err := c.handoff(*r.Connection)
	if err != nil {
		return err
	}
	attempt := r.Connection.ID
	if err := h.PutResponse(ctx, response); err != nil {
		return failAttempt("connection_response_store_failed", providerNames[c.provider()]+" authorization response could not be stored", attempt, err)
	}
	slog.InfoContext(ctx, "connection_response_submitted", "provider", c.provider(), "attempt_id", attempt)
	next := r
	a := *r.Connection
	a.Submitted = true
	next.Connection = &a
	err = c.Store.Replace(ctx, c.key(), "current", r, next)
	if errors.Is(err, ErrExists) {
		slog.InfoContext(ctx, "connection_respond_noop", "provider", c.provider(), "reason", "submit_race_lost", "attempt_id", attempt)
		return nil
	}
	if err != nil {
		return failAttempt("connection_record_write_failed", providerNames[c.provider()]+" connection attempt could not be recorded", attempt, err)
	}
	return nil
}
