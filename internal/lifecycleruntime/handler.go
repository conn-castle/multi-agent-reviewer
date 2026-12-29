// Package lifecycleruntime runs the updater's Lambda functions. The update page
// reuses the application's GitHub sign-in/session/CSRF implementation but does
// not depend on the application being available.
package lifecycleruntime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type OAuth struct {
	ConfigParameter string                  `json:"config_parameter"`
	Config          managementconfig.Config `json:"config"`
	Origin          string                  `json:"origin"`
	Generation      string                  `json:"app_generation"`
}

const oauthParameter = "/multi-agent-reviewer/lifecycle/oauth"

// MoveOrigin records the update page's new address in its sign-in
// configuration, which the page compares with the installation's record.
func MoveOrigin(ctx context.Context, api *ssm.Client, origin string) error {
	out, e := api.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(oauthParameter), WithDecryption: aws.Bool(true)})
	if e != nil {
		return e
	}
	var oauth OAuth
	if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &oauth) != nil || oauth.Origin == "" {
		return errors.New("the update page's sign-in configuration is invalid")
	}
	if oauth.Origin == origin {
		return nil
	}
	oauth.Origin = origin
	raw, e := json.Marshal(oauth)
	if e != nil {
		return e
	}
	_, e = api.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(oauthParameter), Value: aws.String(string(raw)), Type: types.ParameterTypeSecureString, Overwrite: aws.Bool(true)})
	return e
}

type originKey struct{}
type authStore struct {
	Private, Grants management.Store
	Generation      string
}

func (s authStore) Get(ctx context.Context, pk, sk string) (management.Record, error) {
	if strings.HasPrefix(pk, "grants:") {
		return s.Grants.Get(ctx, "grants:"+s.Generation, sk)
	}
	return s.Private.Get(ctx, "lifecycle-auth:"+pk, sk)
}
func (s authStore) Create(ctx context.Context, pk, sk string, r management.Record) error {
	if strings.HasPrefix(pk, "grants:") {
		return errors.New("lifecycle administrator grants are read-only")
	}
	return s.Private.Create(ctx, "lifecycle-auth:"+pk, sk, r)
}
func (s authStore) Replace(ctx context.Context, pk, sk string, before, after management.Record) error {
	if strings.HasPrefix(pk, "grants:") {
		return errors.New("lifecycle administrator grants are read-only")
	}
	return s.Private.Replace(ctx, "lifecycle-auth:"+pk, sk, before, after)
}
func (s authStore) Take(ctx context.Context, pk, sk string) (management.Record, error) {
	if strings.HasPrefix(pk, "grants:") {
		return management.Record{}, errors.New("lifecycle administrator grants are read-only")
	}
	return s.Private.Take(ctx, "lifecycle-auth:"+pk, sk)
}
func (s authStore) List(ctx context.Context, pk string) ([]management.Record, error) {
	if strings.HasPrefix(pk, "grants:") {
		return s.Grants.List(ctx, "grants:"+s.Generation)
	}
	return s.Private.List(ctx, "lifecycle-auth:"+pk)
}

// failureTarget is what the Failure function does with the events its rules
// deliver.
type failureTarget struct {
	// Interrupted handles the update workflow's own execution ending.
	Interrupted func(ctx context.Context, execution, status string) error
	// Native asks AWS whether the registration of an ended workflow or task
	// can be closed.
	Native func(context.Context, events.CloudWatchEvent) error
	// Wake reports whether the callback ended the update workflow's wait.
	Wake func(context.Context) (bool, error)
}

