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
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

const codexApprovalURL = "https://auth.openai.com/codex/device"
const connectionWindow = 20 * time.Minute

//go:embed connection.js
var connectionScript []byte

type ConnectionAttempt struct {
	Submitted       bool   `json:"submitted,omitempty"`
	Provider        string `json:"provider,omitempty"`
	Input           string `json:"input"`
	ID              string `json:"id"`
	HandoffID       string `json:"handoff_id"`
	Machine         string `json:"machine"`
	Created         int64  `json:"created"`
	ResultParameter string `json:"result_parameter,omitempty"`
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
	Attempt, State, Message, Code, URL string
	Refresh, Start, Resume             bool
	Provider, Name                     string
	Response, Connected                bool
}

var providerNames = map[string]string{"codex": "Codex", "claude": "Claude", "antigravity": "Antigravity", "grok": "Grok"}
var connectionProviders = []string{"codex", "claude", "antigravity", "grok"}

func (c *Connections) provider() string {
	if c.Provider == "" {
		return "codex"
	}
	return c.Provider
}
func (c *Connections) key() string { return "connection:" + c.provider() }
func (c *Connections) forProvider(provider string) *Connections {
	if c == nil || providerNames[provider] == "" {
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
	if p == "" {
		p = "codex"
	}
	prefix := cloudstage.AuthHandoffPrefix + "/ui-" + p + "/" + a.ID
	r := cloudstage.AuthRequest{Provider: p, AttemptID: a.ID, HandoffID: a.HandoffID, CheckpointParameter: prefix + "/checkpoint", ResultParameter: a.ResultParameter}
	if p == "antigravity" || p == "claude" {
		r.ResponseParameter = prefix + "/response"
	}
	return r
}

func (a ConnectionAttempt) arn() string {
	return strings.Replace(a.Machine, ":stateMachine:", ":execution:", 1) + ":" + a.ID
}

func (c *Connections) handoff(a ConnectionAttempt) (*authhandoff.Handoff, error) {
	r := a.request()
	raw, _ := json.Marshal(r)
	if _, err := cloudstage.DecodeAuth(raw); err != nil {
		return nil, errors.New("stored connection attempt is invalid")
	}
	input, err := cloudstage.DecodeAuth([]byte(a.Input))
	if err != nil || input != r {
		return nil, errors.New("stored connection request is invalid")
	}
	return authhandoff.New(c.Parameters, authhandoff.Binding{Provider: r.Provider, AttemptID: r.AttemptID, HandoffID: r.HandoffID, CheckpointParameter: r.CheckpointParameter, ResponseParameter: r.ResponseParameter, ResultParameter: r.ResultParameter})
}

func (c *Connections) current(ctx context.Context) (Record, error) {
	r, err := c.Store.Get(ctx, c.key(), "current")
	if errors.Is(err, ErrMissing) {
		return Record{}, nil
	}
	if err != nil {
		return r, err
	}
	if r.Connection == nil || r.Connection.request().Provider != c.provider() || r.Connection.Machine != c.Machine || !strings.Contains(c.Machine, ":stateMachine:") || r.Connection.Created <= 0 {
		return r, errors.New("stored connection does not match this deployment")
	}
	if _, err := c.handoff(*r.Connection); err != nil {
		return r, err
	}
	return r, nil
}

func (c *Connections) status(ctx context.Context, r Record, now time.Time) (v connectionView, resultErr error) {
	defer func() {
		v.Provider, v.Name = c.provider(), providerNames[c.provider()]
		v.State = strings.ReplaceAll(v.State, "Codex", v.Name)
		v.Message = strings.ReplaceAll(v.Message, "Codex", v.Name)
	}()
	v = connectionView{State: "Not connected", Message: "Connect your account to complete review setup. Accounts previously configured outside this page need a connection check.", Start: true}
	if r.Connection == nil {
		return v, nil
	}
	a := *r.Connection
	v.Attempt = a.ID
	out, err := c.Executions.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(a.arn())})
	var missing *sfntypes.ExecutionDoesNotExist
	if errors.As(err, &missing) {
		v.Resume = true
		v.State, v.Message = "Start not confirmed", "AWS has not confirmed the login task. Retry safely to resume this same attempt."
		if now.Unix() >= a.Created+int64(connectionWindow/time.Second) {
			v.Resume = false
			v.State, v.Message = "Status unavailable", "This attempt is no longer available. Start a new connection check; no successful sign-in has been assumed."
		}
		return v, nil
	}
	if err != nil || out == nil {
		return v, fmt.Errorf("%s connection status could not be read; retry shortly", providerNames[c.provider()])
	}
	handoff, err := c.handoff(a)
	if err != nil {
		return v, err
	}
	connected, err := handoff.Connected(ctx)
	if err != nil {
		return v, err
	}
	if connected {
		v.Connected, v.Start = true, out.Status == sfntypes.ExecutionStatusSucceeded || out.Status == sfntypes.ExecutionStatusFailed
		if (out.Status == sfntypes.ExecutionStatusTimedOut || out.Status == sfntypes.ExecutionStatusAborted) && out.StopDate != nil {
			v.Start = !now.Before(out.StopDate.Add(17 * time.Minute))
		}
		v.State, v.Message = "Connected", "Your account is connected and credentials are securely saved. You can return to the workspace."
		if out.Status == sfntypes.ExecutionStatusFailed || out.Status == sfntypes.ExecutionStatusTimedOut || out.Status == sfntypes.ExecutionStatusAborted {
			v.Message += " Background task cleanup did not finish successfully; your saved connection is intact."
		}
		return v, nil
	}
	switch out.Status {
	case sfntypes.ExecutionStatusRunning:
		v.State, v.Message, v.Start, v.Refresh = "Starting Codex", "Starting a private login task. The approval link will appear here automatically. This usually takes less than a minute.", false, true
		checkpoint, found, err := handoff.PeekCheckpoint(ctx)
		if err != nil {
			return v, err
		}
		if found {
			if !cloudstage.ValidApprovalCheckpoint(c.provider(), checkpoint) {
				return v, fmt.Errorf("%s returned an invalid approval instruction", providerNames[c.provider()])
			}
			v.State, v.Message = "Approve in your browser", "Open the Codex approval page and enter this one-time code. Return here after approving; this page checks progress automatically."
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
		v.Connected = true
		v.State, v.Message = "Codex sign-in completed", "The native login task completed and stored its credentials in this installation. This confirms the last sign-in, not ongoing account access or that GitHub review setup is complete."
	case sfntypes.ExecutionStatusFailed:
		v.State, v.Message = "Connection task failed", "The login task did not complete all steps successfully. Credentials may have been saved if only checkpoint cleanup failed. You can retry; if it keeps failing, ask your AWS operator to inspect the Codex authentication task logs."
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
	default:
		return v, fmt.Errorf("%s connection has an unexpected execution status", providerNames[c.provider()])
	}
	if out.Status != sfntypes.ExecutionStatusRunning {
		if err := handoff.Cleanup(ctx); err != nil {
			return v, err
		}
	}
	return v, nil
}

