// Package lifecycleruntime joins the retained controller with the application's
// shared PKCE/session/CSRF implementation. It has no dependency on app availability.
package lifecycleruntime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"net/http"
	"strings"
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
func handler(mode string, cfg aws.Config, getenv func(string) string) (any, error) {
	a := lifecycle.NewAWS(cfg, getenv)
	machine := getenv("MAR_LIFECYCLE_MACHINE")
	switch mode {
	case "lifecycle-worker":
		return func(ctx context.Context, in lifecycle.Tick) (lifecycle.TickResult, error) {
			return a.Tick(ctx, in, machine)
		}, nil
	case "lifecycle-failure":
		return func(ctx context.Context, raw json.RawMessage) error {
			var event events.CloudWatchEvent
			if json.Unmarshal(raw, &event) == nil && (event.Source == "aws.ecs" || event.Source == "aws.states") {
				return a.NativeEvent(ctx, event)
			}
			var tick lifecycle.Tick
			if e := json.Unmarshal(raw, &tick); e != nil {
				return e
			}
			return a.Failure(ctx, tick)
		}, nil
	case "lifecycle-configuration":
		return a.Configuration, nil
	case "lifecycle-expiry":
		return func(ctx context.Context) error { return a.Expire(ctx) }, nil
	case "lifecycle-replay":
		return func(ctx context.Context) error { return a.Replay(ctx, machine) }, nil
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
			if st.Binding.RecoveryOrigin != "" && "https://"+domain == st.Binding.RecoveryOrigin {
				c.Origin = st.Binding.RecoveryOrigin
			} else if "https://"+domain != st.Binding.Origin {
				http.Error(w, "Independent controller origin does not match this installation.", 403)
				return
			}
			sum := sha256.Sum256([]byte(c.Generation + "\x00" + c.Origin))
			c.Generation = base64.RawURLEncoding.EncodeToString(sum[:])
			store := authStore{Private: management.DynamoStore{API: a.Dynamo, Table: a.Store.Table}, Grants: management.DynamoStore{API: a.Dynamo, Table: st.Binding.AppTable}, Generation: oauth.Generation}
			page := lifecycle.HTTP{Reconcile: func(ctx context.Context) error { return a.ReconcileControl(ctx, machine) }, Controller: a.Controller(machine), Target: func(ctx context.Context) (lifecycle.Candidate, error) { return a.ReviewTarget(ctx, st.Binding) }}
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

// Qualified versions are probed through IAM before the stable active alias moves.
// Function URL bodies cannot forge this private top-level invocation envelope.
func Handler(mode string, cfg aws.Config, getenv func(string) string) (any, error) {
	h, e := handler(mode, cfg, getenv)
	if e != nil {
		return nil, e
	}
	a := lifecycle.NewAWS(cfg, getenv)
	native := lambda.NewHandler(h)
	return probeHandler(func(ctx context.Context, raw []byte) ([]byte, error) {
		var in struct {
			Operation      string          `json:"operation"`
			ID             string          `json:"id"`
			RequestContext json.RawMessage `json:"requestContext"`
		}
		if json.Unmarshal(raw, &in) != nil {
			return nil, errors.New("lifecycle invocation is invalid")
		}
		if in.Operation != "controller-probe" {
			return native.Invoke(ctx, raw)
		}
		if len(in.RequestContext) != 0 {
			return nil, errors.New("private probe cannot use an HTTP envelope")
		}
		st, e := a.Store.Read(ctx)
		if e != nil {
			return nil, e
		}
		if st.Operation == nil || st.Operation.ID != in.ID || !st.Operation.ApplyStarted || !st.Operation.Hold || st.AdmissionOpen || st.WritersOpen {
			return nil, errors.New("controller probe does not own a held update")
		}
		if mode == "lifecycle-http" {
			out, e := a.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/lifecycle/oauth"), WithDecryption: aws.Bool(true)})
			var c OAuth
			if e != nil || out == nil || out.Parameter == nil || json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &c) != nil || c.Config.Owner.ID != st.Binding.OwnerID || strings.TrimRight(c.Origin, "/") != st.Binding.Origin {
				return nil, errors.New("new controller cannot read independent owner sign-in")
			}
		}
		return json.Marshal(map[string]string{"protocol": lifecycle.Protocol, "operation": in.ID, "mode": mode})
	}), nil
}

type probeHandler func(context.Context, []byte) ([]byte, error)

func (h probeHandler) Invoke(ctx context.Context, raw []byte) ([]byte, error) { return h(ctx, raw) }