// onFailureEvent routes one event from the lifecycle stack's rules, which
// select the update's own stacks, backup vault, review history database,
// review workflows and review tasks.
func onFailureEvent(ctx context.Context, machine string, t failureTarget, event events.CloudWatchEvent) error {
	switch event.Source {
	case "aws.states":
		var d struct {
			Machine   string `json:"stateMachineArn"`
			Execution string `json:"executionArn"`
			Status    string `json:"status"`
		}
		if json.Unmarshal(event.Detail, &d) == nil && d.Machine == machine && machine != "" {
			logctx.Phase(logctx.With(withEvent(ctx, event), "event_id", logctx.Token(event.ID), "execution_arn", logctx.ExecutionARN(d.Execution)), "settle_interrupted_update")
			return t.Interrupted(ctx, d.Execution, d.Status)
		}
		fallthrough
	case "aws.ecs":
		// A review that ended may be what Pause waits for. Settling its
		// registration is attempted before Pause is woken, even if it fails;
		// Pause then asks AWS itself.
		// Each failure is logged where it happens, with the event's
		// identity; both are returned so that Lambda runs the event again.
		logctx.Phase(logctx.With(withEvent(ctx, event), "event_id", logctx.Token(event.ID)), "settle_native_registration")
		e := t.Native(ctx, event)
		if e != nil {
			slog.ErrorContext(withEvent(ctx, event), "lifecycle_receipt_failed", logctx.CauseOf(e).Attr())
		}
		return errors.Join(e, wake(ctx, t, event, false))
	case "aws.cloudformation", "aws.backup":
		return wake(ctx, t, event, true)
	case "aws.rds":
		// The review history database also resumes and pauses around
		// ordinary reviews, when no update waits.
		return wake(ctx, t, event, false)
	}
	return fmt.Errorf("the lifecycle failure function does not handle %q events", event.Source)
}

// wake ends the update workflow's wait, if one is parked, and writes
// lifecycle_wake with the event's delivery delay: AWS Backup documents its
// events as best effort. The line is written for every recorded event when
// every is true (ordinary reviews do not cause these events), and otherwise
// only when the event ended a wait. When MAR cannot confirm that the event
// was recorded in the update's event counter, it writes
// lifecycle_event_unrecorded at Error instead, and the error is returned so
// that Lambda runs the event again. A failure to end the wait is logged by
// Wake. Every line carries the event's identity.
func wake(ctx context.Context, t failureTarget, event events.CloudWatchEvent, every bool) error {
	delay := time.Since(event.Time).Seconds()
	ctx = withEvent(ctx, event)
	released, e := t.Wake(ctx)
	switch {
	case e != nil:
		slog.ErrorContext(ctx, "lifecycle_event_unrecorded", "delay_seconds", delay, logctx.CauseOf(e).Attr())
	case released:
		slog.InfoContext(ctx, "lifecycle_wake", "delay_seconds", delay, "released", released)
	case every:
		slog.DebugContext(ctx, "lifecycle_wake", "delay_seconds", delay, "released", released)
	}
	return e
}

// withEvent attaches the event's identity to the context's log fields. The
// detail type is AWS's text; one that fails the screen is left out.
func withEvent(ctx context.Context, event events.CloudWatchEvent) context.Context {
	return logctx.With(ctx, "source", event.Source, "detail_type", logctx.Name(event.DetailType), "event_time", event.Time)
}

