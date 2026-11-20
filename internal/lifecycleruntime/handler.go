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
	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type OAuth struct {
	ConfigParameter string            `json:"config_parameter,omitempty"`
	Config          management.Config `json:"config"`
	Origin          string            `json:"origin"`
	Generation      string            `json:"app_generation"`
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
	// Wake ends the update workflow's current wait.
	Wake func(context.Context) error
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
			return t.Interrupted(ctx, d.Execution, d.Status)
		}
		fallthrough
	case "aws.ecs":
		// A review that ended may be what Pause waits for. Settling its
		// registration is attempted before Pause is woken, even if it fails;
		// Pause then asks AWS itself.
		e := t.Native(ctx, event)
		return errors.Join(e, wake(ctx, t, event))
	case "aws.cloudformation", "aws.backup", "aws.rds":
		return wake(ctx, t, event)
	}
	return fmt.Errorf("the lifecycle failure function does not handle %q events", event.Source)
}

// wake ends the update workflow's current wait. The event's delivery delay is
// logged: AWS Backup documents its events as best effort.
func wake(ctx context.Context, t failureTarget, event events.CloudWatchEvent) error {
	slog.InfoContext(ctx, "lifecycle_wake", "source", event.Source, "detail_type", event.DetailType, "event_time", event.Time, "delay_seconds", time.Since(event.Time).Seconds())
	return t.Wake(ctx)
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
			return onFailureEvent(ctx, machine, failureTarget{Interrupted: u.Interrupted, Native: a.NativeEvent, Wake: u.Wake}, event)
		}, nil
	case "lifecycle-replay":
		return a.Replay, nil
	case "lifecycle-schema-provision":
		return cfn.LambdaWrap(a.SchemaProvision), nil
	case "lifecycle-http":
		adapter := management.FunctionURL(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st, e := a.Store.Read(r.Context())
			if e != nil {
				http.Error(w, "Lifecycle installation binding is not ready. Return to installation progress.", 503)
				return
			}
			out, e := a.SSM.GetParameter(r.Context(), &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/lifecycle/oauth"), WithDecryption: aws.Bool(true)})
			var oauth OAuth
			if e != nil || out == nil || out.Parameter == nil || json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &oauth) != nil || oauth.Config.Owner.ID != st.Binding.OwnerID || strings.TrimRight(oauth.Origin, "/") != st.Binding.Origin {
				http.Error(w, "Independent GitHub sign-in configuration could not be verified.", 503)
				return
			}
			if oauth.ConfigParameter != "" {
				if oauth.ConfigParameter != management.ConfigParameter {
					http.Error(w, "Independent GitHub configuration reference is invalid.", 503)
					return
				}
				current, read := a.SSM.GetParameter(r.Context(), &ssm.GetParameterInput{Name: aws.String(oauth.ConfigParameter), WithDecryption: aws.Bool(true)})
				if read != nil || current == nil || current.Parameter == nil || json.Unmarshal([]byte(aws.ToString(current.Parameter.Value)), &oauth.Config) != nil || oauth.Config.Owner.ID != st.Binding.OwnerID {
					http.Error(w, "Current independent GitHub sign-in configuration is unavailable.", 503)
					return
				}
				oauth.Generation = oauth.Config.Generation
			}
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
			h := management.Handler{Store: store, GitHub: management.NewGitHub(), Config: func(context.Context) (management.Config, error) { return c, nil }, Onboarding: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !githubonboarding.ServeSetupStyle(w, r) {
					http.NotFound(w, r)
				}
			}), PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, session management.Record) {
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