func (c *Connections) Start(ctx context.Context, expected string, now time.Time) error {
	current, err := c.current(ctx)
	if err != nil {
		return err
	}
	if current.Connection != nil && current.Connection.ID != expected || current.Connection == nil && expected != "" {
		return nil
	}
	v, err := c.status(ctx, current, now)
	if err != nil {
		return err
	}
	if !v.Start {
		return nil
	}
	// Retry an uncertain StartExecution with exactly the original name/input.
	// A terminal execution instead gets a fresh name, since SFN retains names.
	if current.Connection == nil || !v.Resume {
		if current.Connection != nil {
			h, err := c.handoff(*current.Connection)
			if err != nil {
				return err
			}
			if err := h.Cleanup(ctx); err != nil {
				return err
			}
			if err := h.ForgetResult(ctx); err != nil {
				return err
			}
		}
		id, err := artifacts.NewID()
		if err != nil {
			return err
		}
		handoff, err := hosted.NewHandoffID()
		if err != nil {
			return err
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
			return nil
		}
		if err != nil {
			return err
		}
		current = next
	}
	_, err = c.Executions.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(current.Connection.ID), Input: aws.String(current.Connection.Input)})
	var exists *sfntypes.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		return nil
	} // status on redirected GET is authoritative
	if err != nil {
		return fmt.Errorf("%s start was not confirmed. Return to the connection page and retry the same attempt", providerNames[c.provider()])
	}
	return nil
}

func (h Handler) connection(w http.ResponseWriter, r *http.Request, config Config, session Record) {
	provider := strings.TrimPrefix(r.URL.Path, "/connections/")
	c := h.Connections.forProvider(provider)
	if c == nil {
		failure(w, 503, "Provider connections are unavailable in this deployment.")
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == "POST" {
		var err error
		if r.PostForm.Get("action") == "respond" {
			err = c.respond(r.Context(), r.PostForm.Get("attempt"), r.PostForm.Get("response"), h.now())
		} else {
			err = c.Start(r.Context(), r.PostForm.Get("attempt"), h.now())
		}
		if err != nil {
			slog.Error("Provider connection request failed", "provider", provider, "error", err.Error())
			render(w, 503, page{Title: "Unable to connect " + providerNames[provider], Message: "Your connection request could not be confirmed. Return to connection status and retry. Authorization codes must come from the current approval page.", BackURL: r.URL.Path})
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
		return
	}
	record, err := c.current(r.Context())
	if err != nil {
		unavailable(w, err)
		return
	}
	v, err := c.status(r.Context(), record, h.now())
	if err != nil {
		unavailable(w, err)
		return
	}
	// Keep same-origin forms verifiable; approval anchors explicitly suppress
	// referrers. Device codes appear only in this authenticated no-store body.
	w.Header().Set("Referrer-Policy", "same-origin")
	render(w, 200, page{Title: "Connect " + v.Name, User: session.User, Owner: config.Owner, CSRF: session.CSRF, Connection: &v})
}

func (c *Connections) respond(ctx context.Context, expected, response string, now time.Time) error {
	r, err := c.current(ctx)
	if err != nil {
		return err
	}
	if r.Connection == nil || r.Connection.ID != expected {
		return errors.New("approval attempt expired")
	}
	if r.Connection.Submitted {
		return nil
	}
	v, err := c.status(ctx, r, now)
	if err != nil {
		return err
	}
	response = strings.TrimSpace(response)
	if !v.Response || !cloudstage.ValidAuthorizationResponse(response) {
		return errors.New("authorization response is invalid or expired")
	}
	h, err := c.handoff(*r.Connection)
	if err != nil {
		return err
	}
	if err := h.PutResponse(ctx, response); err != nil {
		return err
	}
	next := r
	a := *r.Connection
	a.Submitted = true
	next.Connection = &a
	err = c.Store.Replace(ctx, c.key(), "current", r, next)
	if errors.Is(err, ErrExists) {
		return nil
	}
	return err
}
