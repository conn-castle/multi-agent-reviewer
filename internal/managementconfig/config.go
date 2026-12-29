// Package managementconfig holds the hosted dashboard's GitHub sign-in
// configuration. GitHub onboarding writes it and management reads it.
package managementconfig

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
)

const ConfigParameter = "/multi-agent-reviewer/management/oauth"
const OutputsParameter = "/multi-agent-reviewer/management/outputs"

// ErrMissing reports a record that does not exist, never one that could not
// be read.
var ErrMissing = errors.New("record not found")

// Error is a MAR-authored configuration failure with a stable log reason.
type Error struct {
	Reason string
	err    error
}

func (e *Error) Error() string { return e.err.Error() }
func (e *Error) Unwrap() error { return e.err }

func fail(reason, message string, cause error) error {
	return &Error{Reason: reason, err: failure.Wrap(message, cause)}
}

type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Valid reports a complete personal GitHub account identity.
func (u User) Valid() bool {
	return u.ID > 0 && u.Type == "User" && identifier.ValidGitHubLogin(u.Login)
}

type Config struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Origin       string `json:"-"` // Derived from current deployment outputs.
	Owner        User   `json:"owner"`
	Generation   string `json:"generation"`
}

type Parameters interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error)
	PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
}

func (c Config) Valid() bool {
	u, err := url.Parse(c.Origin)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && c.ClientID != "" && c.ClientSecret != "" && c.Owner.Valid() && len(c.Generation) == 43
}

func LoadConfig(ctx context.Context, p Parameters) (Config, error) {
	out, err := p.GetParameters(ctx, &ssm.GetParametersInput{Names: []string{ConfigParameter, OutputsParameter}, WithDecryption: aws.Bool(true)})
	if err != nil {
		// Keep only allowlisted AWS metadata; the SDK text is never rendered.
		cause := artifacts.ServiceFailure(ctx, "SSM", "GetParameters", ConfigParameter, err)
		d, _ := artifacts.ServiceDetails(cause)
		return Config{}, fail("config_read_failed", fmt.Sprintf("management configuration read failed (%s)", d.Code), cause)
	}
	if out == nil {
		return Config{}, fail("config_read_failed", "management configuration read failed", nil)
	}
	values := make(map[string]string, len(out.Parameters))
	for _, param := range out.Parameters {
		name := aws.ToString(param.Name)
		if name != "" && param.Value != nil {
			values[name] = aws.ToString(param.Value)
		}
	}
	raw, ok := values[ConfigParameter]
	if !ok || raw == "" {
		return Config{}, ErrMissing
	}
	var c Config
	if json.Unmarshal([]byte(raw), &c) != nil {
		return c, fail("config_malformed", "management configuration is invalid", nil)
	}
	origin, ok := values[OutputsParameter]
	if !ok || origin == "" {
		return c, fail("outputs_missing", "management deployment outputs are unavailable; check the application stack and its Parameter Store outputs", nil)
	}
	c.Origin, err = originFromValue(origin)
	if err != nil {
		return c, err
	}
	if !c.Valid() {
		return c, fail("config_invalid", "management configuration is invalid", nil)
	}
	return c, nil
}

func originFromValue(raw string) (string, error) {
	var deployment struct {
		URL string `json:"url"`
	}
	if json.Unmarshal([]byte(raw), &deployment) != nil {
		return "", fail("outputs_malformed", "invalid management deployment outputs", nil)
	}
	return strings.TrimSuffix(deployment.URL, "/"), nil
}

func LoadOrigin(ctx context.Context, p interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}) (string, error) {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil && !ParameterNotFound(err) {
		// Throttled or denied: the outputs may well exist, so reinstalling
		// would not help. Keep only allowlisted AWS metadata.
		cause := artifacts.ServiceFailure(ctx, "SSM", "GetParameter", OutputsParameter, err)
		d, _ := artifacts.ServiceDetails(cause)
		return "", fail("outputs_read_failed", fmt.Sprintf("management deployment outputs could not be read (%s); retry the saved browser setup", d.Code), cause)
	}
	if err != nil || out == nil || out.Parameter == nil {
		return "", fail("outputs_missing", "management deployment outputs are unavailable; check the application stack and its Parameter Store outputs", err)
	}
	return originFromValue(aws.ToString(out.Parameter.Value))
}

// ParameterNotFound reports only SSM's authoritative absence; AccessDenied or
// throttling is never evidence that a parameter is missing.
func ParameterNotFound(err error) bool {
	var missing *types.ParameterNotFound
	if errors.As(err, &missing) {
		return true
	}
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "ParameterNotFound"
}

// ConfigureGeneratedOwner binds the AWS-approved numeric identity directly.
// Login is a display value; resolving it again could transfer ownership after
// a rename and reassignment. Only trusted AWS setup code may call this method.
func ConfigureGeneratedOwner(ctx context.Context, p Parameters, u User, clientID, clientSecret string) error {
	if !u.Valid() || strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" || len(clientID) > 128 || len(clientSecret) > 512 {
		return fail("config_input_invalid", "the saved management sign-in settings or administrator are missing or invalid; retry setup from the installation page", nil)
	}
	origin, err := LoadOrigin(ctx, p)
	if err != nil {
		return err
	}
	existing, err := LoadConfig(ctx, p)
	if err == nil {
		if generatedMatches(existing, u, clientID, clientSecret) {
			return nil
		}
		return fail("config_conflict", "management is already configured for a different GitHub App or owner", nil)
	}
	if !errors.Is(err, ErrMissing) {
		return err
	}
	var generation [32]byte
	_, _ = rand.Read(generation[:]) // crypto/rand.Read terminates the process if entropy fails.
	c := Config{ClientID: strings.TrimSpace(clientID), ClientSecret: strings.TrimSpace(clientSecret), Origin: origin, Owner: u, Generation: base64.RawURLEncoding.EncodeToString(generation[:])}
	if !c.Valid() {
		return fail("config_invalid", "invalid generated management configuration", nil)
	}
	raw, _ := json.Marshal(c)
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(ConfigParameter), Type: types.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(false)})
	if err == nil {
		return nil
	}
	var exists *types.ParameterAlreadyExists
	if !errors.As(err, &exists) {
		return configWriteFailed(ctx, err)
	}
	// A concurrent writer stored a configuration first; it is accepted only
	// when it is this same App and owner.
	existing, err = LoadConfig(ctx, p)
	if err != nil {
		return fail("config_write_failed", "another request saved the management configuration at the same time and it could not be read; retry setup", err)
	}
	if generatedMatches(existing, u, clientID, clientSecret) {
		return nil
	}
	return fail("config_conflict", "management is already configured for a different GitHub App or owner", nil)
}

// configWriteFailed keeps only allowlisted AWS metadata of a failed
// configuration write.
func configWriteFailed(ctx context.Context, err error) error {
	cause := artifacts.ServiceFailure(ctx, "SSM", "PutParameter", ConfigParameter, err)
	d, _ := artifacts.ServiceDetails(cause)
	return fail("config_write_failed", fmt.Sprintf("management configuration write failed (%s)", d.Code), cause)
}

func generatedMatches(existing Config, owner User, clientID, clientSecret string) bool {
	return existing.Owner.ID == owner.ID && subtle.ConstantTimeCompare([]byte(existing.ClientID), []byte(strings.TrimSpace(clientID))) == 1 && subtle.ConstantTimeCompare([]byte(existing.ClientSecret), []byte(strings.TrimSpace(clientSecret))) == 1
}
