package management

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

const ConfigParameter = "/multi-agent-reviewer/management/oauth"
const OutputsParameter = "/multi-agent-reviewer/management/outputs"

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
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && c.ClientID != "" && c.ClientSecret != "" && c.Owner.valid() && len(c.Generation) == 43
}

func LoadConfig(ctx context.Context, p Parameters) (Config, error) {
	out, err := p.GetParameters(ctx, &ssm.GetParametersInput{Names: []string{ConfigParameter, OutputsParameter}, WithDecryption: aws.Bool(true)})
	if err != nil || out == nil {
		return Config{}, errors.New("management configuration read failed")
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
		return c, errors.New("management configuration is invalid")
	}
	origin, ok := values[OutputsParameter]
	if !ok || origin == "" {
		return c, errors.New("management deployment outputs are unavailable; install a release with management support")
	}
	c.Origin, err = originFromValue(origin)
	if err != nil {
		return c, err
	}
	if !c.Valid() {
		return c, errors.New("management configuration is invalid")
	}
	return c, nil
}

func originFromValue(raw string) (string, error) {
	var deployment struct {
		URL string `json:"url"`
	}
	if json.Unmarshal([]byte(raw), &deployment) != nil {
		return "", errors.New("invalid management deployment outputs")
	}
	return strings.TrimSuffix(deployment.URL, "/"), nil
}

func LoadOrigin(ctx context.Context, p Parameters) (string, error) {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(OutputsParameter)})
	if err != nil || out == nil || out.Parameter == nil {
		return "", errors.New("management deployment outputs are unavailable; install a release with management support")
	}
	return originFromValue(aws.ToString(out.Parameter.Value))
}

// SetupResult exposes only non-secret confirmation data to the operator.
type SetupResult struct {
	Origin string
	Owner  User
}

// Configure is AWS-authorized, never exposed as a public HTTP operation.
func Configure(ctx context.Context, p Parameters, g GitHub, owner, clientID, clientSecret string, replace bool) (SetupResult, error) {
	if !ValidUsername(owner) || strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" || len(clientID) > 128 || len(clientSecret) > 512 {
		return SetupResult{}, errors.New("valid owner username, client ID and client secret are required")
	}
	origin, err := LoadOrigin(ctx, p)
	if err != nil {
		return SetupResult{}, err
	}
	u, err := g.Lookup(ctx, owner)
	if err != nil {
		return SetupResult{}, err
	}
	c := Config{ClientID: strings.TrimSpace(clientID), ClientSecret: strings.TrimSpace(clientSecret), Origin: origin, Owner: u, Generation: secret()}
	if !c.Valid() {
		return SetupResult{}, errors.New("invalid management configuration")
	}
	raw, _ := json.Marshal(c)
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(ConfigParameter), Type: types.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(replace)})
	var exists *types.ParameterAlreadyExists
	if errors.As(err, &exists) {
		return SetupResult{}, errors.New("management is already configured; --replace resets access to the named owner and invalidates every session")
	}
	if err != nil {
		return SetupResult{}, errors.New("management configuration write failed")
	}
	return SetupResult{Origin: c.Origin, Owner: u}, nil
}

// ConfigureGenerated stores credentials returned directly by GitHub's App
// Manifest conversion. Repeating the same completed onboarding is idempotent;
// it never replaces a different administrator or App.
func ConfigureGenerated(ctx context.Context, p Parameters, g GitHub, owner, clientID, clientSecret string) (SetupResult, error) {
	if !ValidUsername(owner) || strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" || len(clientID) > 128 || len(clientSecret) > 512 {
		return SetupResult{}, errors.New("valid generated management credentials are required")
	}
	origin, err := LoadOrigin(ctx, p)
	if err != nil {
		return SetupResult{}, err
	}
	u, err := g.Lookup(ctx, owner)
	if err != nil {
		return SetupResult{}, err
	}
	existing, err := LoadConfig(ctx, p)
	if err == nil {
		if generatedMatches(existing, u, clientID, clientSecret) {
			return SetupResult{Origin: existing.Origin, Owner: existing.Owner}, nil
		}
		return SetupResult{}, errors.New("management is already configured for a different GitHub App or owner")
	}
	if !errors.Is(err, ErrMissing) {
		return SetupResult{}, err
	}
	c := Config{ClientID: strings.TrimSpace(clientID), ClientSecret: strings.TrimSpace(clientSecret), Origin: origin, Owner: u, Generation: secret()}
	if !c.Valid() {
		return SetupResult{}, errors.New("invalid generated management configuration")
	}
	raw, _ := json.Marshal(c)
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(ConfigParameter), Type: types.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(false)})
	if err == nil {
		return SetupResult{Origin: c.Origin, Owner: u}, nil
	}
	var exists *types.ParameterAlreadyExists
	if !errors.As(err, &exists) {
		return SetupResult{}, errors.New("management configuration write failed")
	}
	existing, err = LoadConfig(ctx, p)
	if err != nil {
		return SetupResult{}, errors.New("management configuration write failed")
	}
	if generatedMatches(existing, u, clientID, clientSecret) {
		return SetupResult{Origin: existing.Origin, Owner: existing.Owner}, nil
	}
	return SetupResult{}, errors.New("management is already configured for a different GitHub App or owner")
}

func generatedMatches(existing Config, owner User, clientID, clientSecret string) bool {
	return existing.Owner.ID == owner.ID && subtle.ConstantTimeCompare([]byte(existing.ClientID), []byte(strings.TrimSpace(clientID))) == 1 && subtle.ConstantTimeCompare([]byte(existing.ClientSecret), []byte(strings.TrimSpace(clientSecret))) == 1
}
