//go:build browserfixture

package browserinstall

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
)

type fixtureParameters map[string]string

func (f fixtureParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	value, ok := f[aws.ToString(in.Name)]
	if !ok {
		return nil, &types.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &types.Parameter{Value: aws.String(value)}}, nil
}
func (f fixtureParameters) GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	return &ssm.GetParametersOutput{}, nil
}
func (f fixtureParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f[aws.ToString(in.Name)] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

// Produces actual worker bootstrap outcomes for the browser-generated setup
// token supplied by browser-tests, plus envelopes that must never navigate.
func TestWriteSetupHandoffFixture(t *testing.T) {
	dir, token := os.Getenv("MAR_BROWSER_FIXTURE_DIR"), os.Getenv("MAR_HANDOFF_TOKEN")
	installation, release, region := os.Getenv("MAR_HANDOFF_INSTALLATION"), os.Getenv("MAR_HANDOFF_RELEASE"), os.Getenv("MAR_HANDOFF_REGION")
	if dir == "" || token == "" {
		t.Skip("browser fixture inputs are supplied by browser-tests")
	}
	dashboard := "https://abcdefghijklmnop0123456789.lambda-url." + region + ".on.aws/"
	outcome := func(setupToken, frozenInstallation, url string, expires int64) string {
		p := fixtureParameters{}
		for key, value := range map[string]any{
			"control": map[string]string{"installation": frozenInstallation, "release": release},
			"attempt": githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(setupToken), Expires: expires},
		} {
			raw, _ := json.Marshal(value)
			p[githubonboarding.SetupPrefix+key] = string(raw)
		}
		if err := saveBootstrapResult(context.Background(), p, "fixture-request", url, setupToken); err != nil {
			t.Fatal(err)
		}
		var saved struct {
			Handoff string `json:"handoff"`
		}
		json.Unmarshal([]byte(p[githubonboarding.SetupPrefix+"bootstrap-outcome"]), &saved)
		if saved.Handoff == "" || strings.Contains(saved.Handoff, "lambda-url") {
			t.Fatal("worker outcome lacks an opaque handoff")
		}
		return saved.Handoff
	}
	later := time.Now().Add(time.Hour).Unix()
	valid := outcome(token, installation, dashboard, later)
	// Valid when decrypted, but the browser test moves its clock past this
	// deadline before the automatic countdown finishes.
	soon := time.Now().Add(2 * time.Minute).Unix()
	expiring := outcome(token, installation, dashboard, soon)
	// Only the transport's expiry check is bypassed to seal an already-past deadline.
	expired, err := sealSetupHandoff(token, installation, release, dashboard, time.Now().Add(-time.Minute).Unix())
	if err != nil {
		t.Fatal(err)
	}
	// Flip one ciphertext bit so only the GCM tag check can reject it.
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(valid, "v1."))
	if err != nil {
		t.Fatal(err)
	}
	sealed[20] ^= 1
	tampered := "v1." + base64.RawURLEncoding.EncodeToString(sealed)
	fixture := map[string]any{
		"url":         strings.TrimRight(dashboard, "/") + "/setup?token=" + token,
		"valid":       valid,
		"expiring":    expiring,
		"expiring_at": soon,
		// Authentic and correctly bound, but past its sealed deadline.
		"expired": expired,
		"invalid": map[string]string{
			"wrong key":          outcome(strings.Repeat("w", 43), installation, dashboard, later),
			"tampered":           tampered,
			"other installation": outcome(token, "8a9683eb-20a2-4004-8db1-6ce6e098f980", dashboard, later),
			"other region":       outcome(token, installation, "https://abcdefghijklmnop0123456789.lambda-url.eu-west-1.on.aws/", later),
		},
	}
	raw, _ := json.Marshal(fixture)
	if err := os.WriteFile(filepath.Join(dir, "handoff.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// Cross-language contract: the website validates headers emitted by the actual
// installer signer. All signing credentials here are synthetic and offline.
func TestWriteAWSSetupIdentityFixture(t *testing.T) {
	destination := os.Getenv("MAR_SETUP_IDENTITY_FIXTURE")
	if destination == "" {
		t.Skip("website contract test supplies its scratch destination")
	}
	headers, err := setupAWSIdentity(context.Background(), aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("ASIAEXAMPLE0000000000", "synthetic-secret", "synthetic-session-token")}, "c39b4041-1eb8-4811-9654-23ebd3e24a43:"+strings.Repeat("a", 64)+":"+strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(headers)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, raw, 0600); err != nil {
		t.Fatal(err)
	}
}
