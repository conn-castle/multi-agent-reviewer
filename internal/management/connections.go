package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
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

const connectionKey = "connection:codex"
const codexApprovalURL = "https://auth.openai.com/codex/device"
const connectionWindow = 20 * time.Minute

var codexDeviceCodePattern = regexp.MustCompile(`^[A-Z0-9]{4,16}(-[A-Z0-9]{2,12}){0,5}$`)

type ConnectionAttempt struct {
	Input     string `json:"input"`
	ID        string `json:"id"`
	HandoffID string `json:"handoff_id"`
	Machine   string `json:"machine"`
	Created   int64  `json:"created"`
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
}

type connectionView struct {
	Attempt, State, Message, Code, URL string
	Refresh, Start, Resume             bool
}

func (a ConnectionAttempt) request() cloudstage.AuthRequest {
	return cloudstage.AuthRequest{Provider: "codex", AttemptID: a.ID, HandoffID: a.HandoffID, CheckpointParameter: cloudstage.AuthHandoffPrefix + "/ui-codex/" + a.ID + "/checkpoint"}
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
	return authhandoff.New(c.Parameters, authhandoff.Binding{Provider: r.Provider, AttemptID: r.AttemptID, HandoffID: r.HandoffID, CheckpointParameter: r.CheckpointParameter})
}

func (c *Connections) current(ctx context.Context) (Record, error) {
	r, err := c.Store.Get(ctx, connectionKey, "current")
	if errors.Is(err, ErrMissing) {
		return Record{}, nil
	}
	if err != nil {
		return r, err
	}
	if r.Connection == nil || r.Connection.Machine != c.Machine || !strings.Contains(c.Machine, ":stateMachine:") || r.Connection.Created <= 0 {
		return r, errors.New("stored connection does not match this deployment")
	}
	if _, err := c.handoff(*r.Connection); err != nil {
		return r, err
	}
	return r, nil
}

func (c *Connections) status(ctx context.Context, r Record, now time.Time) (connectionView, error) {
	v := connectionView{State: "No connection check yet", Message: "Connect or check your Codex account in this AWS installation. This page has no previous login result; it does not inspect credentials configured through the CLI. Codex is required to combine reviewer results, even when another agent performs the review.", Start: true}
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
		return v, errors.New("Codex connection status could not be read; retry shortly")
	}
	handoff, err := c.handoff(a)
	if err != nil {
		return v, err
	}
	switch out.Status {
	case sfntypes.ExecutionStatusRunning:
		v.State, v.Message, v.Start, v.Refresh = "Starting Codex", "Preparing a private login task. This can take a few minutes. You may close this page and return to it.", false, true
		checkpoint, found, err := handoff.PeekCheckpoint(ctx)
		if err != nil {
			return v, err
		}
		if found {
			if checkpoint.URL != codexApprovalURL || checkpoint.ResponseShape != "browser-device-approval" || !codexDeviceCodePattern.MatchString(checkpoint.Code) {
				return v, errors.New("Codex returned an invalid approval instruction")
			}
			v.State, v.Message = "Approve in your browser", "Open the Codex approval page and enter this one-time code. Return here after approving; this page checks progress automatically."
			v.Code, v.URL = checkpoint.Code, codexApprovalURL
		}
	case sfntypes.ExecutionStatusSucceeded:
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
		return v, errors.New("Codex connection has an unexpected execution status")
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
		}
		id, err := artifacts.NewID()
		if err != nil {
			return err
		}
		handoff, err := hosted.NewHandoffID()
		if err != nil {
			return err
		}
		next := Record{Connection: &ConnectionAttempt{ID: id, HandoffID: handoff, Machine: c.Machine, Created: now.Unix()}}
		raw, _ := json.Marshal(next.Connection.request())
		next.Connection.Input = string(raw)
		if current.Connection == nil {
			err = c.Store.Create(ctx, connectionKey, "current", next)
		} else {
			err = c.Store.Replace(ctx, connectionKey, "current", current, next)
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
		return errors.New("Codex start was not confirmed. Return to the connection page and retry the same attempt")
	}
	return nil
}

func (h Handler) connection(w http.ResponseWriter, r *http.Request, config Config, session Record) {
	if h.Connections == nil {
		failure(w, 503, "Provider connections are unavailable in this deployment.")
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == "POST" {
		if err := h.Connections.Start(r.Context(), r.PostForm.Get("attempt"), h.now()); err != nil {
			slog.Error("Codex connection request failed", "error", err.Error())
			render(w, 503, page{Title: "Unable to start Codex", Message: "Your connection request could not be confirmed. Return to the connection page to check its status and retry safely. If the problem persists, ask your AWS operator to inspect the management logs.", BackURL: "/connections/codex"})
			return
		}
		http.Redirect(w, r, "/connections/codex", http.StatusSeeOther)
		return
	}
	record, err := h.Connections.current(r.Context())
	if err != nil {
		unavailable(w, err)
		return
	}
	v, err := h.Connections.status(r.Context(), record, h.now())
	if err != nil {
		unavailable(w, err)
		return
	}
	if v.Refresh {
		w.Header().Set("Refresh", "10")
	}
	// Keep same-origin forms verifiable; approval anchors explicitly suppress
	// referrers. Device codes appear only in this authenticated no-store body.
	w.Header().Set("Referrer-Policy", "same-origin")
	render(w, 200, page{Title: "Connect Codex", User: session.User, Owner: config.Owner, CSRF: session.CSRF, Connection: &v})
}