// Handler returns the Lambda handler for one updater function.
func Handler(mode string, cfg aws.Config, getenv func(string) string) (any, error) {
	a := lifecycle.NewAWS(cfg, getenv)
	machine := getenv("MAR_LIFECYCLE_MACHINE")
	switch mode {
	case "lifecycle-worker":
		return a.Updater().Worker, nil
	case "lifecycle-failure":
		return func(ctx context.Context, event events.CloudWatchEvent) error {
			u := a.Updater()
			return onFailureEvent(ctx, machine, failureTarget{Interrupted: u.Interrupted, Native: a.NativeEvent, Wake: u.WakeWithConfirmation}, event)
		}, nil
	case "lifecycle-replay":
		return a.ReplayEvent, nil
	case "lifecycle-schema-provision":
		return logctx.CloudFormation(a.SchemaProvision), nil
	case "lifecycle-http":
		adapter := management.FunctionURL(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Each 503 below is a dependency the page cannot work without; the
			// response itself is logged only at Debug.
			unavailable := func(operation, reason string, cause error, message string) {
				attrs := []any{"operation", operation, "reason", reason}
				if cause != nil {
					attrs = append(attrs, logctx.CauseOf(cause).Attr())
				}
				slog.ErrorContext(r.Context(), "lifecycle_http_unavailable", attrs...)
				http.Error(w, message, 503)
			}
			st, e := a.Store.Read(r.Context())
			if errors.Is(e, lifecycle.ErrMissing) {
				// Expected until installation binds the page, so not an Error;
				// a record lost later shows as the same refusal.
				slog.InfoContext(r.Context(), "lifecycle_http_unavailable", "operation", "read_installation_binding", "reason", "binding_missing")
				http.Error(w, "Lifecycle installation binding is not ready. Return to installation progress.", 503)
				return
			}
			if e != nil {
				unavailable("read_installation_binding", "read_failed", e, "Lifecycle installation binding is not ready. Return to installation progress.")
				return
			}
			out, e := a.SSM.GetParameter(r.Context(), &ssm.GetParameterInput{Name: aws.String(oauthParameter), WithDecryption: aws.Bool(true)})
			var oauth OAuth
			if e != nil || out == nil || out.Parameter == nil || json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &oauth) != nil || oauth.Config.Owner.ID != st.Binding.OwnerID || oauth.Origin != st.Binding.Origin {
				reason := "read_failed"
				if e == nil {
					reason = "invalid_or_mismatched"
				}
				unavailable("read_sign_in_configuration", reason, e, "Independent GitHub sign-in configuration could not be verified.")
				return
			}
			if oauth.ConfigParameter != managementconfig.ConfigParameter {
				unavailable("read_sign_in_configuration", "reference_invalid", nil, "Independent GitHub configuration reference is invalid.")
				return
			}
			current, read := a.SSM.GetParameter(r.Context(), &ssm.GetParameterInput{Name: aws.String(oauth.ConfigParameter), WithDecryption: aws.Bool(true)})
			if read != nil || current == nil || current.Parameter == nil || json.Unmarshal([]byte(aws.ToString(current.Parameter.Value)), &oauth.Config) != nil || oauth.Config.Owner.ID != st.Binding.OwnerID {
				reason := "read_failed"
				if read == nil {
					reason = "invalid_or_mismatched"
				}
				unavailable("read_current_sign_in_configuration", reason, read, "Current independent GitHub sign-in configuration is unavailable.")
				return
			}
			oauth.Generation = oauth.Config.Generation
			c := oauth.Config
			c.Origin = st.Binding.Origin
			domain, _ := r.Context().Value(originKey{}).(string)
			if "https://"+domain != st.Binding.Origin {
				http.Error(w, "Independent controller origin does not match this installation.", 403)
				return
			}
			sum := sha256.Sum256([]byte(c.Generation + "\x00" + c.Origin))
			c.Generation = base64.RawURLEncoding.EncodeToString(sum[:])
			store := authStore{Private: management.DynamoStore{API: a.Dynamo, Table: a.Store.Table}, Grants: management.DynamoStore{API: a.Dynamo, Table: st.Binding.AppTable}, Generation: oauth.Generation}
			page := lifecycle.HTTP{Controller: a.Controller(machine), Pending: a.Store.PendingCount, Target: func(ctx context.Context) (lifecycle.Candidate, error) { return a.Catalog.Latest(ctx, st.Binding) }}
			h := management.Handler{Store: store, GitHub: management.NewGitHub(), Config: func(context.Context) (managementconfig.Config, error) { return c, nil }, Onboarding: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !githubonboarding.ServeSetupStyle(w, r) {
					http.NotFound(w, r)
				}
			}), PrivatePage: func(w http.ResponseWriter, r *http.Request, _ managementconfig.Config, session management.Record) {
				page.Serve(w, r, lifecycle.Actor{ID: session.User.ID, Login: session.User.Login, CSRF: session.CSRF})
			}}
			h.ServeHTTP(w, r)
		}))
		return func(ctx context.Context, event events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
			// AWS supplies this service domain. Only exact retained origins are
			// accepted; browser Host/Origin headers never select the callback.
			return adapter(context.WithValue(ctx, originKey{}, event.RequestContext.DomainName), event)
		}, nil
	default:
		return nil, errors.New("unsupported lifecycle handler mode")
	}
}
